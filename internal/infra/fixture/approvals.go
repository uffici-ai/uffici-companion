package fixture

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/approvalsim"
)

// The approver the fixture writes an answer as: a member, by id — a ring's
// cause names an author by type and id, never by name.
const (
	approverID    = "fixture-approver"
	approverLabel = "Approver"
)

// OpenApproval opens an approval in the rung request's conversation (#3416),
// by the stand-ins' shared rules. A request no ring delivered is refused
// before anything is recorded. 🔴 The action is never logged: the run log
// carries ids, the state and the action's length.
func (h *Host) OpenApproval(_ context.Context, requestID, kind, action string) (contracts.ApprovalOpen, error) {
	conversationID, err := h.rungConversation(requestID)
	if err != nil {
		return contracts.ApprovalOpen{}, err
	}
	open := h.approvals.Open(conversationID, kind, action)
	h.logRun("approval open", slog.String("request", requestID), slog.String("conversation", conversationID),
		slog.String("approval", open.ApprovalID), slog.String("state", open.State), slog.String("class", open.Class),
		slog.Int("actionLength", len(action)))
	return open, nil
}

// ApprovalVerdicts reads or claims an approval of the rung request's
// conversation (#3416): a grant is claimed once, from any request rung there.
func (h *Host) ApprovalVerdicts(_ context.Context, requestID, approvalID string, claim bool) (contracts.ApprovalVerdict, error) {
	conversationID, err := h.rungConversation(requestID)
	if err != nil {
		return contracts.ApprovalVerdict{}, err
	}
	return h.approvals.Verdict(conversationID, approvalID, claim), nil
}

func (h *Host) rungConversation(requestID string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	conversationID, known := h.rung[requestID]
	if !known {
		return "", contracts.ErrUnknownRequest
	}
	return conversationID, nil
}

// AnswerApproval delivers a person's verdict (allow_once | deny_once) as the
// platform does (#3416): the answer message is appended to the conversation in
// the approver's name and the asking agent is rung with it as the cause. Not
// part of AgentsHost — the runner's door, like DeliverRing.
func (h *Host) AnswerApproval(approvalID, verdict string) error {
	row, err := h.approvals.Answer(approvalID, verdict)
	if err != nil {
		return err
	}
	h.logRun("approval answered", slog.String("approval", approvalID), slog.String("verdict", verdict))
	return h.wakeOnApproval(row, ScriptAuthor{Type: "member", ID: approverID, Label: approverLabel},
		approvalsim.Answers[verdict], "approval_answer")
}

// ExpireApproval ends a pending approval nobody decided (#3416): the
// `approval_expired` note is appended and the asking agent is rung with it.
func (h *Host) ExpireApproval(approvalID string) error {
	row, err := h.approvals.Expire(approvalID)
	if err != nil {
		return err
	}
	h.logRun("approval expired", slog.String("approval", approvalID))
	return h.wakeOnApproval(row, ScriptAuthor{Type: "system", ID: "platform", Label: "Uffici"},
		approvalsim.Expired, "approval_expired")
}

// RefuseNextApproval makes the next open answer refused with class and its
// sentence (#3416).
func (h *Host) RefuseNextApproval(class string) error {
	if err := h.approvals.RefuseNext(class); err != nil {
		return err
	}
	h.logRun("approval refusal set", slog.String("class", class))
	return nil
}

// OpenedApprovals is every approval opened, as each now stands — what the
// runner's `awaitApproval` waits on.
func (h *Host) OpenedApprovals() []approvalsim.Row { return h.approvals.Opened() }

// LastApprovalRing is the ring the latest answer or expiry delivered; false
// before any did.
func (h *Host) LastApprovalRing() (contracts.Ring, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.approvalRing, h.approvalRing.RequestID != ""
}

// LogStep writes one run-log line for a step the runner plays itself: ids and
// enums only.
func (h *Host) LogStep(message string, attrs ...slog.Attr) { h.logRun(message, attrs...) }

func (h *Host) logRun(message string, attrs ...slog.Attr) {
	h.mu.Lock()
	logger := h.logger
	h.mu.Unlock()
	if logger != nil {
		logger.LogAttrs(context.Background(), slog.LevelInfo, message, attrs...)
	}
}

// wakeOnApproval appends one entry to the approval's conversation and rings
// the asking agent with it as the cause, from the conversation's committed
// offset through that entry.
func (h *Host) wakeOnApproval(row approvalsim.Row, author ScriptAuthor, text, prefix string) error {
	state, err := h.store.conversationByID(row.ConversationID)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.approvalWakes++
	n := h.approvalWakes
	h.mu.Unlock()
	entryID := fmt.Sprintf("%s:%s", prefix, row.ID)
	cursor := h.store.lastCursor(state.name) + fmt.Sprintf(".a%03d", n)
	entry := ScriptEntry{
		ID: entryID, Cursor: cursor, At: time.Now().UTC().Format(time.RFC3339),
		Author: author, Kind: "message", Text: text,
	}
	if err := h.store.appendEntries(state.name, []ScriptEntry{entry}); err != nil {
		return err
	}
	since, err := h.store.offsetOf(state.name)
	if err != nil {
		return err
	}
	ring := contracts.Ring{
		RingID: fmt.Sprintf("ring_approval_%d", n), RequestID: fmt.Sprintf("req_approval_%d", n),
		ConversationID: row.ConversationID, Reason: "approval",
		Cause:       contracts.Cause{EntryID: entryID, AuthorType: author.Type, AuthorID: author.ID},
		SinceCursor: since, ThroughCursor: cursor,
	}
	if err := h.DeliverRing(ring); err != nil {
		return err
	}
	h.mu.Lock()
	h.approvalRing = ring
	h.mu.Unlock()
	return nil
}
