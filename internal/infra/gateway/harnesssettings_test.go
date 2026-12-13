package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/gateway"
	"github.com/uffici-ai/uffici-companion/internal/infra/gateway/gatewaytest"
	"github.com/uffici-ai/uffici-companion/internal/protocol"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

const (
	settingsAgentID = "e2a7f46c-aa42-48ec-ae37-a63815f4a700"
	// settingsMarker is secret-shaped, inside a settings value: it must reach the
	// handler byte-equal and no log line or file (#3433).
	settingsMarker = "sk-live-settings-marker-never-logged" // a fake — gitleaks:allow
)

func settingsBlock(revision int, settings string) protocol.HarnessSettings {
	return protocol.HarnessSettings{
		AgentID: settingsAgentID, OrganizationID: organizationID, Revision: revision, Settings: json.RawMessage(settings),
	}
}

// settingsHandlers are the rig's handlers plus a channel of delivered blocks
// and one of feature lists.
func openWithSettings(t *testing.T, host *gateway.Host) (chan contracts.HarnessSettings, chan []string) {
	t.Helper()
	blocks, features := make(chan contracts.HarnessSettings, 16), make(chan []string, 16)
	claim, err := host.OpenDoorbell(context.Background(), contracts.Handlers{
		OnRing: func(contracts.Ring) {}, OnCancel: func(string, contracts.CancelReason) {}, OnDisconnect: func(string) {},
		OnHarnessSettings:  func(block contracts.HarnessSettings) { blocks <- block },
		OnPlatformFeatures: func(list []string) { features <- list },
	})
	if err != nil {
		t.Fatalf("OpenDoorbell: %v", err)
	}
	t.Cleanup(func() { _ = claim.Close() })
	return blocks, features
}

func nextBlock(t *testing.T, blocks chan contracts.HarnessSettings) contracts.HarnessSettings {
	t.Helper()
	select {
	case block := <-blocks:
		return block
	case <-time.After(testwait.Eventually):
		t.Fatal("OnHarnessSettings was never called")
	}
	return contracts.HarnessSettings{}
}

func TestTheHellosBlockAndAFrameReachTheHandlerByteEqual(t *testing.T) {
	settings := `{"model":"gpt-6.2-sol","future.key":"` + settingsMarker + `"}`
	first := settingsBlock(3, settings)
	r := newRig(t, func(d *gatewaytest.Double) { d.SetHarnessSettings(&first) })
	blocks, _ := openWithSettings(t, r.host)
	got := nextBlock(t, blocks)
	if got.AgentID != settingsAgentID || got.OrganizationID != organizationID || got.Revision != 3 ||
		!bytes.Equal(got.Settings, []byte(settings)) {
		t.Fatalf("the hello's block arrived as %+v", got)
	}
	if kept, known := r.host.HarnessSettings(); !known || kept.Revision != 3 {
		t.Fatalf("HarnessSettings answered %+v %v", kept, known)
	}
	if err := r.double.SendSettings(settingsBlock(4, `{}`)); err != nil {
		t.Fatalf("SendSettings: %v", err)
	}
	if got := nextBlock(t, blocks); got.Revision != 4 || string(got.Settings) != `{}` {
		t.Fatalf("the frame's block arrived as %+v", got)
	}
	if refusals := r.double.Refusals(); len(refusals) != 0 {
		t.Fatalf("the double refused: %v", refusals)
	}
	if strings.Contains(r.logs.String(), settingsMarker) || strings.Contains(r.logs.String(), "gpt-6.2-sol") {
		t.Fatalf("a log line carries a settings value:\n%s", r.logs.String())
	}
}

// 🔴 A refused block is ONE warn line carrying its size, never a value, and the
// previous block stays — whatever made it unreadable.
func TestARefusedBlockIsOneWarnWithItsSizeAndThePreviousStays(t *testing.T) {
	first := settingsBlock(1, `{}`)
	r := newRig(t, func(d *gatewaytest.Double) { d.SetHarnessSettings(&first) })
	blocks, _ := openWithSettings(t, r.host)
	nextBlock(t, blocks)
	refused := []string{
		`{"type":"settings","v":1,"agentId":"` + settingsAgentID + `","organizationId":"` + organizationID + `","revision":2,"settings":["` + settingsMarker + `"]}`,
		`{"type":"settings","v":1,"organizationId":"` + organizationID + `","revision":2,"settings":{"k":"` + settingsMarker + `"}}`,
		`{"type":"settings","v":1,"agentId":"` + settingsAgentID + `","organizationId":"` + organizationID + `","revision":2,"settings":{"k":"` +
			settingsMarker + strings.Repeat("x", contracts.HarnessSettingsMaxBytes) + `"}}`,
	}
	for _, raw := range refused {
		if err := r.double.SendFrame([]byte(raw)); err != nil {
			t.Fatalf("SendFrame: %v", err)
		}
	}
	if err := r.double.SendSettings(settingsBlock(5, `{}`)); err != nil {
		t.Fatalf("SendSettings: %v", err)
	}
	if got := nextBlock(t, blocks); got.Revision != 5 {
		t.Fatalf("the next delivery is revision %d — a refused block was handed on", got.Revision)
	}
	logs := r.logs.String()
	if n := strings.Count(logs, `"msg":"harness settings refused"`); n != len(refused) {
		t.Fatalf("%d refusal lines for %d refused blocks:\n%s", n, len(refused), logs)
	}
	if !strings.Contains(logs, `"event":"harness_settings.refused"`) {
		t.Fatalf("the refusal line carries no event code:\n%s", logs)
	}
	if strings.Contains(logs, settingsMarker) {
		t.Fatalf("a log line carries the refused block's value:\n%s", logs)
	}
	if got := r.host.HarnessSettingsRefused(); got != len(refused[2]) {
		t.Fatalf("HarnessSettingsRefused is %d, want the last refusal's %d bytes", got, len(refused[2]))
	}
}

// 🔴 The block lives in memory only (#3433): nothing under the state directory
// holds it, whatever it carries.
func TestTheBlockIsNeverWrittenToDisk(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	double := gatewaytest.New()
	t.Cleanup(double.Close)
	block := settingsBlock(1, `{"future.key":"`+settingsMarker+`"}`)
	double.SetHarnessSettings(&block)
	double.SetPlatformFeatures([]string{"instanceFacts"})
	host, err := gateway.New(gateway.Options{
		BaseURL: double.URL(), Key: gatewaytest.Key, InstanceID: instanceID, HTTPClient: double.Client(),
		StateDir: stateDir, Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = host.Close() })
	blocks, _ := openWithSettings(t, host)
	nextBlock(t, blocks)
	if err := double.SendSettings(settingsBlock(2, `{"future.key":"`+settingsMarker+`"}`)); err != nil {
		t.Fatalf("SendSettings: %v", err)
	}
	nextBlock(t, blocks)
	files := 0
	err = filepath.WalkDir(stateDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		files++
		raw, readErr := os.ReadFile(path) //nolint:gosec // a test reading its own temp dir
		if readErr != nil {
			return readErr
		}
		if bytes.Contains(raw, []byte(settingsMarker)) {
			t.Fatalf("%s holds the block", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking the state dir: %v", err)
	}
	// Non-vacuity: the feature list was stored there, so the walk read a file.
	if files == 0 {
		t.Fatal("the state directory holds no file — the walk proved nothing")
	}
}

func TestAChangedFeatureListReachesTheHandler(t *testing.T) {
	r := newRig(t, func(d *gatewaytest.Double) { d.SetPlatformFeatures([]string{"instanceFacts"}) })
	_, features := openWithSettings(t, r.host)
	select {
	case list := <-features:
		if len(list) != 1 || list[0] != "instanceFacts" {
			t.Fatalf("OnPlatformFeatures heard %v", list)
		}
	case <-time.After(testwait.Eventually):
		t.Fatal("OnPlatformFeatures was never called")
	}
}

func instanceFacts(ready bool, model string) *contracts.InstanceFacts {
	return &contracts.InstanceFacts{
		Ready: &ready, SignInState: "unknown", Model: model, AdapterVersion: "0.4.1",
		SettingsInForce: json.RawMessage(`{"revision":2,"keys":{"model":{"state":"in_force","value":"` + model + `"}}}`),
	}
}

// 🔴 #3432: the instance's facts follow the instance — any number of changes
// inside one heartbeat window cause ONE reconnect carrying the last, and an
// equal report causes nothing.
func TestInstanceChangesInOneHeartbeatReconnectOnceWithTheLast(t *testing.T) {
	r := newRig(t, func(d *gatewaytest.Double) { d.HeartbeatSeconds = 1 })
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: instanceFacts(false, "gpt-6.2-sol")})
	r.open(t)
	r.connected(t)
	facts := r.double.ConnectFacts()
	if len(facts) != 1 || facts[0].Instance == nil || facts[0].Instance.Ready == nil || *facts[0].Instance.Ready {
		t.Fatalf("the first ticket carried %+v, want the instance not ready", facts)
	}
	// Three changes, well inside one heartbeat.
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: instanceFacts(true, "gpt-6.2-sol")})
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: instanceFacts(false, "gpt-6.2-sol")})
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: instanceFacts(true, "gpt-6.3")})
	waitFor(t, "a second connection", func() bool { return len(r.double.ConnectFacts()) >= 2 && r.double.Connected() })
	// The same facts again, and two more heartbeats: nothing more.
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: instanceFacts(true, "gpt-6.3")})
	time.Sleep(2500 * time.Millisecond)
	facts = r.double.ConnectFacts()
	if len(facts) != 2 {
		t.Fatalf("%d connections, want 2 — the changes were reported more than once", len(facts))
	}
	last := facts[1].Instance
	if last == nil || last.Model != "gpt-6.3" || last.Ready == nil || !*last.Ready {
		t.Fatalf("the second ticket carried %+v, want the last facts", last)
	}
	if refusals := r.double.Refusals(); len(refusals) != 0 {
		t.Fatalf("the double refused a connect body: %v", refusals)
	}
	select {
	case reason := <-r.ended:
		t.Fatalf("OnDisconnect heard %q — reporting the facts is not a disconnect", reason)
	default:
	}
}

func TestADetachedPluginIsReportedOnceAsNoInstance(t *testing.T) {
	r := newRig(t, func(d *gatewaytest.Double) { d.HeartbeatSeconds = 1 })
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: instanceFacts(true, "gpt-6.2-sol")})
	r.open(t)
	r.connected(t)
	r.host.SetConnectFacts(contracts.ConnectFacts{})
	waitFor(t, "a connection with no instance", func() bool {
		facts := r.double.ConnectFacts()
		return len(facts) == 2 && facts[1].Instance == nil
	})
}

func waitingFacts(openAnswers int) *contracts.InstanceFacts {
	ready := true
	return &contracts.InstanceFacts{
		Ready: &ready, SignInState: "signed_in", Model: "gpt-6.3", AdapterVersion: "0.4.1",
		SettingsInForce: json.RawMessage(`{"revision":3,"openAnswers":` + strconv.Itoa(openAnswers) +
			`,"keys":{"model":{"state":"waiting"}}}`),
	}
}

// 🔴 `settingsInForce.openAnswers` is a volatile count — a busy agent with a
// restart pending re-reports it on every answer. A report differing in it alone
// never reconnects the doorbell, however many heartbeats pass; a change to a
// key's state still reconnects exactly once, carrying the latest count.
func TestAnOpenAnswersCountAloneNeverReconnects(t *testing.T) {
	r := newRig(t, func(d *gatewaytest.Double) { d.HeartbeatSeconds = 1 })
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: waitingFacts(1)})
	r.open(t)
	r.connected(t)
	for count := 2; count <= 4; count++ {
		r.host.SetConnectFacts(contracts.ConnectFacts{Instance: waitingFacts(count)})
		time.Sleep(1200 * time.Millisecond)
	}
	if facts := r.double.ConnectFacts(); len(facts) != 1 {
		t.Fatalf("%d connections, want 1 — a changed openAnswers count reconnected the doorbell", len(facts))
	}
	settled := waitingFacts(4)
	settled.SettingsInForce = json.RawMessage(`{"revision":3,"keys":{"model":{"state":"in_force","value":"gpt-6.3"}}}`)
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: settled})
	waitFor(t, "a second connection", func() bool { return len(r.double.ConnectFacts()) >= 2 && r.double.Connected() })
	time.Sleep(2500 * time.Millisecond)
	facts := r.double.ConnectFacts()
	if len(facts) != 2 {
		t.Fatalf("%d connections, want 2 — a key's state change reconnects exactly once", len(facts))
	}
	if got := facts[1].Instance; got == nil || !bytes.Contains(got.SettingsInForce, []byte(`"in_force"`)) {
		t.Fatalf("the second ticket carried %+v, want the settled settings", got)
	}
}

// 🔴 #3592: a gateway that lists the facts frame takes a changed report on the
// OPEN connection — no second connect ticket, the connection unchanged, and the
// frame carries the latest facts at once (well inside one heartbeat). An equal
// report sends nothing more.
func TestAChangedReportRidesTheOpenDoorbellWhenTheGatewayTakesTheFrame(t *testing.T) {
	r := newRig(t, func(d *gatewaytest.Double) {
		d.HeartbeatSeconds = 30
		d.SetPlatformFeatures([]string{protocol.PlatformFeatureInstanceFactsFrame})
	})
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: instanceFacts(false, "gpt-6.2-sol")})
	r.open(t)
	r.connected(t)
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: instanceFacts(true, "gpt-6.3")})
	waitFor(t, "a facts frame", func() bool { return len(r.double.FactsFrames()) >= 1 })
	frames := r.double.FactsFrames()
	if got := frames[len(frames)-1]; got.Model != "gpt-6.3" || got.Ready == nil || !*got.Ready {
		t.Fatalf("the frame carried %+v, want the latest facts", got)
	}
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: instanceFacts(true, "gpt-6.3")})
	time.Sleep(300 * time.Millisecond)
	if n := len(r.double.FactsFrames()); n != len(frames) {
		t.Fatalf("%d frames after an equal report, want %d", n, len(frames))
	}
	if facts := r.double.ConnectFacts(); len(facts) != 1 {
		t.Fatalf("%d connections, want 1 — the change reconnected the doorbell", len(facts))
	}
	if refusals := r.double.Refusals(); len(refusals) != 0 {
		t.Fatalf("the double refused a frame: %v", refusals)
	}
}

// 🔴 A change set while the doorbell is connected but its hello not yet read —
// before the companion knows the gateway takes the frame — goes out the moment
// the hello lands, never at the next heartbeat. The release Check of
// 0.26.0-dev.452 timed out on exactly this race in the test above; the double's
// HelloLag holds the window open so it is met on every run.
func TestAChangeSetBeforeTheHelloRidesTheFrameOnceTheHelloLands(t *testing.T) {
	r := newRig(t, func(d *gatewaytest.Double) {
		d.HeartbeatSeconds = 30
		d.HelloLag = 400 * time.Millisecond
		d.SetPlatformFeatures([]string{protocol.PlatformFeatureInstanceFactsFrame})
	})
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: instanceFacts(false, "gpt-6.2-sol")})
	r.open(t)
	r.connected(t)
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: instanceFacts(true, "gpt-6.3")})
	// Well inside the 30 s heartbeat: only the hello can have sent it.
	deadline := time.Now().Add(testwait.Eventually)
	for len(r.double.FactsFrames()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the change set before the hello waited for the heartbeat")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := r.double.FactsFrames()[0]; got.Model != "gpt-6.3" || got.Ready == nil || !*got.Ready {
		t.Fatalf("the frame carried %+v, want the latest facts", got)
	}
	if facts := r.double.ConnectFacts(); len(facts) != 1 {
		t.Fatalf("%d connections, want 1 — the change reconnected the doorbell", len(facts))
	}
}
