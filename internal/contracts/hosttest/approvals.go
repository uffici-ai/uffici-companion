package hosttest

import (
	"context"
	"errors"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/approvalsim"
)

// ApprovalControls are a stand-in's doors into its approvals (#3416) — what a
// person and the platform do — outside AgentsHost, as DeliverRing is.
type ApprovalControls struct {
	Answer     func(approvalID, verdict string) error
	Expire     func(approvalID string) error
	RefuseNext func(class string) error
}

// runApprovals is the approvals' contract, one case per state (#3416).
func runApprovals(t *testing.T, factory Factory) {
	t.Run("an approval on a request never rung is refused before anything is sent", func(t *testing.T) {
		subject := factory(t)
		ctx := context.Background()
		if _, err := subject.Host.OpenApproval(ctx, "req_never_rung", contracts.ApprovalKindHarnessCommand, "make test"); !errors.Is(err, contracts.ErrUnknownRequest) {
			t.Fatalf("OpenApproval on an unrung request = %v, want ErrUnknownRequest", err)
		}
		for _, claim := range []bool{false, true} {
			if _, err := subject.Host.ApprovalVerdicts(ctx, "req_never_rung", approvalUUID, claim); !errors.Is(err, contracts.ErrUnknownRequest) {
				t.Fatalf("ApprovalVerdicts(claim=%v) on an unrung request = %v, want ErrUnknownRequest", claim, err)
			}
		}
	})

	t.Run("an approval opens, holds one per conversation, and its grant is claimed once", func(t *testing.T) {
		subject, requestID := approvalSubject(t, factory)
		ctx := context.Background()
		const action = "make install PREFIX=/opt/tools"
		opened := mustOpen(t, subject, requestID, action)
		if opened.State != contracts.ApprovalOpened || opened.ApprovalID == "" || opened.Instruction != approvalsim.NeedsApproval {
			t.Fatalf("open = %+v, want opened with the manager's sentence", opened)
		}
		same := mustOpen(t, subject, requestID, action)
		if same.State != contracts.ApprovalAlreadyOpen || !same.SameAction || same.ApprovalID != opened.ApprovalID {
			t.Fatalf("the same action again = %+v, want already_open, sameAction, the same id", same)
		}
		other := mustOpen(t, subject, requestID, "rm -rf build")
		if other.State != contracts.ApprovalAlreadyOpen || other.SameAction || other.Instruction != approvalsim.Busy {
			t.Fatalf("another action = %+v, want already_open with the busy sentence", other)
		}
		expectVerdict(t, subject, requestID, opened.ApprovalID, false, contracts.ApprovalPending, "")
		expectVerdict(t, subject, requestID, opened.ApprovalID, true, contracts.ApprovalPending, "")
		expectVerdict(t, subject, requestID, approvalUUID, false, contracts.ApprovalNotFound, "")
		if err := subject.Approvals.Answer(opened.ApprovalID, approvalsim.VerdictAllowOnce); err != nil {
			t.Fatalf("answering allow_once: %v", err)
		}
		// A read changes nothing: twice usable, then the claim.
		expectVerdict(t, subject, requestID, opened.ApprovalID, false, contracts.ApprovalUsable, action)
		expectVerdict(t, subject, requestID, opened.ApprovalID, false, contracts.ApprovalUsable, action)
		// 🔴 A grant is claimed from ANY rung request of this agent in the
		// conversation — here a later one — and exactly once.
		later := standardRing(subject.ConversationID)
		later.RingID, later.RequestID = "5c3e7a91-2d4b-4f86-9a1c-3e5f7b9d1a24", "f3a9c1d2-4b5e-4f60-8a7b-9c0d1e2f3a4b"
		if err := subject.DeliverRing(later); err != nil {
			t.Fatalf("DeliverRing: %v", err)
		}
		expectVerdict(t, subject, later.RequestID, opened.ApprovalID, true, contracts.ApprovalGranted, action)
		expectVerdict(t, subject, requestID, opened.ApprovalID, true, contracts.ApprovalConsumed, "")
		expectVerdict(t, subject, later.RequestID, opened.ApprovalID, true, contracts.ApprovalConsumed, "")
		expectVerdict(t, subject, requestID, opened.ApprovalID, false, contracts.ApprovalConsumed, "")
		if _, err := subject.Host.ApprovalVerdicts(ctx, requestID, opened.ApprovalID, true); err != nil {
			t.Fatalf("a claim of a consumed grant errored: %v", err)
		}
		// The table holds one pending approval per conversation: spent, a new one opens.
		if next := mustOpen(t, subject, requestID, action); next.State != contracts.ApprovalOpened || next.ApprovalID == opened.ApprovalID {
			t.Fatalf("after the grant was spent, open = %+v, want a new approval", next)
		}
	})

	t.Run("a denied approval reads denied and grants nothing", func(t *testing.T) {
		subject, requestID := approvalSubject(t, factory)
		opened := mustOpen(t, subject, requestID, "git push --force")
		if err := subject.Approvals.Answer(opened.ApprovalID, approvalsim.VerdictDenyOnce); err != nil {
			t.Fatalf("answering deny_once: %v", err)
		}
		expectVerdict(t, subject, requestID, opened.ApprovalID, false, contracts.ApprovalDenied, "")
		expectVerdict(t, subject, requestID, opened.ApprovalID, true, contracts.ApprovalDenied, "")
	})

	t.Run("an approval nobody decided expires and grants nothing", func(t *testing.T) {
		subject, requestID := approvalSubject(t, factory)
		opened := mustOpen(t, subject, requestID, "make deploy")
		if err := subject.Approvals.Expire(opened.ApprovalID); err != nil {
			t.Fatalf("expiring: %v", err)
		}
		expectVerdict(t, subject, requestID, opened.ApprovalID, true, contracts.ApprovalExpired, "")
	})

	t.Run("a refused open carries its class and the platform's sentence", func(t *testing.T) {
		subject, requestID := approvalSubject(t, factory)
		for _, class := range []string{approvalsim.ClassApprovalsOff, approvalsim.ClassAskUnavailable, approvalsim.ClassTermsOverdue} {
			if err := subject.Approvals.RefuseNext(class); err != nil {
				t.Fatalf("RefuseNext(%s): %v", class, err)
			}
			refused := mustOpen(t, subject, requestID, "make test")
			if refused.State != contracts.ApprovalRefused || refused.Class != class || refused.Instruction != approvalsim.Refusals[class] {
				t.Fatalf("refused = %+v, want %s and its sentence", refused, class)
			}
		}
		for action, class := range map[string]string{"": approvalsim.ClassInvalidAction, "bad\x00": approvalsim.ClassInvalidAction} {
			if refused := mustOpen(t, subject, requestID, action); refused.Class != class {
				t.Fatalf("a malformed action opened %+v, want %s", refused, class)
			}
		}
	})
}

// approvalUUID is an approval id nothing opened.
const approvalUUID = "00000000-0000-4000-8000-0000000000aa"

func approvalSubject(t *testing.T, factory Factory) (Subject, string) {
	t.Helper()
	subject := factory(t)
	if subject.Approvals.Answer == nil || subject.Approvals.Expire == nil || subject.Approvals.RefuseNext == nil {
		t.Fatal("the subject offers no approval controls — every stand-in scripts approvals")
	}
	claim := openDoorbell(t, subject)
	t.Cleanup(func() { _ = claim.Close() })
	ring := standardRing(subject.ConversationID)
	ring.RequestID = "7d2c9e41-0b6a-4c3f-9e8d-1a2b3c4d5e6f"
	if err := subject.DeliverRing(ring); err != nil {
		t.Fatalf("DeliverRing: %v", err)
	}
	return subject, ring.RequestID
}

func mustOpen(t *testing.T, subject Subject, requestID, action string) contracts.ApprovalOpen {
	t.Helper()
	open, err := subject.Host.OpenApproval(context.Background(), requestID, contracts.ApprovalKindHarnessCommand, action)
	if err != nil {
		t.Fatalf("OpenApproval: %v", err)
	}
	return open
}

func expectVerdict(t *testing.T, subject Subject, requestID, approvalID string, claim bool, state, action string) {
	t.Helper()
	verdict, err := subject.Host.ApprovalVerdicts(context.Background(), requestID, approvalID, claim)
	if err != nil {
		t.Fatalf("ApprovalVerdicts(claim=%v): %v", claim, err)
	}
	if verdict.State != state || verdict.Action != action {
		t.Fatalf("ApprovalVerdicts(claim=%v) = %+v, want state %q and action %q", claim, verdict, state, action)
	}
}
