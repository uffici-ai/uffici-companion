package approvalsim

import (
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
)

func TestBookAnswersEachState(t *testing.T) {
	b := NewBook()
	opened := b.Open("c1", contracts.ApprovalKindHarnessCommand, "npm test")
	if opened.State != contracts.ApprovalOpened || opened.Instruction != NeedsApproval {
		t.Fatalf("open = %+v", opened)
	}
	if again := b.Open("c1", contracts.ApprovalKindHarnessCommand, "npm test"); again.State != contracts.ApprovalAlreadyOpen || !again.SameAction || again.ApprovalID != opened.ApprovalID {
		t.Fatalf("same again = %+v", again)
	}
	if other := b.Open("c1", contracts.ApprovalKindHarnessCommand, "rm -rf /"); other.SameAction || other.Instruction != Busy {
		t.Fatalf("another = %+v", other)
	}
	if b.Verdict("c2", opened.ApprovalID, false).State != contracts.ApprovalNotFound {
		t.Fatal("another conversation reached the approval")
	}
	if b.Verdict("c1", opened.ApprovalID, true).State != contracts.ApprovalPending {
		t.Fatal("pending was not pending")
	}
	if _, err := b.Answer(opened.ApprovalID, "allow_always"); err == nil {
		t.Fatal("an always verdict was taken")
	}
	if _, err := b.Answer(opened.ApprovalID, VerdictAllowOnce); err != nil {
		t.Fatal(err)
	}
	if read := b.Verdict("c1", opened.ApprovalID, false); read.State != contracts.ApprovalUsable || read.Action != "npm test" {
		t.Fatalf("read = %+v", read)
	}
	if claim := b.Verdict("c1", opened.ApprovalID, true); claim.State != contracts.ApprovalGranted {
		t.Fatalf("claim = %+v", claim)
	}
	if claim := b.Verdict("c1", opened.ApprovalID, true); claim.State != contracts.ApprovalConsumed || claim.Action != "" {
		t.Fatalf("second claim = %+v", claim)
	}
	if _, err := b.Expire(opened.ApprovalID); err == nil {
		t.Fatal("a consumed approval expired")
	}
	if err := b.RefuseNext("nope"); err == nil {
		t.Fatal("an unknown class was taken")
	}
	if err := b.RefuseNext(ClassApprovalsOff); err != nil {
		t.Fatal(err)
	}
	if r := b.Open("c1", contracts.ApprovalKindHarnessCommand, "ls"); r.State != contracts.ApprovalRefused || r.Instruction != Refusals[ClassApprovalsOff] {
		t.Fatalf("refused = %+v", r)
	}
	if r := b.Open("c1", "other", "ls"); r.Class != ClassInvalidAction {
		t.Fatalf("another kind = %+v", r)
	}
	denied := b.Open("c1", contracts.ApprovalKindHarnessCommand, "ls")
	if _, err := b.Answer(denied.ApprovalID, VerdictDenyOnce); err != nil {
		t.Fatal(err)
	}
	if b.Verdict("c1", denied.ApprovalID, true).State != contracts.ApprovalDenied {
		t.Fatal("denied was not denied")
	}
	late := b.Open("c1", contracts.ApprovalKindHarnessCommand, "ls")
	if _, err := b.Expire(late.ApprovalID); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Answer("missing", VerdictAllowOnce); err == nil {
		t.Fatal("a missing approval was answered")
	}
	if b.Verdict("c1", late.ApprovalID, false).State != contracts.ApprovalExpired || len(b.Opened()) != 3 {
		t.Fatalf("expired or count wrong: %+v", b.Opened())
	}
}
