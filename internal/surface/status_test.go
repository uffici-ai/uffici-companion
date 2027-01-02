package surface

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/memory"
	memtransport "github.com/uffici-ai/uffici-companion/internal/infra/transport/memory"
	"github.com/uffici-ai/uffici-companion/internal/requests"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
	"github.com/uffici-ai/uffici-companion/internal/wire"
)

// closeRecord is one close the stand-in gateway saw.
type closeRecord struct {
	requestID  string
	outcome    contracts.Outcome
	errorClass string
}

// closingHost is the memory host that also records each close's class — what
// the platform turns into its "did not answer" note.
type closingHost struct {
	*memory.Host
	mu     sync.Mutex
	closes []closeRecord
}

func (h *closingHost) CloseRequest(ctx context.Context, requestID string, outcome contracts.Outcome, errorClass string) error {
	h.mu.Lock()
	h.closes = append(h.closes, closeRecord{requestID, outcome, errorClass})
	h.mu.Unlock()
	return h.Host.CloseRequest(ctx, requestID, outcome, errorClass)
}

func (h *closingHost) seen() []closeRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]closeRecord(nil), h.closes...)
}

// lockedBuffer is a log sink the surface's goroutines write to safely.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// lines returns the log lines whose message is msg.
func (b *lockedBuffer) lines(msg string) []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for _, raw := range strings.Split(b.buf.String(), "\n") {
		var line map[string]any
		if json.Unmarshal([]byte(raw), &line) == nil && line["msg"] == msg {
			out = append(out, line)
		}
	}
	return out
}

type statusRig struct {
	*rig
	host     *closingHost
	stateDir string
	logs     *lockedBuffer
	clock    *time.Time
	clockMu  *sync.Mutex
}

func newStatusRig(t *testing.T) *statusRig {
	t.Helper()
	host := &closingHost{Host: memory.New()}
	host.Seed("conv_1", "c0001", []contracts.Entry{{ID: "e1", Cursor: "c0001", Kind: "message", Text: "first",
		Author: contracts.Author{Type: "member", ID: "m1", Label: "Ana"}}})
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	manager := requests.New(host, requests.Options{Now: clock})
	listener := memtransport.NewListener("memory://status")
	logs := &lockedBuffer{}
	stateDir := filepath.Join(t.TempDir(), StateDir)
	surface, err := New(listener, manager, Options{
		Token: testToken, Version: "0.1.0", StateDir: stateDir, Now: clock,
		Logger: slog.New(slog.NewJSONHandler(logs, nil)),
		Calls: map[string]CallHandler{
			wire.OpLogsPush: func(context.Context, json.RawMessage) (json.RawMessage, error) {
				return json.RawMessage(`{"accepted":0,"dropped":0}`), nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = surface.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
	})
	return &statusRig{
		rig:  &rig{surface: surface, listener: listener, host: host.Host, manager: manager, cancel: cancel},
		host: host, stateDir: stateDir, logs: logs, clock: &now, clockMu: &clockMu,
	}
}

func (r *statusRig) advance(d time.Duration) {
	r.clockMu.Lock()
	*r.clock = r.clock.Add(d)
	r.clockMu.Unlock()
}

func (r *statusRig) now() time.Time {
	r.clockMu.Lock()
	defer r.clockMu.Unlock()
	return *r.clock
}

// report sends `status.report` and returns its result frame.
func report(t *testing.T, conn *memtransport.Conn, callID string, payload map[string]any) map[string]any {
	t.Helper()
	send(t, conn, map[string]any{"v": 1, "type": "call", "callId": callID, "op": wire.OpStatusReport,
		"deadlineMs": 2000, "payload": payload})
	result := receive(t, conn)
	if result["type"] != "result" || result["callId"] != callID {
		t.Fatalf("the report was answered %v", result)
	}
	return result
}

func (r *statusRig) ring(t *testing.T, requestID string) {
	t.Helper()
	if err := r.manager.OnRing(context.Background(), contracts.Ring{
		RequestID: requestID, ConversationID: "conv_1", RingID: "ring_" + requestID, Reason: "mentioned",
		ThroughCursor: "c0001", Deadline: r.now().Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
}

func readStatusFile(t *testing.T, dir string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, PluginStatusFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]any
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	return file
}

func waitStatus(t *testing.T, s *Surface, want func(PluginStatusReport) bool, what string) {
	t.Helper()
	deadline := time.Now().Add(testwait.Eventually)
	for !want(s.PluginStatus()) {
		if time.Now().After(deadline) {
			t.Fatalf("PluginStatus never became %s; it is %+v", what, s.PluginStatus())
		}
		time.Sleep(time.Millisecond)
	}
}

// 🔴 #3255: a ready plugin that says its instance cannot answer is treated as
// one that never said `ready` — its rings are held and expire `no_runtime` with
// nothing posted, every other op still answered — and `{ready: true}` briefs
// what is held.
func TestAStatusReportHoldsDeliveryAndItsReturnBriefs(t *testing.T) {
	r := newStatusRig(t)
	conn := r.attach(t, testToken)
	hello := receive(t, conn)
	features, _ := hello["features"].([]any)
	if !containsAny(features, wire.FeatureStatusReport) {
		t.Fatalf("the hello lists %v, without statusReport", features)
	}
	waitStatus(t, r.surface, func(s PluginStatusReport) bool { return s.Reported && s.Ready }, "ready")
	if file := readStatusFile(t, r.stateDir); file == nil || file["ready"] != true {
		t.Fatalf("after the ready frame the state file is %v", file)
	}

	result := report(t, conn, "s1", map[string]any{"ready": false, "reason": wire.StatusSignInRequired})
	if result["error"] != nil {
		t.Fatalf("the report was refused: %v", result["error"])
	}
	status := r.surface.PluginStatus()
	if !status.Reported || status.Ready || status.Reason != wire.StatusSignInRequired {
		t.Fatalf("after the report PluginStatus is %+v", status)
	}
	info, err := os.Stat(filepath.Join(r.stateDir, PluginStatusFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the state file: %v %v", info, err)
	}
	if dir, err := os.Stat(r.stateDir); err != nil || dir.Mode().Perm() != 0o700 {
		t.Fatalf("the state directory: %v %v", dir, err)
	}
	if file := readStatusFile(t, r.stateDir); file["ready"] != false || file["reason"] != wire.StatusSignInRequired || file["since"] == "" {
		t.Fatalf("the state file holds %v", file)
	}
	if warns := r.logs.lines("plugin not ready"); len(warns) != 1 || warns[0]["level"] != "WARN" || warns[0]["reason"] != wire.StatusSignInRequired {
		t.Fatalf("the not-ready lines are %v", warns)
	}
	// The same report again changes nothing.
	report(t, conn, "s2", map[string]any{"ready": false, "reason": wire.StatusSignInRequired})
	if warns := r.logs.lines("plugin not ready"); len(warns) != 1 {
		t.Fatalf("a repeated report wrote %d lines", len(warns))
	}

	// A ring is held: no brief.
	r.ring(t, "req_1")
	if frame := receiveWithin(t, conn, 150*time.Millisecond); frame != nil {
		t.Fatalf("a held plugin was sent a %v", frame["type"])
	}
	// Every other op is still answered.
	send(t, conn, map[string]any{"v": 1, "type": "call", "callId": "l1", "op": wire.OpLogsPush, "deadlineMs": 2000,
		"payload": map[string]any{"lines": []any{}}})
	if pushed := receive(t, conn); pushed["type"] != "result" || pushed["callId"] != "l1" || pushed["error"] != nil {
		t.Fatalf("logs.push was answered %v", pushed)
	}
	// At its deadline the held ring closes error / no_runtime, nothing posted.
	r.advance(2 * time.Minute)
	if err := r.manager.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	closes := r.host.seen()
	if len(closes) != 1 || closes[0].requestID != "req_1" || closes[0].outcome != contracts.OutcomeError || closes[0].errorClass != "no_runtime" {
		t.Fatalf("the stand-in gateway saw %+v, want one error / no_runtime", closes)
	}
	if posts := r.host.PostExtras(); len(posts) != 0 {
		t.Fatalf("something was posted: %v", posts)
	}
	if frame := receiveWithin(t, conn, 100*time.Millisecond); frame != nil {
		t.Fatalf("the held plugin was sent a %v for a request it never saw", frame["type"])
	}

	// Ready again: what is held now is briefed.
	r.ring(t, "req_2")
	send(t, conn, map[string]any{"v": 1, "type": "call", "callId": "s3", "op": wire.OpStatusReport,
		"deadlineMs": 2000, "payload": map[string]any{"ready": true}})
	// The release briefs what is held; the report's result may come either side.
	byType := map[string]map[string]any{}
	for range 2 {
		frame := receive(t, conn)
		byType[frame["type"].(string)] = frame
	}
	if brief := byType["brief"]; brief == nil || brief["requestId"] != "req_2" {
		t.Fatalf("after ready again the companion sent %v", byType)
	}
	if result := byType["result"]; result == nil || result["callId"] != "s3" || result["error"] != nil {
		t.Fatalf("the report was answered %v", byType)
	}
	if file := readStatusFile(t, r.stateDir); file["ready"] != true || file["reason"] != nil {
		t.Fatalf("the state file says %v", file)
	}
	if infos := r.logs.lines("plugin ready again"); len(infos) != 1 || infos[0]["level"] != "INFO" {
		t.Fatalf("the ready-again lines are %v", infos)
	}
	if status := r.surface.PluginStatus(); !status.Reported || !status.Ready || status.Reason != "" {
		t.Fatalf("PluginStatus is %+v", status)
	}
}

// `status.report` never stands in for the `ready` frame: a report before it is
// accepted, `{ready: true}` delivers nothing and reads "no report yet".
func TestAStatusReportBeforeReadyIsAcceptedAndDeliversNothing(t *testing.T) {
	r := newStatusRig(t)
	conn := r.dial(t, testToken, true)
	receive(t, conn)
	if status := r.surface.PluginStatus(); status.Reported {
		t.Fatalf("before any frame PluginStatus is %+v", status)
	}
	if readStatusFile(t, r.stateDir) != nil {
		t.Fatal("a state file exists before any report")
	}

	report(t, conn, "s1", map[string]any{"ready": false, "reason": wire.StatusDrift})
	if status := r.surface.PluginStatus(); !status.Reported || status.Ready || status.Reason != wire.StatusDrift {
		t.Fatalf("after a not-ready report PluginStatus is %+v", status)
	}
	report(t, conn, "s2", map[string]any{"ready": true})
	if status := r.surface.PluginStatus(); status.Reported || status.Ready {
		t.Fatalf("{ready: true} before the ready frame reads %+v, want no report yet", status)
	}
	if readStatusFile(t, r.stateDir) != nil {
		t.Fatal("the state file outlived a report of no report")
	}
	r.ring(t, "req_1")
	if frame := receiveWithin(t, conn, 150*time.Millisecond); frame != nil {
		t.Fatalf("a plugin that never sent ready was sent a %v", frame["type"])
	}
	if r.manager.Attached() {
		t.Fatal("a status report attached a plugin that never sent ready")
	}

	// A not-ready report and THEN the ready frame: attached, and still held.
	report(t, conn, "s3", map[string]any{"ready": false, "reason": wire.StatusMachinePolicy})
	send(t, conn, map[string]any{"v": 1, "type": "ready"})
	waitAttached(t, r.manager)
	if frame := receiveWithin(t, conn, 150*time.Millisecond); frame != nil {
		t.Fatalf("a plugin that reported it cannot answer was sent a %v at ready", frame["type"])
	}
	if status := r.surface.PluginStatus(); status.Ready || status.Reason != wire.StatusMachinePolicy {
		t.Fatalf("PluginStatus is %+v", status)
	}
}

// A report the op's schema refuses changes nothing.
func TestAMalformedStatusReportChangesNothing(t *testing.T) {
	r := newStatusRig(t)
	conn := r.attach(t, testToken)
	receive(t, conn)
	waitStatus(t, r.surface, func(s PluginStatusReport) bool { return s.Ready }, "ready")
	before := r.surface.PluginStatus()
	for i, payload := range []map[string]any{
		{"ready": false, "reason": "tired"},
		{"ready": true, "reason": wire.StatusDrift},
		{"ready": false},
	} {
		result := report(t, conn, "bad"+string(rune('a'+i)), payload)
		errFrame, _ := result["error"].(map[string]any)
		if errFrame == nil || errFrame["class"] != string(wire.ClassMalformedPayload) {
			t.Errorf("%v was answered %v", payload, result)
		}
	}
	if after := r.surface.PluginStatus(); after != before {
		t.Fatalf("a refused report moved the status from %+v to %+v", before, after)
	}
}

// The accessor's whole life: no report, ready after the frame, not ready with
// the reason, and no report again — with the state file absent exactly when
// nothing is reported.
func TestPluginStatusFollowsTheConnection(t *testing.T) {
	r := newStatusRig(t)
	conn := r.attach(t, testToken)
	receive(t, conn)
	waitStatus(t, r.surface, func(s PluginStatusReport) bool { return s.Reported && s.Ready }, "ready")
	if since := r.surface.PluginStatus().Since; !since.Equal(r.now()) {
		t.Fatalf("since is %v, want the clock's %v", since, r.now())
	}
	report(t, conn, "s1", map[string]any{"ready": false, "reason": wire.StatusModeRefused})
	if status := r.surface.PluginStatus(); status.Ready || status.Reason != wire.StatusModeRefused {
		t.Fatalf("PluginStatus is %+v", status)
	}
	_ = conn.Close("")
	waitStatus(t, r.surface, func(s PluginStatusReport) bool { return !s.Reported }, "not reported")
	if status := r.surface.PluginStatus(); status != (PluginStatusReport{}) {
		t.Fatalf("after the disconnect PluginStatus is %+v", status)
	}
	deadline := time.Now().Add(testwait.Eventually)
	for readStatusFile(t, r.stateDir) != nil {
		if time.Now().After(deadline) {
			t.Fatal("the state file outlived the plugin")
		}
		time.Sleep(time.Millisecond)
	}
	// A restarted plugin starts held, as always, with no report.
	again := r.dial(t, testToken, true)
	receive(t, again)
	if status := r.surface.PluginStatus(); status.Reported {
		t.Fatalf("a new connection starts reported: %+v", status)
	}
}

func TestReadPluginStatus(t *testing.T) {
	dir := t.TempDir()
	if got, err := ReadPluginStatus(dir); err != nil || got.Reported {
		t.Fatalf("an absent file reads %+v %v", got, err)
	}
	since := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	if err := writePluginStatus(dir, PluginStatusReport{Reported: true, Reason: wire.StatusDrift, Since: since}); err != nil {
		t.Fatal(err)
	}
	got, err := ReadPluginStatus(dir)
	if err != nil || !got.Reported || got.Ready || got.Reason != wire.StatusDrift || !got.Since.Equal(since) {
		t.Fatalf("read %+v %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(dir, PluginStatusFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPluginStatus(dir); err == nil {
		t.Fatal("a broken file read cleanly")
	}
}

func waitAttached(t *testing.T, manager *requests.Manager) {
	t.Helper()
	deadline := time.Now().Add(testwait.Eventually)
	for !manager.Attached() {
		if time.Now().After(deadline) {
			t.Fatal("never attached")
		}
		time.Sleep(time.Millisecond)
	}
}

func containsAny(list []any, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// #3255: `conversationFolders` is announced only beside `files`, and only when
// `files.folder` is served; a hello carrying a capability or a key this
// companion does not know is answered, and neither reaches its state.
func TestConversationFoldersAreAdvertisedOnlyBesideFiles(t *testing.T) {
	noop := func(context.Context, json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`{}`), nil }
	for _, tc := range []struct {
		name      string
		calls     map[string]CallHandler
		workspace string
		want      bool
	}{
		{"all three", map[string]CallHandler{wire.OpFilesDownload: noop, wire.OpFilesUpload: noop, wire.OpFilesFolder: noop}, "/w", true},
		{"no folder op", map[string]CallHandler{wire.OpFilesDownload: noop, wire.OpFilesUpload: noop}, "/w", false},
		{"no files", map[string]CallHandler{wire.OpFilesFolder: noop}, "/w", false},
		{"no workspace", map[string]CallHandler{wire.OpFilesDownload: noop, wire.OpFilesUpload: noop, wire.OpFilesFolder: noop}, "", false},
	} {
		r := newRigWith(t, Options{Calls: tc.calls, Workspace: tc.workspace})
		conn, err := r.listener.Dial()
		if err != nil {
			t.Fatal(err)
		}
		send(t, conn, map[string]any{
			"v": 1, "type": "hello", "harness": "h", "harnessVersion": "1", "pluginVersion": "1",
			"token": testToken, "contextBudgetTokens": 1000,
			"capabilities":           map[string]any{"conversationFolders": true, "brainRecall": true, "somethingNewer": map[string]any{"x": 1}},
			"aFieldFromANewerPlugin": "ignored",
		})
		hello := receive(t, conn)
		if hello["type"] != "hello" {
			t.Fatalf("%s: answered %v", tc.name, hello)
		}
		features, _ := hello["features"].([]any)
		if got := containsAny(features, wire.FeatureConversationFolders); got != tc.want {
			t.Errorf("%s: conversationFolders announced %v, want %v (%v)", tc.name, got, tc.want, features)
		}
		if !r.surface.ConversationFoldersAsked() {
			t.Errorf("%s: the plugin's ask was not kept", tc.name)
		}
		// #4165: the brain ask is kept the same way, and dropped with the plugin.
		if !r.surface.BrainRecallAsked() {
			t.Errorf("%s: the plugin's brain ask was not kept", tc.name)
		}
		_ = conn.Close("")
		deadline := time.Now().Add(testwait.Eventually)
		for r.surface.ConversationFoldersAsked() || r.surface.BrainRecallAsked() {
			if time.Now().After(deadline) {
				t.Fatalf("%s: the ask outlived the plugin", tc.name)
			}
			time.Sleep(time.Millisecond)
		}
	}
}

// #3515: the plugin's word for which part of its instance drifted is kept for
// the doctor, logged, and read back; a new detail under the same reason is a
// change.
func TestAStatusReportKeepsItsDetail(t *testing.T) {
	r := newStatusRig(t)
	conn := r.attach(t, testToken)
	receive(t, conn)
	waitStatus(t, r.surface, func(s PluginStatusReport) bool { return s.Reported && s.Ready }, "ready")

	report(t, conn, "d1", map[string]any{"ready": false, "reason": wire.StatusDrift, "detail": "unknown_file"})
	if status := r.surface.PluginStatus(); status.Reason != wire.StatusDrift || status.Detail != "unknown_file" {
		t.Fatalf("PluginStatus is %+v", status)
	}
	if file := readStatusFile(t, r.stateDir); file["detail"] != "unknown_file" {
		t.Fatalf("the state file holds %v", file)
	}
	if read, err := ReadPluginStatus(r.stateDir); err != nil || read.Detail != "unknown_file" {
		t.Fatalf("read back %+v %v", read, err)
	}
	report(t, conn, "d2", map[string]any{"ready": false, "reason": wire.StatusDrift, "detail": "config_hash"})
	warns := r.logs.lines("plugin not ready")
	if len(warns) != 2 || warns[1]["detail"] != "config_hash" {
		t.Fatalf("the not-ready lines are %v", warns)
	}
	// A detail that is not one word is refused by the schema, and changes nothing.
	result := report(t, conn, "d3", map[string]any{"ready": false, "reason": wire.StatusDrift, "detail": "/root/x"})
	if result["error"] == nil || r.surface.PluginStatus().Detail != "config_hash" {
		t.Fatalf("a path detail was accepted: %v", result)
	}
}

// #3427: `reconcile` is announced only when BOTH housekeeping ops are served.
func TestReconcileIsAdvertisedOnlyWithBothOps(t *testing.T) {
	noop := func(context.Context, json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`{}`), nil }
	for _, tc := range []struct {
		name  string
		calls map[string]CallHandler
		want  bool
	}{
		{"both", map[string]CallHandler{wire.OpConversationsStatus: noop, wire.OpFilesRemoveFolder: noop}, true},
		{"statuses only", map[string]CallHandler{wire.OpConversationsStatus: noop}, false},
		{"removal only", map[string]CallHandler{wire.OpFilesRemoveFolder: noop}, false},
	} {
		r := newRigWith(t, Options{Calls: tc.calls})
		conn, err := r.listener.Dial()
		if err != nil {
			t.Fatal(err)
		}
		send(t, conn, map[string]any{
			"v": 1, "type": "hello", "harness": "h", "harnessVersion": "1", "pluginVersion": "1",
			"token": testToken, "contextBudgetTokens": 1000,
		})
		hello := receive(t, conn)
		features, _ := hello["features"].([]any)
		if got := containsAny(features, wire.FeatureReconcile); got != tc.want {
			t.Errorf("%s: reconcile announced %v, want %v", tc.name, got, tc.want)
		}
		_ = conn.Close("")
	}
}

// #3427: the hello names the organization the companion reads at that moment,
// and none when it knows none.
func TestTheHelloNamesTheOrganization(t *testing.T) {
	organization := "5e2a9d1c-3b7f-4a8e-b6c2-9f1d4e7a2b5c"
	for _, tc := range []struct {
		name string
		read func() string
		want any
	}{
		{"known", func() string { return organization }, organization},
		{"unknown", func() string { return "" }, nil},
		{"no reader", nil, nil},
	} {
		r := newRigWith(t, Options{Organization: tc.read})
		conn, err := r.listener.Dial()
		if err != nil {
			t.Fatal(err)
		}
		send(t, conn, map[string]any{
			"v": 1, "type": "hello", "harness": "h", "harnessVersion": "1", "pluginVersion": "1",
			"token": testToken, "contextBudgetTokens": 1000,
		})
		hello := receive(t, conn)
		if hello["organizationId"] != tc.want {
			t.Errorf("%s: organizationId %v, want %v", tc.name, hello["organizationId"], tc.want)
		}
		_ = conn.Close("")
	}
}

// The hello names the machine's deny roots when it has any (#3673): a confining
// plugin refuses a sandbox folder that would reach the companion's own program.
func TestTheHelloNamesTheMachineDenyRoots(t *testing.T) {
	for _, tc := range []struct {
		name  string
		roots []string
	}{
		{"named", []string{"/home/agent/.local/bin"}},
		{"none", nil},
	} {
		r := newRigWith(t, Options{DenyRoots: tc.roots})
		conn, err := r.listener.Dial()
		if err != nil {
			t.Fatal(err)
		}
		send(t, conn, map[string]any{
			"v": 1, "type": "hello", "harness": "h", "harnessVersion": "1", "pluginVersion": "1",
			"token": testToken, "contextBudgetTokens": 1000,
		})
		hello := receive(t, conn)
		machine, present := hello["machine"].(map[string]any)
		if tc.roots == nil {
			if _, ok := hello["machine"]; ok {
				t.Errorf("%s: a hello with no roots carried machine %v", tc.name, hello["machine"])
			}
		} else if !present || len(machine["denyRoots"].([]any)) != 1 || machine["denyRoots"].([]any)[0] != tc.roots[0] {
			t.Errorf("%s: machine %v, want denyRoots %v", tc.name, hello["machine"], tc.roots)
		}
		_ = conn.Close("")
	}
}
