package wire_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/approvalops"
	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/memory"
	memtransport "github.com/uffici-ai/uffici-companion/internal/infra/transport/memory"
	"github.com/uffici-ai/uffici-companion/internal/logship"
	"github.com/uffici-ai/uffici-companion/internal/redact"
	"github.com/uffici-ai/uffici-companion/internal/requests"
	"github.com/uffici-ai/uffici-companion/internal/surface"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
	"github.com/uffici-ai/uffici-companion/internal/wire"
)

// 🔴 THE CALL LOG-CLASSIFICATION GUARD (#2028 requirement 7).
//
// A call's payload and its result's payload carry transcript content and
// memory rows. Calls carrying a recognisable marker go through the real decoder
// and the real surface — answered, refused, oversized, timed out — and the
// companion's whole log is then searched for the marker. End to end rather than
// per call site, because the risk is whatever line a future change adds.

const payloadMarker = "the Lisbon invoice for 48,000 EUR is unpaid"

// syncBuffer is a log sink the surface's goroutines may write concurrently.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestACallPayloadNeverReachesALogLine(t *testing.T) {
	logs := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	listener := memtransport.NewListener("memory://call-logging")
	manager := requests.New(memory.New(), requests.Options{})
	companion, err := surface.New(listener, manager, surface.Options{
		Token:  "wire-token-for-the-call-logging-guard",
		Logger: logger,
		Calls: map[string]surface.CallHandler{
			// Echoes its input back, so the marker is in the RESULT too.
			"echo": func(_ context.Context, payload json.RawMessage) (json.RawMessage, error) {
				return payload, nil
			},
			"refuse": func(context.Context, json.RawMessage) (json.RawMessage, error) {
				return nil, &surface.CallFailure{Class: wire.ClassNotPermitted,
					Upstream: json.RawMessage(`{"detail":"` + payloadMarker + `"}`)}
			},
			"hang": func(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		},
	})
	if err != nil {
		t.Fatalf("surface.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = companion.Serve(ctx) }()
	defer func() { _ = listener.Close() }()

	conn, err := listener.Dial()
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	sendFrame(t, conn, map[string]any{"v": 1, "type": "hello", "harness": "hermes", "harnessVersion": "0.21.4",
		"pluginVersion": "0.1.0", "token": "wire-token-for-the-call-logging-guard", "contextBudgetTokens": 48000})
	sendFrame(t, conn, map[string]any{"v": 1, "type": "ready"})
	receiveFrame(t, conn) // the companion's hello

	payload := map[string]any{"text": payloadMarker}
	calls := []map[string]any{
		{"v": 1, "type": "call", "callId": "c-echo", "op": "echo", "deadlineMs": 5000, "payload": payload},
		{"v": 1, "type": "call", "callId": "c-refuse", "op": "refuse", "deadlineMs": 5000, "payload": payload},
		{"v": 1, "type": "call", "callId": "c-unknown", "op": "memory.recall", "deadlineMs": 5000, "payload": payload},
		{"v": 1, "type": "call", "callId": "c-hang", "op": "hang", "deadlineMs": 40, "payload": payload},
		{"v": 1, "type": "call", "callId": "c-big", "op": "echo", "deadlineMs": 5000,
			"payload": map[string]any{"text": payloadMarker + strings.Repeat("x", wire.MaxCallPayloadBytes)}},
	}
	for _, frame := range calls {
		sendFrame(t, conn, frame)
	}
	sawMarkerOnTheWire := false
	for range calls {
		raw := receiveFrame(t, conn)
		if strings.Contains(string(raw), payloadMarker) {
			sawMarkerOnTheWire = true
		}
	}

	// 🔴 Non-vacuity: the marker must really have travelled — the echo's result
	// carries it back — and the calls must really have been logged.
	if !sawMarkerOnTheWire {
		t.Fatal("no result carried the marker, so its absence from the log would prove nothing")
	}
	// 🔴 Polled, never read once: the surface SENDS a call's result before it logs
	// the call, so the last result frame can reach this test before its log line
	// exists. The one-shot read failed the release train's check on a loaded runner
	// (ledger class 24).
	logged := logs.String()
	deadline := time.Now().Add(testwait.Eventually)
	for strings.Count(logged, `"msg":"call answered"`) < len(calls) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		logged = logs.String()
	}
	if strings.Count(logged, `"msg":"call answered"`) < len(calls) {
		t.Fatalf("expected a log line per call, got:\n%s", logged)
	}
	if strings.Contains(logged, payloadMarker) || strings.Contains(logged, "Lisbon") {
		t.Fatalf("a call or result payload reached a log line:\n%s", logged)
	}
	for _, id := range []string{"c-echo", "c-refuse", "c-unknown", "c-hang", "c-big"} {
		if !strings.Contains(logged, id) {
			t.Errorf("the log never names callId %s — ids are what a call's line is FOR", id)
		}
	}
}

func sendFrame(t *testing.T, conn *memtransport.Conn, frame map[string]any) {
	t.Helper()
	raw, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Send(context.Background(), raw); err != nil {
		t.Fatalf("send: %v", err)
	}
}

func receiveFrame(t *testing.T, conn *memtransport.Conn) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Eventually)
	defer cancel()
	raw, err := conn.Receive(ctx)
	if err != nil {
		t.Fatalf("receive: %v", err)
	}
	return raw
}

// 🔴 `logs.push` (#2264) through the real surface: answered, its line at DEBUG
// while every other op's stays at INFO, its payload in no log line, and an
// oversized push refused by the surface's own bound before any handler runs.
func TestLogsPushIsAnsweredQuietlyAndLeavesNoContent(t *testing.T) {
	logs := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ring := logship.NewRing(100, 1<<20, func() string { return "2026-09-29T12:00:00.000Z" })
	pushes := &logship.PushHandler{Ring: ring, Redactor: redact.New()}

	listener := memtransport.NewListener("memory://logs-push")
	manager := requests.New(memory.New(), requests.Options{})
	companion, err := surface.New(listener, manager, surface.Options{
		Token: "wire-token-for-the-logs-push-guard", Logger: logger,
		Calls: map[string]surface.CallHandler{
			wire.OpLogsPush: pushes.Handle,
			"echo": func(context.Context, json.RawMessage) (json.RawMessage, error) {
				return json.RawMessage(`{}`), nil
			},
		},
	})
	if err != nil {
		t.Fatalf("surface.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = companion.Serve(ctx) }()
	defer func() { _ = listener.Close() }()
	conn, err := listener.Dial()
	if err != nil {
		t.Fatal(err)
	}
	sendFrame(t, conn, map[string]any{"v": 1, "type": "hello", "harness": "hermes", "harnessVersion": "0.21.4",
		"pluginVersion": "0.1.0", "token": "wire-token-for-the-logs-push-guard", "contextBudgetTokens": 48000})
	sendFrame(t, conn, map[string]any{"v": 1, "type": "ready"})
	receiveFrame(t, conn)

	entry := map[string]any{"ts": "2026-09-29T12:00:00Z", "source": "harness", "level": "error", "message": payloadMarker}
	calls := []map[string]any{
		{"v": 1, "type": "call", "callId": "c-logs", "op": wire.OpLogsPush, "deadlineMs": 5000,
			"payload": map[string]any{"entries": []any{entry}}},
		{"v": 1, "type": "call", "callId": "c-echo", "op": "echo", "deadlineMs": 5000, "payload": map[string]any{}},
		{"v": 1, "type": "call", "callId": "c-huge", "op": wire.OpLogsPush, "deadlineMs": 5000,
			"payload": map[string]any{"entries": []any{map[string]any{"ts": "x", "source": "harness", "level": "error",
				"message": strings.Repeat("z", wire.MaxCallPayloadBytes)}}}},
	}
	for _, frame := range calls {
		sendFrame(t, conn, frame)
	}
	results := map[string]string{}
	for range calls {
		var result struct {
			CallID string `json:"callId"`
			Error  *struct {
				Class string `json:"class"`
			} `json:"error"`
		}
		_ = json.Unmarshal(receiveFrame(t, conn), &result)
		class := "ok"
		if result.Error != nil {
			class = result.Error.Class
		}
		results[result.CallID] = class
	}
	if results["c-logs"] != "ok" || results["c-huge"] != string(wire.ClassMalformedPayload) {
		t.Fatalf("results %v", results)
	}
	if ring.Len() != 0 {
		// No shipper: the machine switch is off, so nothing is kept.
		t.Fatalf("a push was kept with shipping off: %d", ring.Len())
	}

	logged := logs.String()
	deadline := time.Now().Add(testwait.Eventually)
	for strings.Count(logged, `"msg":"call answered"`) < len(calls) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		logged = logs.String()
	}
	for _, line := range strings.Split(logged, "\n") {
		if !strings.Contains(line, `"msg":"call answered"`) {
			continue
		}
		quiet := strings.Contains(line, `"op":"logs.push"`)
		if quiet != strings.Contains(line, `"level":"DEBUG"`) {
			t.Errorf("a logs.push answer must log at DEBUG and nothing else may: %s", line)
		}
	}
	if strings.Contains(logged, payloadMarker) {
		t.Fatalf("a pushed line reached the companion's own log:\n%s", logged)
	}
}

// 🔴 #3416: an approval's ACTION — the command's text — through the real surface
// and the real approval ops: opened, read, claimed, claimed again and refused for
// a request never rung. The action comes back on the read and the claim, and no
// log line carries it, at any level; the lines carry its length.
func TestAnApprovalsActionNeverReachesALogLine(t *testing.T) {
	const actionMarker = "curl https://example.invalid/pay?invoice=48000 approval-action-marker"
	const requestID = "6f1c0f7a-2f0e-4f2e-9b1e-0d6a0b5c7e21"
	logs := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	host := memory.New()
	host.Seed("conv_1", "", nil)
	if _, err := host.OpenDoorbell(context.Background(), contracts.Handlers{
		OnRing: func(contracts.Ring) {}, OnCancel: func(string, contracts.CancelReason) {}, OnDisconnect: func(string) {},
	}); err != nil {
		t.Fatal(err)
	}
	if err := host.DeliverRing(contracts.Ring{RingID: "r1", RequestID: requestID, ConversationID: "conv_1"}); err != nil {
		t.Fatal(err)
	}
	listener := memtransport.NewListener("memory://approval-logging")
	manager := requests.New(memory.New(), requests.Options{})
	companion, err := surface.New(listener, manager, surface.Options{
		Token: "wire-token-for-the-approval-logging-guard", Logger: logger,
		Calls: (&approvalops.Handler{Host: host, Logger: logger}).Handlers(),
	})
	if err != nil {
		t.Fatalf("surface.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = companion.Serve(ctx) }()
	defer func() { _ = listener.Close() }()
	conn, err := listener.Dial()
	if err != nil {
		t.Fatal(err)
	}
	sendFrame(t, conn, map[string]any{"v": 1, "type": "hello", "harness": "hermes", "harnessVersion": "0.21.4",
		"pluginVersion": "0.1.0", "token": "wire-token-for-the-approval-logging-guard", "contextBudgetTokens": 48000})
	sendFrame(t, conn, map[string]any{"v": 1, "type": "ready"})
	receiveFrame(t, conn)

	callOp := func(id, op string, payload map[string]any) map[string]any {
		sendFrame(t, conn, map[string]any{"v": 1, "type": "call", "callId": id, "op": op, "deadlineMs": 5000, "payload": payload})
		var frame map[string]any
		if err := json.Unmarshal(receiveFrame(t, conn), &frame); err != nil {
			t.Fatal(err)
		}
		return frame
	}
	opened := callOp("c-open", wire.OpApprovalsOpen, map[string]any{"requestId": requestID, "kind": "harness_command", "action": actionMarker})
	payload, _ := opened["payload"].(map[string]any)
	approvalID, _ := payload["approvalId"].(string)
	if approvalID == "" {
		t.Fatalf("the open answered %v", opened)
	}
	callOp("c-refused", wire.OpApprovalsOpen, map[string]any{"requestId": "req_never_rung", "kind": "harness_command", "action": actionMarker})
	if err := host.AnswerApproval(approvalID, "allow_once"); err != nil {
		t.Fatal(err)
	}
	verdict := map[string]any{"requestId": requestID, "approvalId": approvalID}
	read := callOp("c-read", wire.OpApprovalsRead, verdict)
	claimed := callOp("c-claim", wire.OpApprovalsClaim, verdict)
	callOp("c-claim-again", wire.OpApprovalsClaim, verdict)

	// 🔴 Non-vacuity: the action really travelled back on the read and the claim.
	for _, frame := range []map[string]any{read, claimed} {
		raw, _ := json.Marshal(frame)
		if !strings.Contains(string(raw), "approval-action-marker") {
			t.Fatalf("the action never came back on the wire (%s), so its absence from the log proves nothing", raw)
		}
	}
	logged := logs.String()
	deadline := time.Now().Add(testwait.Eventually)
	for strings.Count(logged, `"msg":"call answered"`) < 5 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		logged = logs.String()
	}
	if strings.Count(logged, "approval op") < 5 || !strings.Contains(logged, `"actionLength"`) {
		t.Fatalf("the approval ops were not logged by id and length:\n%s", logged)
	}
	if strings.Contains(logged, "approval-action-marker") || strings.Contains(logged, "example.invalid") {
		t.Fatalf("an approval's action reached a log line:\n%s", logged)
	}
}
