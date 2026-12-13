package surface

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"regexp"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/wire"
)

// ── The harness settings relay (#3433) ──────────────────────────────────────
//
// 🔴 The companion relays the block and never reads it: no key is looked at,
// no value checked (the plugin does, #3431), nothing written to disk or a log
// line. It lives here, in memory, for the process's life.

// settingsState is the latest block and where it has gone. Held under s.mu;
// sends are serialized by s.settingsSend, which also orders a hello before any
// frame on its connection.
type settingsState struct {
	// latest is the newest block the host handed on; nil until one.
	latest *contracts.HarnessSettings
	// sink is the connection that declared the capability and completed its
	// hello, attached or not yet `ready`; nil while none.
	sink *frameSink
	// sent is the block that connection last received, in its hello or a frame.
	sent *contracts.HarnessSettings
}

// SetHarnessSettings keeps the latest block and sends it to the plugin
// connection that asked for it (#3433) — the OnRelease pattern, wired from the
// host's OnHarnessSettings. Never blocks the host's goroutine: the frame goes
// out on its own, and a failed send is logged by type and never retried — the
// next hello carries the block.
func (s *Surface) SetHarnessSettings(block contracts.HarnessSettings) {
	copied := block
	copied.Settings = bytes.Clone(block.Settings)
	s.mu.Lock()
	s.settings.latest = &copied
	s.mu.Unlock()
	go s.pushSettings(context.Background())
}

// HarnessSettings is the latest block the surface holds, for the doctor's
// counterpart and tests; known is false until one.
func (s *Surface) HarnessSettings() (contracts.HarnessSettings, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settings.latest == nil {
		return contracts.HarnessSettings{}, false
	}
	return *s.settings.latest, true
}

// pushSettings sends the latest block to the asking connection when it has not
// received that block yet. Always the latest, so two pushes racing never send
// an older block after a newer one.
func (s *Surface) pushSettings(ctx context.Context) {
	s.settingsSend.Lock()
	defer s.settingsSend.Unlock()
	s.mu.Lock()
	sink, latest, sent := s.settings.sink, s.settings.latest, s.settings.sent
	s.mu.Unlock()
	if sink == nil || latest == nil || sameBlock(latest, sent) {
		return
	}
	if err := sink.send(ctx, settingsFrame(latest)); err != nil {
		// 🔴 The frame's type only: never the block.
		s.log.Warn("sending a frame to the plugin failed",
			slog.String("event", "surface.frame_send_failed"), slog.String("frame", "settings"))
		return
	}
	s.mu.Lock()
	if s.settings.sink == sink {
		s.settings.sent = latest
	}
	s.mu.Unlock()
}

func sameBlock(a, b *contracts.HarnessSettings) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.AgentID == b.AgentID && a.OrganizationID == b.OrganizationID && a.Revision == b.Revision &&
		bytes.Equal(a.Settings, b.Settings)
}

func settingsFrame(block *contracts.HarnessSettings) wire.Settings {
	return wire.Settings{
		Envelope: wire.Envelope{V: wire.Version, Type: "settings"},
		AgentID:  block.AgentID, OrganizationID: block.OrganizationID, Revision: block.Revision,
		Settings: block.Settings,
	}
}

func settingsField(block *contracts.HarnessSettings) *wire.HarnessSettingsBlock {
	return &wire.HarnessSettingsBlock{
		AgentID: block.AgentID, OrganizationID: block.OrganizationID, Revision: block.Revision,
		Settings: block.Settings,
	}
}

// ── The instance's facts (#3432) ────────────────────────────────────────────

// The bounds the platform keeps on the hello's two facts: a value outside them
// is dropped here, never a reason to refuse the hello.
var (
	instanceModel   = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
	instanceAdapter = regexp.MustCompile(`^[0-9A-Za-z.+-]{1,32}$`)
)

// instanceState is the attached connection's facts: the hello's two and the
// last `instance.report`. Held under s.mu; cleared with the connection.
type instanceState struct {
	model, adapterVersion string
	signInState           string
	settingsInForce       json.RawMessage
	// models is the report's catalog as the plugin sent it (#3605), compacted;
	// relayed, never read.
	models json.RawMessage
	// catalogRefresh is the report's `{answered}` (#3606), compacted; relayed,
	// never read. Non-nil is also what says the plugin answers `refresh` frames.
	catalogRefresh json.RawMessage
	// sink is this connection's, from its hello on — where a `refresh` goes.
	sink *frameSink
}

// instanceOfHello keeps the hello's facts that are inside their bounds; any
// other key of the hello's `instance` was never decoded.
func instanceOfHello(instance *wire.Instance) instanceState {
	var state instanceState
	if instance == nil {
		return state
	}
	if instanceModel.MatchString(instance.Model) {
		state.model = instance.Model
	}
	if instanceAdapter.MatchString(instance.AdapterVersion) {
		state.adapterVersion = instance.AdapterVersion
	}
	return state
}

// InstanceFacts is the companion's view of its instance (#3432): readiness is
// PluginStatus() — absent while it is not reported, else its Ready and, when
// not ready, its Reason; the sign-in and the settings in force from the last
// `instance.report`; the model and the adapter's version from the hello. Nil
// while no plugin named its adapter's version — the platform keeps nothing
// without it. 🔴 Relayed, never read or branched on.
func (s *Surface) InstanceFacts() *contracts.InstanceFacts {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.instance
	if state.adapterVersion == "" {
		return nil
	}
	facts := &contracts.InstanceFacts{
		SignInState: state.signInState, SettingsInForce: bytes.Clone(state.settingsInForce),
		Model: state.model, AdapterVersion: state.adapterVersion, Models: bytes.Clone(state.models),
		CatalogRefresh: bytes.Clone(state.catalogRefresh),
	}
	if status := s.status.current; status.Reported {
		ready := status.Ready
		facts.Ready = &ready
		if !ready {
			facts.NotReadyReason = status.Reason
		}
	}
	return facts
}

// instanceChanged tells the companion the facts may have moved; it compares
// and sends nothing when they did not.
func (s *Surface) instanceChanged() {
	if s.onInstanceFacts != nil {
		s.onInstanceFacts()
	}
}

// instanceReportRequest is `instance.report`'s payload, already schema-checked.
type instanceReportRequest struct {
	SignInState     string          `json:"signInState"`
	SettingsInForce json.RawMessage `json:"settingsInForce,omitempty"`
	Models          json.RawMessage `json:"models,omitempty"`
	CatalogRefresh  json.RawMessage `json:"catalogRefresh,omitempty"`
}

// serveInstanceReport answers `instance.report` (#3432). Inline, in frame
// order, like `status.report`. 🔴 Nothing of it is logged: states and reasons
// only travel on to the platform.
func (s *Surface) serveInstanceReport(payload json.RawMessage) (json.RawMessage, error) {
	if err := wire.ValidateOpPayload(wire.OpInstanceReport, "request", payload); err != nil {
		return nil, &CallFailure{Class: wire.ClassMalformedPayload}
	}
	var report instanceReportRequest
	if err := json.Unmarshal(payload, &report); err != nil {
		return nil, &CallFailure{Class: wire.ClassMalformedPayload}
	}
	s.mu.Lock()
	changed := s.instance.signInState != report.SignInState ||
		!bytes.Equal(s.instance.settingsInForce, compactJSON(report.SettingsInForce)) ||
		!bytes.Equal(s.instance.models, compactJSON(report.Models)) ||
		!bytes.Equal(s.instance.catalogRefresh, compactJSON(report.CatalogRefresh))
	s.instance.signInState = report.SignInState
	s.instance.settingsInForce = compactJSON(report.SettingsInForce)
	s.instance.models = compactJSON(report.Models)
	s.instance.catalogRefresh = compactJSON(report.CatalogRefresh)
	s.mu.Unlock()
	if changed {
		s.instanceChanged()
	}
	return json.RawMessage("{}"), nil
}

// SendRefresh relays a person's ask that the machine read its model catalog
// again (#3606) — wired from the host's OnCatalogRefresh. Only to the connected
// plugin whose last `instance.report` carried `catalogRefresh`; with none, the
// ask is dropped, never queued: the platform's own wait says no answer came.
// Never blocks the host's goroutine, and a failed send is logged by type only.
// 🔴 Relayed unread: the companion never reads the catalog.
func (s *Surface) SendRefresh(refreshID int64) {
	s.mu.Lock()
	sink, answers := s.instance.sink, s.instance.catalogRefresh != nil
	s.mu.Unlock()
	if sink == nil || !answers {
		s.log.Info("a catalog refresh was dropped: no plugin answers it", slog.Int64("refreshId", refreshID))
		return
	}
	frame := wire.Refresh{Envelope: wire.Envelope{V: wire.Version, Type: "refresh"}, RefreshID: refreshID}
	go func() {
		if err := sink.send(context.Background(), frame); err != nil {
			s.log.Warn("sending a frame to the plugin failed",
				slog.String("event", "surface.frame_send_failed"), slog.String("frame", "refresh"))
		}
	}()
}

// compactJSON is the report's object without insignificant whitespace, so an
// equal report compares equal; nil stays nil.
func compactJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var out bytes.Buffer
	if json.Compact(&out, raw) != nil {
		return nil
	}
	return out.Bytes()
}
