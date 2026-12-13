package app

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/gateway"
	"github.com/uffici-ai/uffici-companion/internal/infra/gateway/gatewaytest"
	wstransport "github.com/uffici-ai/uffici-companion/internal/infra/transport/websocket"
	"github.com/uffici-ai/uffici-companion/internal/protocol"
	"github.com/uffici-ai/uffici-companion/internal/registry"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

// settingsValueMarker is secret-shaped and inside a settings value: it must
// reach no log line, no file under $UFFICI_HOME and no doctor output (#3433).
const settingsValueMarker = "sk-live-app-settings-marker" // a fake — gitleaks:allow

// 🔴 #3433: the relay is reported by `uffici doctor` — a revision and a
// refusal's size, never a value — and the block is written nowhere under
// $UFFICI_HOME.
func TestTheDoctorReportsTheSettingsRelayAndTheBlockStaysInMemory(t *testing.T) {
	double := gatewaytest.New()
	t.Cleanup(double.Close)
	block := protocol.HarnessSettings{
		AgentID: "e2a7f46c-aa42-48ec-ae37-a63815f4a700", OrganizationID: "c0ffee00-1d2e-4f3a-8b4c-5d6e7f8a9b0c",
		Revision: 7, Settings: json.RawMessage(`{"future.key":"` + settingsValueMarker + `"}`),
	}
	double.SetHarnessSettings(&block)
	config := doctorConfig(t, double)
	startDaemon(t, config)
	waitUntil(t, "the block", func() bool {
		health, err := wstransport.ReadHealth(context.Background(), wireOptions(config))
		return err == nil && health.HarnessSettings != nil && health.HarnessSettings.Revision != nil &&
			*health.HarnessSettings.Revision == 7
	})
	refused := `{"type":"settings","v":1,"agentId":"","organizationId":"x","revision":8,"settings":{"k":"` + settingsValueMarker + `"}}`
	if err := double.SendFrame([]byte(refused)); err != nil {
		t.Fatalf("SendFrame: %v", err)
	}
	waitUntil(t, "the refusal", func() bool {
		health, err := wstransport.ReadHealth(context.Background(), wireOptions(config))
		return err == nil && health.HarnessSettings != nil && health.HarnessSettings.RefusedBytes == len(refused)
	})

	out := &syncBuffer{}
	if code := Doctor(context.Background(), config, out); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "settings relay") || !strings.Contains(out.String(), "revision 7 held") ||
		!strings.Contains(out.String(), "refused (") {
		t.Fatalf("the doctor did not report the relay:\n%s", out.String())
	}
	if strings.Contains(out.String(), settingsValueMarker) {
		t.Fatalf("the doctor printed a settings value:\n%s", out.String())
	}
	files := 0
	err := filepath.WalkDir(config.Home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || entry.Type()&fs.ModeSocket != 0 {
			return err
		}
		files++
		raw, readErr := os.ReadFile(path) //nolint:gosec // the test's own home
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(raw), settingsValueMarker) {
			t.Fatalf("%s holds the settings block", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking the home: %v", err)
	}
	if files == 0 {
		t.Fatal("the home holds no file — the walk proved nothing")
	}
}

func TestTheSettingsRelayLine(t *testing.T) {
	seven := 7
	for _, tc := range []struct {
		relay *wstransport.HealthHarnessSettings
		want  string
	}{
		{nil, "no settings block received"},
		{&wstransport.HealthHarnessSettings{Revision: &seven}, "revision 7 held"},
		{&wstransport.HealthHarnessSettings{RefusedBytes: 20000}, "no settings block received; the last block refused (20000 bytes) — the previous one stays"},
	} {
		if got := describeSettingsRelay(tc.relay); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.relay, got, tc.want)
		}
	}
}

// 🔴 #3432: an older platform is sent no instance; the first time a hello names
// `instanceFacts`, the companion redials exactly once to carry the facts; and a
// restart, the list kept from the last run, carries them on its first dial.
func TestTheInstanceIsSentOnlyToAPlatformThatTakesItAndRedialedOnce(t *testing.T) {
	ready := true
	facts := func() *contracts.InstanceFacts {
		return &contracts.InstanceFacts{Ready: &ready, SignInState: "unknown", Model: "gpt-6.2-sol", AdapterVersion: "0.4.1"}
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	double := gatewaytest.New()
	double.HeartbeatSeconds = 1
	t.Cleanup(double.Close)
	newHost := func() *gateway.Host {
		host, err := gateway.New(gateway.Options{
			BaseURL: double.URL(), Key: gatewaytest.Key, InstanceID: "d4c3b2a1-f6e5-4d7c-8b9a-0f1e2d3c4b5a",
			HTTPClient: double.Client(), StateDir: stateDir,
			Sleep: func(context.Context, time.Duration) error { return nil },
		})
		if err != nil {
			t.Fatalf("gateway.New: %v", err)
		}
		return host
	}
	open := func(host *gateway.Host) contracts.DoorbellClaim {
		setInstanceFacts(host, facts)
		claim, err := host.OpenDoorbell(context.Background(), contracts.Handlers{
			OnRing: func(contracts.Ring) {}, OnCancel: func(string, contracts.CancelReason) {}, OnDisconnect: func(string) {},
			OnPlatformFeatures: func([]string) { setInstanceFacts(host, facts) },
		})
		if err != nil {
			t.Fatalf("OpenDoorbell: %v", err)
		}
		return claim
	}

	// An older platform: no feature, no instance, and the agent connects.
	host := newHost()
	claim := open(host)
	waitUntil(t, "the doorbell", double.Connected)
	time.Sleep(1500 * time.Millisecond)
	if got := double.ConnectFacts(); len(got) != 1 || got[0].Instance != nil {
		t.Fatalf("an older platform was sent %+v", got)
	}
	_ = claim.Close()
	_ = host.Close()

	// The platform takes it: the first dial knew nothing of it, so it redials
	// ONCE — the hellos that follow name the feature again and change nothing.
	if err := os.RemoveAll(stateDir); err != nil {
		t.Fatal(err)
	}
	double.SetPlatformFeatures([]string{contracts.FeatureInstanceFacts})
	host = newHost()
	claim = open(host)
	waitUntil(t, "a dial carrying the instance", func() bool {
		got := double.ConnectFacts()
		return len(got) == 3 && got[2].Instance != nil
	})
	time.Sleep(2500 * time.Millisecond)
	got := double.ConnectFacts()
	if len(got) != 3 || got[1].Instance != nil || got[2].Instance.AdapterVersion != "0.4.1" {
		t.Fatalf("connects %+v, want one without the instance and ONE redial with it", got)
	}
	_ = claim.Close()
	_ = host.Close()

	// A restart: the stored list says the platform takes it, so the first dial does.
	host = newHost()
	claim = open(host)
	t.Cleanup(func() { _ = claim.Close(); _ = host.Close() })
	waitUntil(t, "the restart's dial", func() bool { return len(double.ConnectFacts()) == 4 })
	if first := double.ConnectFacts()[3]; first.Instance == nil {
		t.Fatalf("the restart's first dial carried no instance: %+v", first)
	}
	if refusals := double.Refusals(); len(refusals) != 0 {
		t.Fatalf("the double refused a connect body: %v", refusals)
	}
}

// settingsFixturePath finds fixture/settings.json from the module root.
func settingsFixturePath(t *testing.T) string {
	t.Helper()
	return filepath.Join(filepath.Dir(fixturePath(t)), "settings.json")
}

// 🔴 #3433 + #3432 in fixture mode: `setSettings` reaches a plugin that asked,
// byte for byte; the plugin's `instance.report` becomes one `instance report`
// line — states, reasons, indexes, never a value or a path — and
// `expectInstanceReport` passes on it. #3606: the report carried
// catalogRefresh, so `refreshCatalog` reaches the plugin as a `refresh` frame.
func TestAFixtureRunRelaysSettingsAndReadsTheInstanceReport(t *testing.T) {
	home := shortHome(t)
	token, err := EnsureToken(home, "")
	if err != nil {
		t.Fatalf("EnsureToken: %v", err)
	}
	socket := filepath.Join(home, SocketFile)
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Eventually)
	defer cancel()

	logSink := &syncBuffer{}
	done := make(chan int, 1)
	go func() {
		code, _ := Run(ctx, Config{
			Home: home, FixturePath: settingsFixturePath(t), Once: true,
			Transport: contracts.TransportSocket, SocketPath: socket,
			AgentsHost: registry.KindFixture, Version: "test",
		}, logSink)
		done <- code
	}()

	plugin, err := dialPluginHello(socket, token, map[string]any{
		"capabilities": map[string]any{"harnessSettings": map[string]any{}},
		"instance":     map[string]any{"model": "gpt-5.5-sol", "adapterVersion": "0.4.1"},
	})
	if err != nil {
		t.Fatalf("dialling: %v", err)
	}
	features, _ := plugin.hello["features"].([]any)
	if !containsFeature(features, "harnessSettings") || !containsFeature(features, "instanceReport") {
		t.Fatalf("the hello announced %v", features)
	}
	received := make(chan []byte, 1)
	refreshed := make(chan []byte, 1)
	// 🔴 The relay is fire-and-forget (SendRefresh sends from its own goroutine), so the
	// script's ring can overtake it and the run can end — Once — before the frame is written:
	// on a loaded runner the plugin never saw it (#3626). The stand-in answers the brief only
	// once the refresh is here, so the run cannot end first: an event, not a longer clock.
	refreshSeen := make(chan struct{})
	var refreshOnce sync.Once
	go func() {
		for {
			_, raw, readErr := plugin.conn.Read(ctx)
			if readErr != nil {
				return
			}
			var frame map[string]any
			if json.Unmarshal(raw, &frame) != nil {
				continue
			}
			switch frame["type"] {
			case "settings":
				received <- raw
				plugin.send(t, map[string]any{"v": 1, "type": "call", "callId": "c1", "op": "instance.report",
					"deadlineMs": 5000, "payload": map[string]any{"signInState": "signed_in", "settingsInForce": map[string]any{
						"revision": 2, "keys": map[string]any{
							"model": map[string]any{"state": "in_force", "value": "gpt-5.5-sol"},
							"sandbox.extraReadFolders": map[string]any{"state": "refused", "reason": "entry_refused",
								"entries": []any{map[string]any{"index": 0, "state": "refused", "reason": "missing"}}},
						}}, "catalogRefresh": map[string]any{}}})
			case "refresh":
				select {
				case refreshed <- raw:
					refreshOnce.Do(func() { close(refreshSeen) })
				default:
				}
			case "brief":
				requestID, _ := frame["requestId"].(string)
				go func() {
					select {
					case <-refreshSeen:
					case <-ctx.Done():
						return
					}
					plugin.send(t, map[string]any{"v": 1, "type": "ack", "requestId": requestID, "outcome": "accepted", "session": "fresh"})
					plugin.send(t, map[string]any{"v": 1, "type": "done", "requestId": requestID, "outcome": "answered"})
				}()
			}
		}
	}()

	select {
	case code := <-done:
		if code != ExitOK {
			t.Fatalf("exit %d.\nMisses:\n%s", code, logSink.misses())
		}
	case <-ctx.Done():
		t.Fatal("the run never finished")
	}
	select {
	case raw := <-received:
		if !strings.Contains(string(raw), `"settings":{"model":"gpt-5.5-sol","sandbox.extraReadFolders":["/srv/shared"]}`) {
			t.Fatalf("the plugin received %s", raw)
		}
	default:
		t.Fatal("the plugin never received the settings frame")
	}
	select {
	case raw := <-refreshed:
		if string(raw) != `{"v":1,"type":"refresh","refreshId":4}` {
			t.Fatalf("the plugin received %s", raw)
		}
	case <-time.After(testwait.Eventually):
		t.Fatal("the plugin never received the refresh frame")
	}
	logged := logSink.String()
	if !strings.Contains(logged, `"msg":"instance report"`) ||
		!strings.Contains(logged, "sandbox.extraReadFolders=refused/entry_refused[0:refused/missing]") {
		t.Fatalf("no instance report line:\n%s", logged)
	}
	for _, secret := range []string{"gpt-5.5-sol", "/srv/shared"} {
		if strings.Contains(logged, secret) {
			t.Fatalf("the run log carries %q", secret)
		}
	}
}

func containsFeature(features []any, want string) bool {
	for _, feature := range features {
		if feature == want {
			return true
		}
	}
	return false
}
