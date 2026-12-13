package gateway

import (
	"context"
	"net/http"
	"net/url"
	"slices"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/protocol"
)

// The states each approval answer may carry (#3416): an answer outside its set
// is a shape this build cannot read, never relayed.
var (
	approvalOpenStates  = []string{contracts.ApprovalOpened, contracts.ApprovalAlreadyOpen, contracts.ApprovalRefused}
	approvalBareStates  = []string{contracts.ApprovalPending, contracts.ApprovalConsumed, contracts.ApprovalExpired, contracts.ApprovalDenied, contracts.ApprovalNotFound}
	approvalReadStates  = append([]string{contracts.ApprovalUsable}, approvalBareStates...)
	approvalClaimStates = append([]string{contracts.ApprovalGranted, contracts.ApprovalRefused}, approvalBareStates...)
)

// OpenApproval asks a person to approve a harness's command, on a request this
// companion was rung for, under the ticket of that request's conversation
// (#3416): `POST /v1/requests/:id/approvals`.
//
// 🔴 A request this process never saw rung is refused HERE, before any ticket
// mint or call. The path's request is the argument's, never the plugin's. Sent
// ONCE (an open writes a row); the action is never logged — a failure logs the
// family and the class.
func (h *Host) OpenApproval(ctx context.Context, requestID, kind, action string) (contracts.ApprovalOpen, error) {
	conversationID, known := h.conversationOf(requestID)
	if !known {
		return contracts.ApprovalOpen{}, contracts.ErrUnknownRequest
	}
	var answer protocol.ApprovalOpenResponse
	if err := h.api.ticketedOnce(ctx, conversationID, http.MethodPost, approvalsPath(requestID),
		protocol.ApprovalOpenRequest{Kind: kind, Action: action}, &answer, controlAttempts, h.sleep); err != nil {
		h.logFailure("approval", err)
		return contracts.ApprovalOpen{}, err
	}
	if !slices.Contains(approvalOpenStates, answer.State) || answer.Instruction == "" ||
		(answer.State != contracts.ApprovalRefused && answer.ApprovalID == "") ||
		(answer.State == contracts.ApprovalRefused && answer.Class == "") {
		err := localError(ClassPlatformError, http.StatusOK)
		h.logFailure("approval", err)
		return contracts.ApprovalOpen{}, err
	}
	open := contracts.ApprovalOpen{
		State: answer.State, ApprovalID: answer.ApprovalID, Class: answer.Class, Instruction: answer.Instruction,
	}
	if answer.SameAction != nil {
		open.SameAction = *answer.SameAction
	}
	return open, nil
}

// ApprovalVerdicts reads (`GET /v1/requests/:id/approvals/:approvalId`) or
// claims (`POST …/claim`, no body) an approval, under the ticket of the
// request's conversation (#3416).
//
// 🔴 A request never rung is refused before anything is sent. A claim is sent
// ONCE: a claim that reached the platform has spent the grant whatever became
// of its answer. The action is never logged.
func (h *Host) ApprovalVerdicts(ctx context.Context, requestID, approvalID string, claim bool) (contracts.ApprovalVerdict, error) {
	conversationID, known := h.conversationOf(requestID)
	if !known {
		return contracts.ApprovalVerdict{}, contracts.ErrUnknownRequest
	}
	path := approvalsPath(requestID) + "/" + url.PathEscape(approvalID)
	method, states := http.MethodGet, approvalReadStates
	if claim {
		path, method, states = path+"/claim", http.MethodPost, approvalClaimStates
	}
	var answer protocol.ApprovalClaimResponse
	if err := h.api.ticketedOnce(ctx, conversationID, method, path, nil, &answer, controlAttempts, h.sleep); err != nil {
		h.logFailure("approval", err)
		return contracts.ApprovalVerdict{}, err
	}
	withAction := answer.State == contracts.ApprovalUsable || answer.State == contracts.ApprovalGranted
	if !slices.Contains(states, answer.State) ||
		(answer.State == contracts.ApprovalRefused && (answer.Class == "" || answer.Instruction == "")) ||
		(!withAction && answer.Action != "") {
		err := localError(ClassPlatformError, http.StatusOK)
		h.logFailure("approval", err)
		return contracts.ApprovalVerdict{}, err
	}
	return contracts.ApprovalVerdict{
		State: answer.State, Action: answer.Action, Class: answer.Class, Instruction: answer.Instruction,
	}, nil
}

func approvalsPath(requestID string) string {
	return "/v1/requests/" + url.PathEscape(requestID) + "/approvals"
}
