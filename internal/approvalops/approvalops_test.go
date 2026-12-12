package approvalops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/approvalsim"
	"github.com/uffici-ai/uffici-companion/internal/infra/memory"
	"github.com/uffici-ai/uffici-companion/internal/surface"
	"github.com/uffici-ai/uffici-companion/internal/wire"
)

const (
	request = "6f1c0f7a-2f0e-4f2e-9b1e-0d6a0b5c7e21"
	canary  = "rm -rf ./build action-canary-61"
)

// rig is the in-memory host with one rung request, behind the handlers.
func rig(t *testing.T) (*memory.Host, map[string]surface.CallHandler, *bytes.Buffer) {
	t.Helper()
	host := memory.New()
	host.Seed("conv_1", "", nil)
	if _, err := host.OpenDoorbell(context.Background(), contracts.Handlers{
		OnRing: func(contracts.Ring) {}, OnCancel: func(string, contracts.CancelReason) {}, OnDisconnect: func(string) {},
	}); err != nil {
		t.Fatal(err)
	}
	if err := host.DeliverRing(contracts.Ring{RingID: "r1", RequestID: request, ConversationID: "conv_1"}); err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	return host, (&Handler{Host: host, Logger: slog.New(slog.NewJSONHandler(logs, nil))}).Handlers(), logs
}

func call(t *testing.T, handlers map[string]surface.CallHandler, op string, payload map[string]any) (map[string]any, error) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	answer, err := handlers[op](context.Background(), raw)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(answer, &out); err != nil {
		t.Fatal(err)
	}
	return out, nil
}

func failure(t *testing.T, err error) *surface.CallFailure {
	t.Helper()
	var failure *surface.CallFailure
	if !errors.As(err, &failure) {
		t.Fatalf("error %v is not a CallFailure", err)
	}
	return failure
}

func TestAnApprovalOpensAndItsGrantIsClaimedOnce(t *testing.T) {
	host, handlers, logs := rig(t)
	opened, err := call(t, handlers, wire.OpApprovalsOpen, map[string]any{"requestId": request, "kind": "harness_command", "action": canary})
	if err != nil || opened["state"] != "opened" || opened["instruction"] != approvalsim.NeedsApproval {
		t.Fatalf("open = %v, %v", opened, err)
	}
	approvalID := opened["approvalId"].(string)
	again, _ := call(t, handlers, wire.OpApprovalsOpen, map[string]any{"requestId": request, "kind": "harness_command", "action": canary})
	if again["state"] != "already_open" || again["sameAction"] != true {
		t.Fatalf("again = %v", again)
	}
	other, _ := call(t, handlers, wire.OpApprovalsOpen, map[string]any{"requestId": request, "kind": "harness_command", "action": "ls"})
	if other["sameAction"] != false {
		t.Fatalf("another action = %v, want sameAction false sent", other)
	}
	verdict := map[string]any{"requestId": request, "approvalId": approvalID}
	if read, _ := call(t, handlers, wire.OpApprovalsRead, verdict); read["state"] != "pending" || read["action"] != nil {
		t.Fatalf("read = %v", read)
	}
	if err := host.AnswerApproval(approvalID, approvalsim.VerdictAllowOnce); err != nil {
		t.Fatal(err)
	}
	if read, _ := call(t, handlers, wire.OpApprovalsRead, verdict); read["state"] != "usable" || read["action"] != canary {
		t.Fatalf("read = %v", read)
	}
	if claim, _ := call(t, handlers, wire.OpApprovalsClaim, verdict); claim["state"] != "granted" || claim["action"] != canary {
		t.Fatalf("claim = %v", claim)
	}
	if claim, _ := call(t, handlers, wire.OpApprovalsClaim, verdict); claim["state"] != "consumed" {
		t.Fatalf("second claim = %v", claim)
	}
	// 🔴 The action travelled — it came back on the read and the claim — and no
	// log line carries it; the lines carry its length.
	if strings.Contains(logs.String(), "action-canary") {
		t.Fatalf("a log line carries the action:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), `"actionLength":31`) || strings.Count(logs.String(), "approval op answered") != 7 {
		t.Fatalf("the ops were not logged by length:\n%s", logs.String())
	}
}

func TestARefusedOpenIsAResultNotAFailure(t *testing.T) {
	host, handlers, _ := rig(t)
	if err := host.RefuseNextApproval(approvalsim.ClassApprovalsOff); err != nil {
		t.Fatal(err)
	}
	refused, err := call(t, handlers, wire.OpApprovalsOpen, map[string]any{"requestId": request, "kind": "harness_command", "action": "ls"})
	if err != nil || refused["state"] != "refused" || refused["class"] != "approvals_off" || refused["instruction"] != approvalsim.Refusals["approvals_off"] {
		t.Fatalf("refused = %v, %v", refused, err)
	}
}

func TestARequestNeverRungIsNotPermitted(t *testing.T) {
	_, handlers, _ := rig(t)
	for op, payload := range map[string]map[string]any{
		wire.OpApprovalsOpen:  {"requestId": "req_other", "kind": "harness_command", "action": "ls"},
		wire.OpApprovalsClaim: {"requestId": "req_other", "approvalId": "0e2d4c6b-8a19-4f3e-9d7c-5b4a3e2d1c0f"},
	} {
		_, err := call(t, handlers, op, payload)
		if f := failure(t, err); f.Class != wire.ClassNotPermitted || f.Instruction != UnknownRequestInstruction {
			t.Fatalf("%s on an unrung request = %+v", op, f)
		}
	}
}

func TestAMalformedPayloadIsRefused(t *testing.T) {
	_, handlers, _ := rig(t)
	for op, payload := range map[string]string{
		wire.OpApprovalsOpen:  `{"requestId":"` + request + `","kind":"tool","action":"ls"}`,
		wire.OpApprovalsRead:  `{"requestId":"` + request + `","approvalId":"latest"}`,
		wire.OpApprovalsClaim: `not json`,
	} {
		_, err := handlers[op](context.Background(), json.RawMessage(payload))
		if f := failure(t, err); f.Class != wire.ClassMalformedPayload {
			t.Fatalf("%s = %+v", op, f)
		}
	}
}

// fakeHost answers what a case queued.
type fakeHost struct {
	open    contracts.ApprovalOpen
	verdict contracts.ApprovalVerdict
	err     error
}

func (f *fakeHost) OpenApproval(context.Context, string, string, string) (contracts.ApprovalOpen, error) {
	return f.open, f.err
}

func (f *fakeHost) ApprovalVerdicts(context.Context, string, string, bool) (contracts.ApprovalVerdict, error) {
	return f.verdict, f.err
}

type classified struct{ class, instruction string }

func (c classified) Error() string            { return c.class }
func (c classified) ErrorClass() string       { return c.class }
func (c classified) ErrorInstruction() string { return c.instruction }

func TestAPlatformFailureCarriesItsClassAndSentence(t *testing.T) {
	cases := []struct {
		name        string
		err         error
		op          string
		upstream    string
		instruction string
	}{
		{"unsupported", classified{"unsupported", "needs a newer version"}, wire.OpApprovalsOpen, "unsupported", "needs a newer version"},
		{"unclassified open", errors.New("boom"), wire.OpApprovalsOpen, "", UnavailableInstruction},
		{"a claim that timed out", context.DeadlineExceeded, wire.OpApprovalsClaim, "platform_unavailable", UncertainClaimInstruction},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handlers := (&Handler{Host: &fakeHost{err: tc.err}}).Handlers()
			payload := `{"requestId":"` + request + `","kind":"harness_command","action":"ls"}`
			if tc.op != wire.OpApprovalsOpen {
				payload = `{"requestId":"` + request + `","approvalId":"0e2d4c6b-8a19-4f3e-9d7c-5b4a3e2d1c0f"}`
			}
			_, err := handlers[tc.op](context.Background(), json.RawMessage(payload))
			f := failure(t, err)
			if f.Class != wire.ClassUpstreamFailed || f.Instruction != tc.instruction {
				t.Fatalf("failure = %+v", f)
			}
			if tc.upstream == "" && f.Upstream != nil || tc.upstream != "" && !strings.Contains(string(f.Upstream), tc.upstream) {
				t.Fatalf("upstream = %s, want %q", f.Upstream, tc.upstream)
			}
		})
	}
}

func TestAnAnswerOutsideTheWiresShapeIsNotRelayed(t *testing.T) {
	handlers := (&Handler{Host: &fakeHost{verdict: contracts.ApprovalVerdict{State: "granted_forever"}}}).Handlers()
	_, err := handlers[wire.OpApprovalsClaim](context.Background(),
		json.RawMessage(`{"requestId":"`+request+`","approvalId":"0e2d4c6b-8a19-4f3e-9d7c-5b4a3e2d1c0f"}`))
	if f := failure(t, err); f.Class != wire.ClassUpstreamFailed || f.Instruction != UnreadableInstruction {
		t.Fatalf("failure = %+v", f)
	}
}
