package gateway_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/approvalsim"
	"github.com/uffici-ai/uffici-companion/internal/infra/gateway"
	"github.com/uffici-ai/uffici-companion/internal/infra/gateway/gatewaytest"
)

// actionMarker stands for a command's text: tenant content no log line carries.
const actionMarker = "deploy --token action-marker-do-not-log"

// 🔴 Every route goes out bound to the request this companion resolved, on its
// conversation's ticket, and the action never reaches a log line.
func TestApprovalsTravelOnTheResolvedRequest(t *testing.T) {
	r := newRig(t)
	r.open(t)
	r.ring(t)
	ctx := context.Background()
	opened, err := r.host.OpenApproval(ctx, requestID, contracts.ApprovalKindHarnessCommand, actionMarker)
	if err != nil || opened.State != contracts.ApprovalOpened || opened.Instruction != approvalsim.NeedsApproval {
		t.Fatalf("OpenApproval = %+v, %v", opened, err)
	}
	same, err := r.host.OpenApproval(ctx, requestID, contracts.ApprovalKindHarnessCommand, actionMarker)
	if err != nil || same.State != contracts.ApprovalAlreadyOpen || !same.SameAction {
		t.Fatalf("the same open again = %+v, %v", same, err)
	}
	if err := r.double.AnswerApproval(opened.ApprovalID, approvalsim.VerdictAllowOnce); err != nil {
		t.Fatal(err)
	}
	read, err := r.host.ApprovalVerdicts(ctx, requestID, opened.ApprovalID, false)
	if err != nil || read.State != contracts.ApprovalUsable || read.Action != actionMarker {
		t.Fatalf("read = %+v, %v", read, err)
	}
	claimed, err := r.host.ApprovalVerdicts(ctx, requestID, opened.ApprovalID, true)
	if err != nil || claimed.State != contracts.ApprovalGranted || claimed.Action != actionMarker {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	calls := r.double.ApprovalCalls()
	if len(calls) != 4 {
		t.Fatalf("the double admitted %+v, want open, open, read, claim", calls)
	}
	for i, op := range []string{"open", "open", "read", "claim"} {
		if calls[i].Op != op || calls[i].RequestID != requestID || calls[i].ConversationID != conversationID {
			t.Fatalf("call %d = %+v, want %s on %s in %s", i, calls[i], op, requestID, conversationID)
		}
	}
	if strings.Contains(r.logs.String(), "action-marker") {
		t.Fatalf("a log line carries the action:\n%s", r.logs.String())
	}
}

// 🔴 Refused HERE, before any ticket or call.
func TestApprovalsOnARequestNeverRungSendNothing(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.host.OpenApproval(ctx, "req_never_rung", contracts.ApprovalKindHarnessCommand, "ls"); !errors.Is(err, contracts.ErrUnknownRequest) {
		t.Fatalf("open = %v", err)
	}
	if _, err := r.host.ApprovalVerdicts(ctx, "req_never_rung", "x", true); !errors.Is(err, contracts.ErrUnknownRequest) {
		t.Fatalf("claim = %v", err)
	}
	if len(r.double.ApprovalCalls()) != 0 || r.double.Reads("conversation") != 0 {
		t.Fatal("something was sent for a request never rung")
	}
}

// A gateway in front of a conversations API without the routes answers
// `unsupported`; the family's own classes carry its sentences. Both are relayed
// as classified errors, never a state.
func TestApprovalFailuresAreClassified(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*rig)
		class string
	}{
		{"unsupported", func(r *rig) { r.double.SetApprovalsUnsupported(true) }, "unsupported"},
		{"request closed", func(r *rig) {
			if err := r.host.CloseRequest(context.Background(), requestID, contracts.OutcomeAnswered, ""); err != nil {
				panic(err)
			}
		}, "request_closed"},
		{"platform unavailable", func(r *rig) {
			r.double.Inject("approvals", gatewaytest.Injected{Status: 503, Body: gatewaytest.Envelope("platform_unavailable", true, nil)})
		}, "platform_unavailable"},
		{"an answer outside the protocol", func(r *rig) {
			r.double.Inject("approvals", gatewaytest.Injected{Status: 200, Body: `{"state":"granted_forever"}`})
		}, gateway.ClassPlatformError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.open(t)
			r.ring(t)
			tc.setup(r)
			_, err := r.host.OpenApproval(context.Background(), requestID, contracts.ApprovalKindHarnessCommand, "ls")
			var classified contracts.ClassifiedError
			if !errors.As(err, &classified) || classified.ErrorClass() != tc.class || classified.ErrorInstruction() == "" {
				t.Fatalf("open = %v, want class %s with a sentence", err, tc.class)
			}
		})
	}
}

// A read or claim answer outside its op's states is never relayed.
func TestAnApprovalVerdictOutsideItsStatesIsRefused(t *testing.T) {
	for _, body := range []string{`{"state":"granted","action":"ls"}`, `{"state":"pending","action":"ls"}`, `{"state":"refused"}`} {
		r := newRig(t)
		r.open(t)
		r.ring(t)
		r.double.Inject("approvals", gatewaytest.Injected{Status: 200, Body: body})
		if _, err := r.host.ApprovalVerdicts(context.Background(), requestID, "0e2d4c6b-8a19-4f3e-9d7c-5b4a3e2d1c0f", false); err == nil {
			t.Fatalf("a read answering %s was relayed", body)
		}
	}
}
