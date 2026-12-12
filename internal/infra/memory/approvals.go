package memory

import (
	"context"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
)

// OpenApproval opens an approval in the rung request's conversation (#3416),
// by the stand-ins' shared rules; a request no ring delivered is refused before
// anything is recorded.
func (h *Host) OpenApproval(_ context.Context, requestID, kind, action string) (contracts.ApprovalOpen, error) {
	conversationID, err := h.rungConversation(requestID)
	if err != nil {
		return contracts.ApprovalOpen{}, err
	}
	return h.approvals.Open(conversationID, kind, action), nil
}

// ApprovalVerdicts reads or claims an approval of the rung request's
// conversation (#3416): a grant is claimed once.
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

// AnswerApproval records a person's verdict (allow_once | deny_once).
func (h *Host) AnswerApproval(approvalID, verdict string) error {
	_, err := h.approvals.Answer(approvalID, verdict)
	return err
}

// ExpireApproval ends a pending approval nobody decided.
func (h *Host) ExpireApproval(approvalID string) error {
	_, err := h.approvals.Expire(approvalID)
	return err
}

// RefuseNextApproval makes the next open answer refused with class.
func (h *Host) RefuseNextApproval(class string) error { return h.approvals.RefuseNext(class) }
