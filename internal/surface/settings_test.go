package surface

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	memtransport "github.com/uffici-ai/uffici-companion/internal/infra/transport/memory"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
	"github.com/uffici-ai/uffici-companion/internal/wire"
)

// settingsSecret is secret-shaped on purpose: the block reaches the plugin
// byte-equal and no log line (#3433).
const settingsSecret = `{"model":"gpt-6.2-sol","future.key":"sk-live-surface-marker"}`

func surfaceBlock(revision int, settings string) contracts.HarnessSettings {
	return contracts.HarnessSettings{
		AgentID: "0b7c4f3e-6a1d-4e2b-9c8f-2d5e7a1b3c4d", OrganizationID: "5e2a9d1c-3b7f-4a8e-b6c2-9f1d4e7a2b5c",
		Revision: revision, Settings: json.RawMessage(settings),
	}
}

// dialAsking says hello, declaring the harnessSettings capability when asked.
func dialAsking(t *testing.T, r *rig, asks bool, instance map[string]any) *memtransport.Conn {
	t.Helper()
	conn, err := r.listener.Dial()
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	hello := map[string]any{
		"v": 1, "type": "hello", "harness": "h", "harnessVersion": "1", "pluginVersion": "0.1.0",
		"token": testToken, "contextBudgetTokens": 48000,
	}
	if asks {
		hello["capabilities"] = map[string]any{"harnessSettings": map[string]any{}}
	}
	if instance != nil {
		hello["instance"] = instance
	}
	send(t, conn, hello)
	return conn
}

// rawFrame reads one frame as bytes, checked against the wire's own schema.
func rawFrame(t *testing.T, conn *memtransport.Conn) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Eventually)
	defer cancel()
	raw, err := conn.Receive(ctx)
	if err != nil {
		t.Fatalf("receive: %v", err)
	}
	if err := wire.Validate(raw); err != nil {
		t.Fatalf("the companion sent a frame outside its own schema: %v\n%s", err, raw)
	}
	return raw
}

func settingsOf(t *testing.T, raw []byte, field string) (contracts.HarnessSettings, bool) {
	t.Helper()
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	source := raw
	if field != "" {
		value, ok := frame[field]
		if !ok {
			return contracts.HarnessSettings{}, false
		}
		source = value
	}
	var block struct {
		AgentID        string          `json:"agentId"`
		OrganizationID string          `json:"organizationId"`
		Revision       int             `json:"revision"`
		Settings       json.RawMessage `json:"settings"`
	}
	if err := json.Unmarshal(source, &block); err != nil {
		t.Fatal(err)
	}
	return contracts.HarnessSettings{
		AgentID: block.AgentID, OrganizationID: block.OrganizationID, Revision: block.Revision, Settings: block.Settings,
	}, true
}

func featuresOf(t *testing.T, raw []byte) []any {
	t.Helper()
	var frame map[string]any
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	features, _ := frame["features"].([]any)
	return features
}

// #3433 requirement 16, case 1: a plugin that attaches after the block arrived
// receives it in its companionHello — and no frame after.
func TestALatePluginReceivesTheBlockInItsHello(t *testing.T) {
	logs := &lockedBuffer{}
	r := newRigWith(t, Options{Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	r.surface.SetHarnessSettings(surfaceBlock(3, settingsSecret))
	conn := dialAsking(t, r, true, nil)
	hello := rawFrame(t, conn)
	if !containsAny(featuresOf(t, hello), wire.FeatureHarnessSettings) {
		t.Fatalf("the hello does not announce harnessSettings: %s", hello)
	}
	block, ok := settingsOf(t, hello, "harnessSettings")
	if !ok || block.Revision != 3 || !bytes.Equal(block.Settings, []byte(settingsSecret)) {
		t.Fatalf("the hello carried %+v %v, want revision 3 byte-equal", block, ok)
	}
	if extra := receiveWithin(t, conn, 200*time.Millisecond); extra != nil {
		t.Fatalf("a frame followed the hello that already carried the block: %v", extra)
	}
	if strings.Contains(logs.String(), "sk-live-surface-marker") {
		t.Fatalf("a log line carries the block:\n%s", logs.String())
	}
}

// Case 2: a block arriving while a plugin is attached reaches it as ONE
// `settings` frame; the same block again sends nothing.
func TestABlockArrivingWhileAttachedIsOneFrame(t *testing.T) {
	r := newRig(t)
	conn := dialAsking(t, r, true, nil)
	hello := rawFrame(t, conn)
	if _, ok := settingsOf(t, hello, "harnessSettings"); ok {
		t.Fatalf("the hello carried a block before any was known: %s", hello)
	}
	send(t, conn, map[string]any{"v": 1, "type": "ready", "harnessVersion": "1"})
	waitAttached(t, r.manager)
	r.surface.SetHarnessSettings(surfaceBlock(4, settingsSecret))
	frame := rawFrame(t, conn)
	block, _ := settingsOf(t, frame, "")
	if !strings.Contains(string(frame), `"type":"settings"`) || block.Revision != 4 || !bytes.Equal(block.Settings, []byte(settingsSecret)) {
		t.Fatalf("the plugin received %s", frame)
	}
	r.surface.SetHarnessSettings(surfaceBlock(4, settingsSecret))
	if extra := receiveWithin(t, conn, 200*time.Millisecond); extra != nil {
		t.Fatalf("the same block was sent twice: %v", extra)
	}
}

// Before `ready` too: the connection that completed its hello is the
// destination, attached or not yet ready.
func TestABlockReachesAPluginNotYetReady(t *testing.T) {
	r := newRig(t)
	conn := dialAsking(t, r, true, nil)
	rawFrame(t, conn)
	r.surface.SetHarnessSettings(surfaceBlock(1, `{}`))
	if block, _ := settingsOf(t, rawFrame(t, conn), ""); block.Revision != 1 {
		t.Fatalf("the plugin received revision %d", block.Revision)
	}
}

// Case 3: a plugin without the capability receives neither the field, the
// feature nor the frame.
func TestAPluginWithoutTheCapabilityReceivesNothing(t *testing.T) {
	r := newRig(t)
	r.surface.SetHarnessSettings(surfaceBlock(1, `{}`))
	conn := dialAsking(t, r, false, nil)
	hello := rawFrame(t, conn)
	if containsAny(featuresOf(t, hello), wire.FeatureHarnessSettings) {
		t.Fatalf("harnessSettings announced to a plugin that did not ask: %s", hello)
	}
	if _, ok := settingsOf(t, hello, "harnessSettings"); ok {
		t.Fatalf("the hello carried the block to a plugin that did not ask: %s", hello)
	}
	r.surface.SetHarnessSettings(surfaceBlock(2, `{}`))
	if extra := receiveWithin(t, conn, 200*time.Millisecond); extra != nil {
		t.Fatalf("a plugin that did not ask received %v", extra)
	}
}

// Case 4: the same block redelivered on a doorbell reconnect sends nothing —
// the host delivers it once, and the surface sends what it was handed.
func TestTheSameBlockOnADoorbellReconnectSendsNothing(t *testing.T) {
	r := newRig(t)
	open := func() contracts.DoorbellClaim {
		claim, err := r.host.OpenDoorbell(context.Background(), contracts.Handlers{
			OnRing: func(contracts.Ring) {}, OnCancel: func(string, contracts.CancelReason) {}, OnDisconnect: func(string) {},
			OnHarnessSettings: r.surface.SetHarnessSettings,
		})
		if err != nil {
			t.Fatal(err)
		}
		return claim
	}
	claim := open()
	conn := dialAsking(t, r, true, nil)
	rawFrame(t, conn)
	if err := r.host.SetHarnessSettings(5, json.RawMessage(`{"a":"b"}`)); err != nil {
		t.Fatal(err)
	}
	if block, _ := settingsOf(t, rawFrame(t, conn), ""); block.Revision != 5 {
		t.Fatalf("the plugin received revision %d", block.Revision)
	}
	_ = claim.Close()
	claim = open()
	t.Cleanup(func() { _ = claim.Close() })
	if err := r.host.SetHarnessSettings(5, json.RawMessage(`{"a":"b"}`)); err != nil {
		t.Fatal(err)
	}
	if extra := receiveWithin(t, conn, 200*time.Millisecond); extra != nil {
		t.Fatalf("the reconnect's same block reached the plugin again: %v", extra)
	}
}

// 🔴 A block that changes after a connection's hello was built goes to that
// connection as a frame right after the hello: no block is lost between the two.
func TestABlockChangedAfterTheHelloFollowsIt(t *testing.T) {
	r := newRig(t)
	r.surface.SetHarnessSettings(surfaceBlock(1, `{}`))
	var once sync.Once
	r.surface.afterHelloSent = func() {
		once.Do(func() {
			// The window: the hello carried revision 1; revision 2 lands before
			// the connection is the block's destination.
			newer := surfaceBlock(2, `{"k":"v"}`)
			r.surface.mu.Lock()
			r.surface.settings.latest = &newer
			r.surface.mu.Unlock()
		})
	}
	conn := dialAsking(t, r, true, nil)
	if block, _ := settingsOf(t, rawFrame(t, conn), "harnessSettings"); block.Revision != 1 {
		t.Fatalf("the hello carried revision %d", block.Revision)
	}
	if block, _ := settingsOf(t, rawFrame(t, conn), ""); block.Revision != 2 {
		t.Fatalf("the frame after the hello carried revision %d, want 2", block.Revision)
	}
	if extra := receiveWithin(t, conn, 200*time.Millisecond); extra != nil {
		t.Fatalf("a further frame: %v", extra)
	}
}

// A re-attach after a restart receives the latest block in its hello.
func TestAReattachingPluginReceivesTheLatestInItsHello(t *testing.T) {
	r := newRig(t)
	first := dialAsking(t, r, true, nil)
	rawFrame(t, first)
	r.surface.SetHarnessSettings(surfaceBlock(1, `{}`))
	rawFrame(t, first)
	_ = first.Close("")
	deadline := time.Now().Add(testwait.Eventually)
	for {
		r.surface.mu.Lock()
		gone := r.surface.settings.sink == nil
		r.surface.mu.Unlock()
		if gone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the closed connection stayed the destination")
		}
		time.Sleep(time.Millisecond)
	}
	r.surface.SetHarnessSettings(surfaceBlock(2, `{}`))
	again := dialAsking(t, r, true, nil)
	if block, _ := settingsOf(t, rawFrame(t, again), "harnessSettings"); block.Revision != 2 {
		t.Fatalf("the re-attached plugin's hello carried revision %d", block.Revision)
	}
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
