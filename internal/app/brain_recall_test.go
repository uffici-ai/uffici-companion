package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/infra/gateway/gatewaytest"
	"github.com/uffici-ai/uffici-companion/internal/protocol"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

// 🔴 The whole daemon joins the plugin's ask to the recall that leaves (#4165):
// a plugin whose hello declared `brainRecall` has every recall ask Uffici for
// the agent's brain, where the platform lists the feature; one that did not
// asks for nothing. A closure dropped from the wiring fails here, not only in
// the Hermes conversation.
func TestTheDaemonAsksForTheBrainOnlyForAPluginThatDeclaredIt(t *testing.T) {
	for _, tc := range []struct {
		name         string
		capabilities map[string]any
		want         bool
	}{
		{"declared", map[string]any{"brainRecall": true}, true},
		{"not declared", map[string]any{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			double := gatewaytest.New()
			t.Cleanup(double.Close)
			double.SetPlatformFeatures([]string{protocol.PlatformFeatureBrainRecall})
			double.Seed(filesConversation, gatewaytest.Conversation{Offset: "1041", Entries: []protocol.Entry{{
				ID: "1042", Cursor: "1042", At: time.Now().UTC(), Kind: "message", Text: "the pump",
				Author: protocol.Author{Type: "user", ID: "u-1", Label: "Mona"},
			}}})
			config := doctorConfig(t, double)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan int, 1)
			go func() {
				code, _ := Run(ctx, config, &syncBuffer{})
				done <- code
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case <-done:
				case <-time.After(testwait.Eventually):
					t.Error("the daemon did not stop")
				}
			})
			waitUntil(t, "the doorbell", double.Connected)
			rig := filesRig{double: double, config: config}
			plugin, err := dialPluginHello(filepath.Join(config.Home, SocketFile), waitForToken(t, config.Home),
				map[string]any{"capabilities": tc.capabilities})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = plugin.conn.CloseNow() })
			callCtx, stop := context.WithTimeout(context.Background(), testwait.Eventually)
			defer stop()
			rig.ring(t)
			plugin.readFrame(callCtx, t, "brief")
			plugin.send(t, map[string]any{"v": 1, "type": "ack", "requestId": filesRequest, "outcome": "accepted", "session": "resumed"})
			got := plugin.call(callCtx, t, "c-recall", "memory.recall", map[string]any{"requestId": filesRequest, "query": "pump"})
			if got["error"] != nil {
				t.Fatalf("memory.recall answered %v", got)
			}
			calls := double.MemoryCalls()
			if len(calls) != 1 || calls[0].Op != "recall" || calls[0].Brain != tc.want {
				t.Fatalf("the platform saw %+v, want brain %v", calls, tc.want)
			}
		})
	}
}
