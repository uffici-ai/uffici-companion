package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/infra/gateway/gatewaytest"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

// 🔴 #3606, end to end through the daemon: the platform's `refresh` reaches a
// plugin whose last instance report carried catalogRefresh, as the local wire's
// `refresh` frame with the same id — and never one whose report did not.
func TestARefreshFromThePlatformReachesOnlyAPluginThatAnswersIt(t *testing.T) {
	double := gatewaytest.New()
	t.Cleanup(double.Close)
	config := doctorConfig(t, double)
	token, err := EnsureToken(config.Home, "")
	if err != nil {
		t.Fatalf("EnsureToken: %v", err)
	}
	startDaemon(t, config)
	waitUntil(t, "the doorbell", double.Connected)

	plugin, err := dialPluginHello(config.SocketPath, token, map[string]any{
		"instance": map[string]any{"adapterVersion": "0.4.1"},
	})
	if err != nil {
		t.Fatalf("dialling: %v", err)
	}
	t.Cleanup(func() { _ = plugin.conn.CloseNow() })
	features, _ := plugin.hello["features"].([]any)
	if !containsFeature(features, "catalogRefresh") {
		t.Fatalf("the hello announced %v, want catalogRefresh", features)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	frames := make(chan map[string]any, 16)
	go func() {
		for {
			_, raw, readErr := plugin.conn.Read(ctx)
			if readErr != nil {
				return
			}
			var frame map[string]any
			if json.Unmarshal(raw, &frame) == nil {
				frames <- frame
			}
		}
	}()
	next := func(want string, within time.Duration) map[string]any {
		t.Helper()
		deadline := time.After(within)
		for {
			select {
			case frame := <-frames:
				if frame["type"] == want {
					return frame
				}
			case <-deadline:
				return nil
			}
		}
	}
	report := func(callID string, payload map[string]any) {
		t.Helper()
		plugin.send(t, map[string]any{"v": 1, "type": "call", "callId": callID, "op": "instance.report",
			"deadlineMs": 5000, "payload": payload})
		if result := next("result", testwait.Eventually); result == nil || result["error"] != nil {
			t.Fatalf("the report was answered %v", result)
		}
	}
	refresh := func(id int64) {
		t.Helper()
		waitUntil(t, "the doorbell", double.Connected)
		if err := double.SendRefresh(id); err != nil {
			t.Fatalf("SendRefresh: %v", err)
		}
	}

	report("r1", map[string]any{"signInState": "signed_in"})
	refresh(1)
	if frame := next("refresh", 500*time.Millisecond); frame != nil {
		t.Fatalf("a plugin whose report carried no catalogRefresh was sent %v", frame)
	}
	report("r2", map[string]any{"signInState": "signed_in", "catalogRefresh": map[string]any{}})
	refresh(2)
	frame := next("refresh", testwait.Eventually)
	if frame == nil || frame["refreshId"] != float64(2) || frame["v"] != float64(1) {
		t.Fatalf("the plugin was sent %v, want refresh 2", frame)
	}
}
