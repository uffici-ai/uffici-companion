package surface

import (
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	memtransport "github.com/uffici-ai/uffici-companion/internal/infra/transport/memory"
	"github.com/uffici-ai/uffici-companion/internal/wire"
)

func instanceReport(t *testing.T, conn *memtransport.Conn, callID string, payload map[string]any) map[string]any {
	t.Helper()
	send(t, conn, map[string]any{"v": 1, "type": "call", "callId": callID, "op": wire.OpInstanceReport,
		"deadlineMs": 2000, "payload": payload})
	return receiveResult(t, conn)
}

// readyOf is InstanceFacts' readiness as one word, "absent" when not reported.
func readyOf(facts *contracts.InstanceFacts) string {
	switch {
	case facts == nil || facts.Ready == nil:
		return "absent"
	case *facts.Ready:
		return "ready"
	default:
		return "not_ready:" + facts.NotReadyReason
	}
}

func readyOfStatus(status PluginStatusReport) string {
	switch {
	case !status.Reported:
		return "absent"
	case status.Ready:
		return "ready"
	default:
		return "not_ready:" + status.Reason
	}
}

// 🔴 #3432: InstanceFacts' readiness IS PluginStatus() at every step — it
// computes none of its own — the report's facts are kept, the hello's two are
// kept within their bounds, any other key is dropped, and a detach clears all.
func TestInstanceFactsFollowThePluginAndItsStatus(t *testing.T) {
	var notified atomic.Int32
	r := newStatusRig(t)
	r.surface.onInstanceFacts = func() { notified.Add(1) }
	conn := dialAsking(t, r.rig, false, map[string]any{
		"model": "gpt-6.2-sol", "adapterVersion": "0.4.1", "account": "ana@example.com",
	})
	hello := receive(t, conn)
	features, _ := hello["features"].([]any)
	if !containsAny(features, wire.FeatureInstanceReport) {
		t.Fatalf("the hello does not announce instanceReport: %v", features)
	}
	step := func(what string) *contracts.InstanceFacts {
		t.Helper()
		facts := r.surface.InstanceFacts()
		if got, want := readyOf(facts), readyOfStatus(r.surface.PluginStatus()); got != want {
			t.Fatalf("%s: InstanceFacts says %s, PluginStatus says %s", what, got, want)
		}
		return facts
	}
	facts := step("after hello")
	if facts == nil || facts.Model != "gpt-6.2-sol" || facts.AdapterVersion != "0.4.1" || facts.Ready != nil {
		t.Fatalf("after hello: %+v", facts)
	}

	send(t, conn, map[string]any{"v": 1, "type": "ready", "harnessVersion": "1"})
	waitStatus(t, r.surface, func(s PluginStatusReport) bool { return s.Reported && s.Ready }, "ready")
	step("after ready")

	instanceReport(t, conn, "i1", map[string]any{"signInState": "unknown"})
	if facts := step("after a report"); facts.SignInState != "unknown" || facts.SettingsInForce != nil {
		t.Fatalf("after a report: %+v", facts)
	}
	report(t, conn, "s1", map[string]any{"ready": false, "reason": "sign_in_required"})
	if facts := step("after not ready"); facts.NotReadyReason != "sign_in_required" {
		t.Fatalf("after not ready: %+v", facts)
	}
	inForce := map[string]any{"revision": 2, "keys": map[string]any{
		"model":                    map[string]any{"state": "in_force", "value": "gpt-6.2-sol"},
		"sandbox.extraReadFolders": map[string]any{"state": "refused", "reason": "entry_refused", "entries": []any{map[string]any{"index": 0, "state": "refused", "reason": "missing"}}},
	}}
	instanceReport(t, conn, "i2", map[string]any{"signInState": "signed_in", "settingsInForce": inForce})
	facts = step("after settings in force")
	var got map[string]any
	if err := json.Unmarshal(facts.SettingsInForce, &got); err != nil || got["revision"] != float64(2) {
		t.Fatalf("settings in force kept as %s", facts.SettingsInForce)
	}

	// An equal report changes nothing — no notification.
	before := notified.Load()
	instanceReport(t, conn, "i3", map[string]any{"signInState": "signed_in", "settingsInForce": inForce})
	if after := notified.Load(); after != before {
		t.Fatalf("an equal report notified %d more time(s)", after-before)
	}

	_ = conn.Close("")
	deadline := time.Now().Add(2 * time.Second)
	for r.surface.InstanceFacts() != nil {
		if time.Now().After(deadline) {
			t.Fatal("the facts outlived the plugin")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestAFactOutsideItsBoundIsDroppedAndTheHelloAnswered(t *testing.T) {
	r := newRig(t)
	conn := dialAsking(t, r, false, map[string]any{"model": "a model with spaces", "adapterVersion": "0.4.1"})
	if hello := receive(t, conn); hello["type"] != "hello" {
		t.Fatalf("answered %v", hello)
	}
	if facts := r.surface.InstanceFacts(); facts == nil || facts.Model != "" || facts.AdapterVersion != "0.4.1" {
		t.Fatalf("kept %+v, want the model dropped and the adapter kept", facts)
	}
	_ = conn.Close("")

	// No adapter version: nothing the platform could keep, so no facts at all.
	r2 := newRig(t)
	conn2 := dialAsking(t, r2, false, map[string]any{"model": "gpt-6.2-sol"})
	receive(t, conn2)
	if facts := r2.surface.InstanceFacts(); facts != nil {
		t.Fatalf("facts without an adapter version: %+v", facts)
	}
}

func TestAMalformedInstanceReportChangesNothing(t *testing.T) {
	r := newRig(t)
	conn := dialAsking(t, r, false, map[string]any{"adapterVersion": "0.4.1"})
	receive(t, conn)
	keys := map[string]any{}
	for i := range 17 {
		keys["k"+string(rune('a'+i))] = map[string]any{"state": "in_force"}
	}
	for name, payload := range map[string]map[string]any{
		"a 17th key":       {"signInState": "unknown", "settingsInForce": map[string]any{"revision": 1, "keys": keys}},
		"an unknown state": {"signInState": "maybe"},
		"an account":       {"signInState": "unknown", "account": "ana@example.com"},
	} {
		result := instanceReport(t, conn, "bad", payload)
		if errorClass(result) != string(wire.ClassMalformedPayload) {
			t.Fatalf("%s was answered %v", name, result)
		}
	}
	if facts := r.surface.InstanceFacts(); facts == nil || facts.SignInState != "" {
		t.Fatalf("a malformed report changed the facts: %+v", facts)
	}
}

// 🔴 #3605: a report's model catalog is relayed byte for byte — compacted, never
// read — beside the instanceModels feature, and a changed catalog is a change.
func TestTheModelCatalogIsRelayedUnread(t *testing.T) {
	var notified atomic.Int32
	r := newStatusRig(t)
	r.surface.onInstanceFacts = func() { notified.Add(1) }
	conn := dialAsking(t, r.rig, false, map[string]any{"adapterVersion": "2.13.0"})
	hello := receive(t, conn)
	features, _ := hello["features"].([]any)
	if !containsAny(features, wire.FeatureInstanceModels) {
		t.Fatalf("the hello does not announce instanceModels: %v", features)
	}
	models := []any{
		map[string]any{"id": "gpt-6.2-sol", "efforts": []any{"low", "ultra"}},
		map[string]any{"id": "gpt-6-luna", "efforts": []any{"low"}},
	}
	instanceReport(t, conn, "m1", map[string]any{"signInState": "signed_in", "models": models})
	sent, _ := json.Marshal(models) // what the test's sender put on the wire
	if got, want := string(r.surface.InstanceFacts().Models), string(sent); got != want {
		t.Fatalf("relayed %s, want %s", got, want)
	}
	before := notified.Load()
	instanceReport(t, conn, "m2", map[string]any{"signInState": "signed_in", "models": models[:1]})
	if notified.Load() == before {
		t.Fatal("a changed catalog was not a change")
	}
	result := instanceReport(t, conn, "m3", map[string]any{"signInState": "signed_in",
		"models": []any{map[string]any{"id": "x", "name": "X", "efforts": []any{}}}})
	if result["error"] == nil {
		t.Fatalf("a catalog carrying a name was taken: %v", result)
	}
}
