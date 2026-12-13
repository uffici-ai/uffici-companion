package gatewaytest

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/approvalsim"
	"github.com/uffici-ai/uffici-companion/internal/protocol"
)

// approvalInstructions are the `approval` route family's sentences (#3416), the
// gateway's own words for each class it answers on that family.
var approvalInstructions = map[string]string{
	"not_found":      "That approval is no longer there, so the command did not run. Ask again if it is still needed.",
	"request_closed": "This request has already ended, so the approval could not be used. Wait for the next request.",
	"not_rung":       "This request has not started, so the approval could not be used. Wait for it to start.",
	"platform_unavailable": "The platform could not check the approval just now, so the command did not run. " +
		"Tell the person and try again later.",
	"platform_error": "The platform could not handle the approval, so the command did not run. " +
		"Tell the person you could not run it.",
	"unsupported": "This agent's platform does not support that yet. Tell the person it needs a newer version.",
}

// approvalFail answers one of the family's classes in the protocol's envelope,
// checked against the error schema.
func approvalFail(w http.ResponseWriter, status int, class string) {
	body := mustJSON(protocol.ErrorEnvelope{Error: protocol.ErrorBody{
		Class: class, Instruction: approvalInstructions[class], Retryable: class == "platform_unavailable",
	}})
	if err := protocol.Validate("error", body); err != nil {
		panic("gatewaytest: an approval error is off-contract: " + err.Error())
	}
	writeInjected(w, Injected{Status: status, Body: string(body)})
}

// approvalsRoute serves the three approval routes (#3416) with the gateway's
// rules — a conversation ticket, a request this double rang in that
// conversation and still open — over the stand-ins' shared table. Every body
// is checked against the protocol, and every answer too. A double set
// unsupported answers what the gateway answers for a conversations API older
// than the routes (an upstream 404 with no code): `unsupported`.
func (d *Double) approvalsRoute(w http.ResponseWriter, r *http.Request) {
	if answer, ok := d.next("approvals"); ok {
		writeInjected(w, answer)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/requests/"), "/")
	// <request>/approvals[/<approval>[/claim]]
	var approvalID string
	claim := false
	switch {
	case len(parts) == 2 && r.Method == http.MethodPost:
	case len(parts) == 3 && r.Method == http.MethodGet:
		approvalID = parts[2]
	case len(parts) == 4 && parts[3] == "claim" && r.Method == http.MethodPost:
		approvalID, claim = parts[2], true
	default:
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	conversationID, ok := d.convTicket(w, r, "")
	if !ok {
		return
	}
	d.mu.Lock()
	unsupported := d.approvalsUnsupported
	request, rung := d.requests[parts[0]]
	closed := d.closedReqs[parts[0]]
	d.mu.Unlock()
	if unsupported {
		approvalFail(w, http.StatusNotFound, "unsupported")
		return
	}
	if !rung || request.conversationID != conversationID {
		approvalFail(w, http.StatusNotFound, "not_found")
		return
	}
	if closed {
		approvalFail(w, http.StatusConflict, "request_closed")
		return
	}
	op := "open"
	if approvalID != "" {
		op = map[bool]string{false: "read", true: "claim"}[claim]
	}
	d.mu.Lock()
	d.approvalCalls = append(d.approvalCalls, ApprovalCall{Op: op, RequestID: parts[0], ConversationID: conversationID})
	d.mu.Unlock()
	var encoded []byte
	schema := "approval-open-response"
	if approvalID == "" {
		raw := readBody(r)
		if err := protocol.Validate("approval-open-request", raw); err != nil {
			d.refuse("approvals: " + err.Error())
			fail(w, http.StatusBadRequest, "invalid_request")
			return
		}
		var body protocol.ApprovalOpenRequest
		_ = json.Unmarshal(raw, &body)
		open := d.approvals.Open(conversationID, body.Kind, body.Action)
		answer := protocol.ApprovalOpenResponse{
			State: open.State, ApprovalID: open.ApprovalID, Class: open.Class, Instruction: open.Instruction,
		}
		if open.State == contracts.ApprovalAlreadyOpen {
			same := open.SameAction
			answer.SameAction = &same
		}
		encoded = mustJSON(answer)
	} else {
		verdict := d.approvals.Verdict(conversationID, approvalID, claim)
		schema = "approval-read-response"
		var answer any = protocol.ApprovalReadResponse{State: verdict.State, Action: verdict.Action}
		if claim {
			schema = "approval-claim-response"
			answer = protocol.ApprovalClaimResponse{
				State: verdict.State, Action: verdict.Action, Class: verdict.Class, Instruction: verdict.Instruction,
			}
		}
		encoded = mustJSON(answer)
	}
	if err := protocol.Validate(schema, encoded); err != nil {
		panic("gatewaytest: an approval answer is off-contract: " + err.Error())
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(encoded)
}

// SetApprovalsUnsupported makes every approval route answer `unsupported`, as
// a gateway in front of a conversations API without the routes does.
func (d *Double) SetApprovalsUnsupported(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.approvalsUnsupported = on
}

// AnswerApproval records a person's verdict (allow_once | deny_once).
func (d *Double) AnswerApproval(approvalID, verdict string) error {
	_, err := d.approvals.Answer(approvalID, verdict)
	return err
}

// ExpireApproval ends a pending approval nobody decided.
func (d *Double) ExpireApproval(approvalID string) error {
	_, err := d.approvals.Expire(approvalID)
	return err
}

// RefuseNextApproval makes the next open answer refused with class.
func (d *Double) RefuseNextApproval(class string) error { return d.approvals.RefuseNext(class) }

// Approvals is every approval opened, as each now stands.
func (d *Double) Approvals() []approvalsim.Row { return d.approvals.Opened() }

// ApprovalCall is one approval route the double ADMITTED: the request was rung,
// in the ticket's conversation, and still open.
type ApprovalCall struct {
	// Op is open, read or claim.
	Op             string
	RequestID      string
	ConversationID string
}

// ApprovalCalls returns every approval call the double admitted.
func (d *Double) ApprovalCalls() []ApprovalCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]ApprovalCall(nil), d.approvalCalls...)
}
