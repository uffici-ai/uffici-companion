package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/protocol"
)

// DoorbellPath is where the gateway upgrades the doorbell.
const DoorbellPath = "/v1/doorbell"

// maxFrameBytes bounds one server frame. Rings are a few hundred bytes of ids.
const maxFrameBytes = 64 << 10

// Close codes the gateway sends (the protocol's DISCONNECT_CLOSE_CODES).
const (
	closeUnauthorized     = 4401
	closeKeyRevoked       = 4403
	closeIdle             = 4408
	closeInstanceConflict = 4409
	closeProtocolError    = 4400
)

// Reasons OnDisconnect reports that are the companion's, not the platform's:
// the socket ended with no `disconnect` frame to name why.
const (
	// DisconnectConnectionLost — the socket died, or stopped carrying the
	// server's heartbeat.
	DisconnectConnectionLost = "connection_lost"
	// DisconnectUnauthorized — the upgrade or a ticket mint was refused.
	DisconnectUnauthorized = "unauthorized"
	// DisconnectReplaced — the gateway replaced this socket with a newer one
	// from the same instance id.
	DisconnectReplaced = "replaced"
)

// doorbell is the connection loop behind one claim.
type doorbell struct {
	host     *Host
	handlers contracts.Handlers
	cancel   context.CancelFunc
	done     chan struct{}

	// frames is the hand-off from the socket reader to the handlers: the reader
	// never runs a handler itself, because a handler that does I/O would stop
	// the reads — and with them the pong replies the gateway's heartbeat counts.
	// FIFO, so a cancel is never handled before the ring it withdraws.
	frames chan any
}

// run dials, reads and redials until the claim is closed.
func (d *doorbell) run(ctx context.Context) {
	defer close(d.done)
	dispatched := make(chan struct{})
	go d.dispatch(ctx, dispatched)
	defer func() {
		close(d.frames)
		<-dispatched
	}()

	policy := d.host.backoff
	for ctx.Err() == nil {
		kind, retryAfter, reason := d.connectOnce(ctx, policy)
		d.host.setDoorbell("")
		if ctx.Err() != nil {
			return
		}
		// Reporting new harness facts is not a disconnect: no handler hears of it
		// and no backoff is spent (#2105, #2277).
		if kind == endFactsChanged {
			continue
		}
		if !d.enqueue(ctx, disconnected(reason)) {
			return
		}
		delay := policy.next(kind, retryAfter)
		d.host.log.Info("the doorbell will reconnect",
			slog.String("reason", reason), slog.Duration("after", delay))
		if d.host.sleep(ctx, delay) != nil {
			return
		}
	}
}

// enqueue hands a frame to the handlers, or gives up when the claim closes — a
// handler stuck on I/O must never pin the connection loop, or `claim.Close`
// behind it.
func (d *doorbell) enqueue(ctx context.Context, frame any) bool {
	select {
	case d.frames <- frame:
		return true
	case <-ctx.Done():
		return false
	}
}

// disconnected is a frame-queue entry carrying OnDisconnect's reason.
type disconnected string

// connected is the frame-queue entry a connect ticket's socket puts ahead of
// every frame it carries: the handlers' BeforeRings runs on it (#3254
// requirement 39).
type connected struct{}

// settingsBlock is an accepted harness settings block (#3433), handed on only
// when it differs from the last this host delivered.
type settingsBlock contracts.HarnessSettings

// catalogRefresh is an accepted `refresh` frame's id (#3606), handed on to
// OnCatalogRefresh unread.
type catalogRefresh int64

// featuresChanged says the platform's feature list changed (#3432).
type featuresChanged struct{}

func (d *doorbell) dispatch(ctx context.Context, finished chan<- struct{}) {
	defer close(finished)
	// held is every frame that arrived while the steps before the first ring had
	// not passed, kept in order: a cancel is never handled before the ring it
	// withdraws, so nothing after a held ring may overtake it.
	var held []any
	blocked := false
	for frame := range d.frames {
		// 🔴 Never held behind the steps before the first ring: neither is a
		// delivery, and a plugin may need its settings to pass them (#3433).
		switch frame.(type) {
		case settingsBlock, featuresChanged, catalogRefresh:
			d.handle(frame)
			continue
		}
		if _, ok := frame.(connected); ok {
			if d.handlers.BeforeRings == nil {
				continue
			}
			if err := d.handlers.BeforeRings(ctx); err != nil {
				if ctx.Err() != nil {
					// Delivery is over; drain so the connection loop never blocks.
					for range d.frames {
					}
					return
				}
				blocked = true
				continue
			}
			blocked = false
			for _, owed := range held {
				d.handle(owed)
			}
			held = nil
			continue
		}
		if blocked {
			held = append(held, frame)
			continue
		}
		d.handle(frame)
	}
}

func (d *doorbell) handle(frame any) {
	switch value := frame.(type) {
	case protocol.Ring:
		d.host.remember(value.RequestID, value.ConversationID, value.WorkspaceConversationID)
		d.handlers.OnRing(toRing(value))
	case protocol.Cancel:
		d.handlers.OnCancel(value.RequestID, contracts.CancelReason(value.Reason))
	case protocol.Release:
		// The conversation's cached ticket goes with it: nothing more is read there
		// until the next arrival, which mints its own.
		d.host.forgetConversation(value.ConversationID)
		if d.handlers.OnRelease != nil {
			d.handlers.OnRelease(value.ConversationID, contracts.ReleaseReason(value.Reason))
		}
	case disconnected:
		d.handlers.OnDisconnect(string(value))
	case settingsBlock:
		// The dedupe is the host's, across connections: a reconnect that brings
		// the same block delivers nothing (#3433).
		block := contracts.HarnessSettings(value)
		if d.host.settings.Deliver(block) && d.handlers.OnHarnessSettings != nil {
			d.handlers.OnHarnessSettings(block)
		}
	case catalogRefresh:
		if d.handlers.OnCatalogRefresh != nil {
			d.handlers.OnCatalogRefresh(int64(value))
		}
	case featuresChanged:
		if d.handlers.OnPlatformFeatures != nil {
			features, _ := d.host.facts.platformFeatures()
			d.handlers.OnPlatformFeatures(features)
		}
	}
}

// acceptSettings parses one block from the doorbell and queues it for the
// handlers; a refused block is one warn line carrying its size alone, and the
// previous block stays (#3433). 🔴 Never the block, never a value.
func (d *doorbell) acceptSettings(ctx context.Context, raw json.RawMessage) bool {
	block, err := d.host.settings.Accept(raw)
	if err != nil {
		d.host.log.Warn("harness settings refused",
			slog.String("event", "harness_settings.refused"), slog.Int("bytes", len(raw)))
		return true
	}
	return d.enqueue(ctx, settingsBlock(block))
}

// acceptRefresh checks one `refresh` frame against the protocol's schema and
// queues its id for the handlers (#3606); a refused frame is one warn line
// carrying its size alone, as a refused settings block is. 🔴 Never the frame.
func (d *doorbell) acceptRefresh(ctx context.Context, raw json.RawMessage) bool {
	var frame protocol.Refresh
	if protocol.Validate("refresh", raw) != nil || json.Unmarshal(raw, &frame) != nil {
		d.host.log.Warn("a catalog refresh was refused",
			slog.String("event", "catalog_refresh.refused"), slog.Int("bytes", len(raw)))
		return true
	}
	d.host.log.Info("a catalog refresh arrived", slog.Int64("refreshId", frame.RefreshID))
	return d.enqueue(ctx, catalogRefresh(frame.RefreshID))
}

// connectOnce is one connection's whole life, and why it ended.
func (d *doorbell) connectOnce(ctx context.Context, policy *backoff) (endKind, time.Duration, string) {
	h := d.host
	minted, mintedPlugin, mintedInstance := h.harness(), h.plugin(), h.facts.instance()
	ticket, err := h.api.mintConnect(ctx, minted, h.version, mintedPlugin, h.hostFacts, mintedInstance)
	if err != nil {
		return mintEnd(err)
	}

	lastPing := make(chan struct{}, 1)
	conn, resp, err := websocket.Dial(ctx, h.api.base.JoinPath(DoorbellPath).String(), &websocket.DialOptions{
		HTTPClient: h.api.http,
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + ticket},
			"User-Agent":    []string{h.api.userAgent},
		},
		OnPingReceived: func(context.Context, []byte) bool {
			select {
			case lastPing <- struct{}{}:
			default:
			}
			return true
		},
	})
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if ctx.Err() != nil {
			return endTransient, 0, DisconnectConnectionLost
		}
		// The body of a refused upgrade is never read: it is an edge's page or
		// an envelope whose class the close code would have carried.
		if resp != nil && resp.StatusCode == http.StatusForbidden {
			h.log.Warn("the doorbell upgrade was refused by the network edge", slog.Int("status", resp.StatusCode))
			return endTransient, 0, ClassEdgeChallenge
		}
		h.log.Warn("the doorbell could not connect", slog.String("class", ClassUnreachable))
		return endTransient, 0, ClassUnreachable
	}
	conn.SetReadLimit(maxFrameBytes)
	h.setConn(conn)
	// Ahead of every frame this socket carries: the steps before its first ring.
	if !d.enqueue(ctx, connected{}) {
		_ = conn.Close(websocket.StatusNormalClosure, "reconnecting")
		h.setConn(nil)
		return endTransient, 0, DisconnectConnectionLost
	}
	// 🔴 Closed on EVERY exit, before the loop dials again (#2094). A socket this
	// companion has given up on but never closed stays registered on its gateway
	// replica until three heartbeats pass — and its next pong puts the entry
	// back. Closing it says so now, on whichever replica holds it.
	defer func() {
		h.setConn(nil)
		_ = conn.Close(websocket.StatusNormalClosure, "reconnecting")
	}()

	connCtx, stop := context.WithCancel(ctx)
	defer stop()
	frames := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		for {
			_, raw, err := conn.Read(connCtx)
			if err != nil {
				readErr <- err
				return
			}
			select {
			case frames <- raw:
			case <-connCtx.Done():
				return
			}
		}
	}()

	// Until `hello` names the heartbeat, a connection that says nothing for this
	// long is treated as dead.
	silence := 30 * time.Second
	watchdog := time.NewTimer(silence * 3)
	defer watchdog.Stop()
	var disconnect *protocol.Disconnect
	// A connection that held for a whole heartbeat ends a conflict streak; one
	// replaced sooner continues it (#2077 review).
	var helloAt time.Time
	defer func() {
		if !helloAt.IsZero() && h.api.now().Sub(helloAt) >= silence {
			policy.stable()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return endTransient, 0, DisconnectConnectionLost
		case <-lastPing:
			watchdog.Reset(silence * 3)
			// 🔴 #2105: the daemon opens the doorbell before any plugin says hello,
			// so this connection may have reported the harness `unknown`. Once the
			// facts are known it reconnects ONCE to report them — presence keeps
			// meaning "the companion is connected" and names what answers.
			// 🔴 #2277: and the same for any later change — an upgrade restarts
			// the harness under a connected companion, so the new plugin says hello
			// with the harness already known. A plugin that went away is not a
			// change: presence keeps the last facts until the next ones arrive.
			if factsChanged(minted, mintedPlugin, h.harness(), h.plugin()) {
				h.log.Info("the harness facts changed; reconnecting to report them")
				return endFactsChanged, 0, "facts_changed"
			}
			// 🔴 #3432: the instance's facts follow the instance — checked here,
			// at the heartbeat, so any number of changes inside one window cause
			// ONE reconnect carrying the facts as they are then; an equal report
			// changes nothing, nor does one differing only in the volatile
			// `settingsInForce.openAnswers` count (instanceChanged).
			if instanceChanged(mintedInstance, h.facts.instance()) {
				// #3592: on the open connection when the gateway takes the frame.
				if reported, ok := h.reportFacts(connCtx, conn); ok {
					mintedInstance = reported
					continue
				}
				h.log.Info("the instance facts changed; reconnecting to report them")
				return endFactsChanged, 0, "facts_changed"
			}
		case <-h.facts.instanceSet:
			// 🔴 #3592: a gateway that takes the facts frame hears of a change at
			// once, on this connection; an older one waits for the heartbeat's
			// reconnect above. A frame that could not go out is retried there.
			if helloAt.IsZero() || !instanceChanged(mintedInstance, h.facts.instance()) {
				continue
			}
			if reported, ok := h.reportFacts(connCtx, conn); ok {
				mintedInstance = reported
			}
		case <-h.facts.featuresChanged:
			if !d.enqueue(ctx, featuresChanged{}) {
				return endTransient, 0, DisconnectConnectionLost
			}
		case <-watchdog.C:
			// 🔴 Three missed heartbeats: the gateway's own idle rule, applied
			// from this side. A half-open socket reads nothing forever, and
			// without this the companion would believe it was online.
			h.log.Warn("the doorbell stopped carrying heartbeats")
			return endTransient, 0, DisconnectConnectionLost
		case err := <-readErr:
			return ended(err, disconnect)
		case raw := <-frames:
			watchdog.Reset(silence * 3)
			var envelope protocol.Envelope
			if json.Unmarshal(raw, &envelope) != nil {
				// An unreadable server frame is logged by type only and skipped:
				// the protocol is additive, and closing over it would turn a
				// newer platform into an outage.
				h.log.Warn("skipping an unreadable doorbell frame")
				continue
			}
			switch envelope.Type {
			case protocol.FrameHello:
				var hello protocol.Hello
				readable := json.Unmarshal(raw, &hello) == nil
				if readable && hello.HeartbeatSeconds > 0 {
					silence = time.Duration(hello.HeartbeatSeconds) * time.Second
					watchdog.Reset(silence * 3)
				}
				policy.connected()
				helloAt = h.api.now()
				// The platform's feature list rides every hello (#3420); none is empty.
				if readable {
					h.facts.setFeatures(hello.PlatformFeatures)
				}
				// 🔴 A change set before this hello was read — its signal taken
				// while helloAt was zero, or the feature list not yet known — is
				// sent now, not at the next heartbeat (the release Check that
				// timed out on 0.26.0-dev.452): the frame's "at once" holds for a
				// change racing the hello too.
				if instanceChanged(mintedInstance, h.facts.instance()) {
					if reported, ok := h.reportFacts(connCtx, conn); ok {
						mintedInstance = reported
					}
				}
				// The agent's harness settings ride the hello (#3433), through the
				// one parse every block takes.
				var carried struct {
					HarnessSettings json.RawMessage `json:"harnessSettings"`
				}
				if json.Unmarshal(raw, &carried) == nil && len(carried.HarnessSettings) > 0 && string(carried.HarnessSettings) != "null" {
					if !d.acceptSettings(ctx, carried.HarnessSettings) {
						return endTransient, 0, DisconnectConnectionLost
					}
				}
				h.setDoorbell(nonEmpty(hello.ConnectionID, "unnamed"))
				h.log.Info("the doorbell is connected", slog.String("connectionId", hello.ConnectionID))
			case protocol.FrameRing:
				var ring protocol.Ring
				if err := json.Unmarshal(raw, &ring); err != nil || ring.RingID == "" || ring.RequestID == "" {
					h.log.Warn("skipping a ring that did not decode")
					continue
				}
				// 🔴 Acked HERE, on the socket the ring came on, before a handler
				// runs (#2077 review): an ack queued behind a slow handler misses the
				// gateway's ack timeout, and the redelivery that follows is the same
				// request under a new ring id.
				h.ackOn(connCtx, conn, ring.RingID)
				if !d.enqueue(ctx, ring) {
					return endTransient, 0, DisconnectConnectionLost
				}
			case protocol.FrameCancel:
				var cancel protocol.Cancel
				if err := json.Unmarshal(raw, &cancel); err != nil || cancel.RequestID == "" {
					h.log.Warn("skipping a cancel that did not decode")
					continue
				}
				if !d.enqueue(ctx, cancel) {
					return endTransient, 0, DisconnectConnectionLost
				}
			case protocol.FrameRelease:
				var release protocol.Release
				if err := json.Unmarshal(raw, &release); err != nil || release.ConversationID == "" {
					h.log.Warn("skipping a release that did not decode")
					continue
				}
				if !d.enqueue(ctx, release) {
					return endTransient, 0, DisconnectConnectionLost
				}
			case protocol.FrameSettings:
				// The block changed while the doorbell was open (#3433): the frame
				// IS the block, beside its envelope.
				if !d.acceptSettings(ctx, raw) {
					return endTransient, 0, DisconnectConnectionLost
				}
			case protocol.FrameRefresh:
				// A person asked the machine to read its model catalog again
				// (#3606): the id is relayed, never answered here.
				if !d.acceptRefresh(ctx, raw) {
					return endTransient, 0, DisconnectConnectionLost
				}
			case protocol.FrameDisconnect:
				var frame protocol.Disconnect
				if json.Unmarshal(raw, &frame) == nil {
					disconnect = &frame
					// The instruction is the platform's own sentence — platform
					// vocabulary, never tenant content — so it is safe to log.
					h.log.Warn("the platform is disconnecting the doorbell",
						slog.String("reason", frame.Reason), slog.String("instruction", frame.Instruction))
				}
			default:
				// Additive: a frame type this build does not know is ignored.
				h.log.Debug("ignoring an unknown doorbell frame", slog.String("type", envelope.Type))
			}
		}
	}
}

// ended classifies a socket's end: the `disconnect` frame when one came first,
// otherwise the close code.
func ended(err error, disconnect *protocol.Disconnect) (endKind, time.Duration, string) {
	if disconnect != nil {
		return kindOfReason(disconnect.Reason), 0, disconnect.Reason
	}
	var closeErr websocket.CloseError
	if !errors.As(err, &closeErr) {
		return endTransient, 0, DisconnectConnectionLost
	}
	switch int(closeErr.Code) {
	case closeInstanceConflict:
		return endConflict, 0, "instance_conflict"
	case closeKeyRevoked:
		return endRefused, 0, "key_revoked"
	case closeUnauthorized:
		// A connection ticket is single-use and seconds-lived: a refused one is
		// most often simply stale, and the next dial mints another.
		return endTransient, 0, DisconnectUnauthorized
	case closeIdle:
		return endTransient, 0, "idle"
	case closeProtocolError:
		return endTransient, 0, "protocol_error"
	case int(websocket.StatusGoingAway):
		return endShutdown, 0, "server_shutdown"
	case int(websocket.StatusNormalClosure):
		if strings.EqualFold(closeErr.Reason, DisconnectReplaced) {
			// Replaced by a newer socket from THIS instance id — another process
			// sharing this companion's home, or the tail of this one's own
			// reconnect. Either way the policy treats it as a conflict.
			return endConflict, 0, DisconnectReplaced
		}
	}
	return endTransient, 0, DisconnectConnectionLost
}

// disconnectKinds names every disconnect reason that is not transient. Its keys
// are pinned to the manifest's `disconnectReasons` (vocabulary_test.go).
var disconnectKinds = map[string]endKind{
	"instance_conflict": endConflict,
	"key_revoked":       endRefused,
	"server_shutdown":   endShutdown,
}

func kindOfReason(reason string) endKind {
	if kind, ok := disconnectKinds[reason]; ok {
		return kind
	}
	return endTransient
}

// mintEnd classifies a failed connection-ticket mint.
func mintEnd(err error) (endKind, time.Duration, string) {
	var classified *Error
	if !errors.As(err, &classified) {
		return endTransient, 0, DisconnectConnectionLost
	}
	switch classified.Class {
	case "unauthorized", "ticket_revoked":
		return endRefused, 0, classified.Class
	default:
		return endTransient, classified.RetryAfter, classified.Class
	}
}

func toRing(ring protocol.Ring) contracts.Ring {
	return contracts.Ring{
		RingID:         ring.RingID,
		RequestID:      ring.RequestID,
		ConversationID: ring.ConversationID,
		Reason:         ring.Reason,
		Cause: contracts.Cause{
			EntryID: ring.Cause.EntryID, AuthorType: ring.Cause.Author.Type, AuthorID: ring.Cause.Author.ID,
		},
		Deadline:      ring.Deadline,
		SinceCursor:   ring.Since,
		ThroughCursor: ring.Through,
		ResetSession:  ring.ResetSession,
	}
}

// claim is one open doorbell; closing it stops the loop and the socket.
type claim struct {
	once sync.Once
	d    *doorbell
}

func (c *claim) Close() error {
	c.once.Do(func() {
		c.d.cancel()
		<-c.d.done
		c.d.host.release()
	})
	return nil
}

// factsChanged reports whether the attached harness's facts differ from those a
// connection was minted with (#2277). Only KNOWN facts count: a plugin that
// detached reads as `unknown`, and reporting that would reconnect twice on every
// harness restart.
func factsChanged(minted protocol.HarnessFacts, mintedPlugin *protocol.PluginFacts, current protocol.HarnessFacts, currentPlugin *protocol.PluginFacts) bool {
	if current.Kind == "unknown" {
		return false
	}
	if current != minted {
		return true
	}
	// A plugin that reports no version is not a change either: it cannot be told
	// from one that detached, and presence keeps the last version it knew.
	return pluginVersion(currentPlugin) != "" && pluginVersion(currentPlugin) != pluginVersion(mintedPlugin)
}

func pluginVersion(facts *protocol.PluginFacts) string {
	if facts == nil {
		return ""
	}
	return facts.Version
}
