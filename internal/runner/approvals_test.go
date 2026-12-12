package runner

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/approvalsim"
	"github.com/uffici-ai/uffici-companion/internal/infra/fixture"
	"github.com/uffici-ai/uffici-companion/internal/requests"
)

const approvalAction = "make release approval-run-marker"

// 🔴 #3416: the four steps drive an approval end to end — the agent opens one,
// the script awaits it, a person answers, the agent is rung with the answer
// message as the cause and claims the grant once.
func TestApprovalStepsAnswerAndRingTheAskingAgent(t *testing.T) {
	for _, verdict := range []string{approvalsim.VerdictAllowOnce, approvalsim.VerdictDenyOnce} {
		t.Run(verdict, func(t *testing.T) {
			s := script([]fixture.Step{
				{Step: "ring", Conversation: "invoices", Reason: "mentioned", CauseEntry: "e2", ThroughCursor: "c0002"},
				{Step: "awaitApproval", Conversation: "invoices", As: "release", WithinMs: 2000},
				{Step: "expectClose", Outcome: "answered", WithinMs: 2000},
				{Step: "answerApproval", Approval: "release", Verdict: verdict},
				{Step: "expectAck", Outcome: "accepted", WithinMs: 2000},
				{Step: "expectClose", Outcome: "answered", WithinMs: 2000},
			}, fixture.Assertions{RingsDelivered: 2, Posts: 2})
			plugin := &autoPlugin{session: requests.SessionFresh, answer: "Waiting for approval."}
			r := newRig(t, s, plugin)
			logs := &bytes.Buffer{}
			var logsMu sync.Mutex
			r.host.SetLogger(slog.New(slog.NewJSONHandler(lockedWriter{&logsMu, logs}, nil)))
			var claimed contracts.ApprovalVerdict
			var mu sync.Mutex
			plugin.beforePost = func(ctx context.Context, requestID string) {
				rows := r.host.OpenedApprovals()
				if len(rows) == 0 {
					if _, err := r.host.OpenApproval(ctx, requestID, contracts.ApprovalKindHarnessCommand, approvalAction); err != nil {
						t.Errorf("OpenApproval: %v", err)
					}
					return
				}
				verdict, err := r.host.ApprovalVerdicts(ctx, requestID, rows[0].ID, true)
				if err != nil {
					t.Errorf("claim: %v", err)
				}
				mu.Lock()
				claimed = verdict
				mu.Unlock()
			}
			result, err := r.runner.Run(context.Background())
			if err != nil || !result.OK() {
				t.Fatalf("Run: %v %v", err, result.Unmet)
			}
			briefs := plugin.seen()
			if len(briefs) != 2 {
				t.Fatalf("%d briefs, want the turn and the answer's", len(briefs))
			}
			second := briefs[1]
			if !strings.HasPrefix(second.Cause.EntryID, "approval_answer:") {
				t.Fatalf("the answer's ring has cause %+v, want the answer message", second.Cause)
			}
			delta := second.Delta
			if len(delta) != 1 || delta[0].Text != approvalsim.Answers[verdict] {
				t.Fatalf("the answer's delta is %+v, want the answer message alone", delta)
			}
			mu.Lock()
			defer mu.Unlock()
			want := map[string]string{approvalsim.VerdictAllowOnce: contracts.ApprovalGranted, approvalsim.VerdictDenyOnce: contracts.ApprovalDenied}[verdict]
			if claimed.State != want {
				t.Fatalf("the claim answered %+v, want %s", claimed, want)
			}
			logsMu.Lock()
			logged := logs.String()
			logsMu.Unlock()
			if strings.Contains(logged, "approval-run-marker") ||
				!strings.Contains(logged, `"msg":"awaitApproval"`) || !strings.Contains(logged, `"verdict":"`+verdict+`"`) {
				t.Fatalf("the run log is not one line per step with ids and the verdict only:\n%s", logged)
			}
		})
	}
}

func TestApprovalStepsExpireAndRefuse(t *testing.T) {
	s := script([]fixture.Step{
		{Step: "refuseNextApproval", Class: approvalsim.ClassAskUnavailable},
		{Step: "ring", Conversation: "invoices", Reason: "mentioned", CauseEntry: "e2", ThroughCursor: "c0002"},
		{Step: "awaitApproval", Conversation: "invoices", As: "late", WithinMs: 2000},
		{Step: "expectClose", Outcome: "answered", WithinMs: 2000},
		{Step: "expireApproval", Approval: "late"},
		{Step: "expectClose", Outcome: "answered", WithinMs: 2000},
	}, fixture.Assertions{RingsDelivered: 2})
	plugin := &autoPlugin{session: requests.SessionFresh, answer: "ok"}
	r := newRig(t, s, plugin)
	var opens []contracts.ApprovalOpen
	var mu sync.Mutex
	plugin.beforePost = func(ctx context.Context, requestID string) {
		if len(plugin.seen()) > 1 {
			return
		}
		for range 2 {
			open, err := r.host.OpenApproval(ctx, requestID, contracts.ApprovalKindHarnessCommand, "ls")
			if err != nil {
				t.Errorf("OpenApproval: %v", err)
			}
			mu.Lock()
			opens = append(opens, open)
			mu.Unlock()
		}
	}
	result, err := r.runner.Run(context.Background())
	if err != nil || !result.OK() {
		t.Fatalf("Run: %v %v", err, result.Unmet)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(opens) != 2 || opens[0].Class != approvalsim.ClassAskUnavailable || opens[1].State != contracts.ApprovalOpened {
		t.Fatalf("opens = %+v, want the scripted refusal and then an approval", opens)
	}
	briefs := plugin.seen()
	if len(briefs) != 2 || len(briefs[1].Delta) != 1 || briefs[1].Delta[0].Text != approvalsim.Expired ||
		briefs[1].Cause.AuthorType != "system" {
		t.Fatalf("the expiry's brief = %+v, want the note from the platform", briefs[len(briefs)-1])
	}
	if rows := r.host.OpenedApprovals(); len(rows) != 1 || rows[0].State != contracts.ApprovalExpired {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestAnApprovalStepAwaitingNothingIsAMiss(t *testing.T) {
	s := script([]fixture.Step{
		{Step: "ring", Conversation: "invoices", Reason: "mentioned", CauseEntry: "e2", ThroughCursor: "c0002"},
		{Step: "awaitApproval", Conversation: "invoices", As: "never", WithinMs: 100},
	}, fixture.Assertions{RingsDelivered: 1})
	r := newRig(t, s, &autoPlugin{session: requests.SessionFresh, answer: "ok"})
	result, err := r.runner.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.OK() || !strings.Contains(strings.Join(result.Unmet, " "), "no approval opened") {
		t.Fatalf("an approval nobody opened passed: %v", result.Unmet)
	}
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// The shipped approvals script plays to a pass against a plugin that asks once
// per turn, retrying past a refusal, and claims when the answer rings it.
func TestTheApprovalsScriptPlays(t *testing.T) {
	file, err := os.Open(filepath.Join("..", "..", "fixture", "approvals.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	s, err := fixture.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	plugin := &autoPlugin{session: requests.SessionFresh, answer: "ok"}
	r := newRig(t, s, plugin)
	var claims []string
	var mu sync.Mutex
	plugin.beforePost = func(ctx context.Context, requestID string) {
		briefs := plugin.seen()
		cause := briefs[len(briefs)-1].Cause.EntryID
		if strings.HasPrefix(cause, "approval_") {
			for _, row := range r.host.OpenedApprovals() {
				verdict, _ := r.host.ApprovalVerdicts(ctx, requestID, row.ID, true)
				mu.Lock()
				claims = append(claims, verdict.State)
				mu.Unlock()
			}
			return
		}
		for range 2 {
			open, err := r.host.OpenApproval(ctx, requestID, contracts.ApprovalKindHarnessCommand, "make "+cause)
			if err != nil || open.State != contracts.ApprovalRefused {
				return
			}
		}
	}
	result, err := r.runner.Run(context.Background())
	if err != nil || !result.OK() {
		t.Fatalf("Run: %v %v", err, result.Unmet)
	}
	mu.Lock()
	defer mu.Unlock()
	// The expiry's ring claims both rows from the cleanup conversation: the
	// release row reads not_found there, the expired one expired.
	if got := strings.Join(claims, ","); got != "granted,not_found,expired" {
		t.Fatalf("claims = %s, want granted, then not_found and expired", got)
	}
}
