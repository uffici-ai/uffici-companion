// Package approvalops serves a person's approval for the harness's own command
// on the local wire (#3416): the `approvals.open`, `approvals.read` and
// `approvals.claim` call ops, over the agents host.
//
// 🔴 A translator, like the memory ops beside it. The approval is the
// platform's: whether the agent may ask, who answers, and every sentence the
// agent relays. This package validates each payload against the wire's op
// schemas, binds each op to the request the companion holds, and answers a
// failure with the platform's class and sentence.
//
// 🔴 The action — the command's text — is tenant content. No log line carries
// it: what is logged about an op is its name, the request, the approval, the
// state or class, and the action's LENGTH.
package approvalops

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/surface"
	"github.com/uffici-ai/uffici-companion/internal/wire"
)

// The sentences this package relays — platform vocabulary, never tenant content.
const (
	// UnknownRequestInstruction answers an op naming a request the companion was
	// never rung for: nothing was sent.
	UnknownRequestInstruction = "This approval names a request you are not answering, so it was not sent; " +
		"do not run the command, and tell the person you could not ask for approval."
	// UnavailableInstruction answers a platform that could not be reached for an
	// open or a read: the command did not run.
	UnavailableInstruction = "The approval could not be checked because of a system problem, so the command did not run; " +
		"tell the person and try again later."
	// UncertainClaimInstruction answers a claim whose answer never came back: it
	// may have spent the grant, so the command must not run on it.
	UncertainClaimInstruction = "The approval may have been used up by a system problem, so the command did not run; " +
		"ask for approval again if it is still needed."
	// UnreadableInstruction answers a platform answer that is not the op's shape.
	UnreadableInstruction = "The platform answered in a shape this companion does not understand; " +
		"do not run the command, tell the person something went wrong, and update the companion."
)

// Host is the part of the agents host this package needs.
type Host interface {
	OpenApproval(ctx context.Context, requestID, kind, action string) (contracts.ApprovalOpen, error)
	ApprovalVerdicts(ctx context.Context, requestID, approvalID string, claim bool) (contracts.ApprovalVerdict, error)
}

// Handler serves the three ops.
type Handler struct {
	Host Host
	// Logger receives one line per op: the op, the request, the approval, the
	// state or class, the action's length. Nil discards.
	Logger *slog.Logger
}

// Handlers maps each wire op to its CallHandler — all three, or the feature is
// not announced.
func (h *Handler) Handlers() map[string]surface.CallHandler {
	return map[string]surface.CallHandler{
		wire.OpApprovalsOpen:  h.open,
		wire.OpApprovalsRead:  h.verdict(wire.OpApprovalsRead, false),
		wire.OpApprovalsClaim: h.verdict(wire.OpApprovalsClaim, true),
	}
}

type openRequest struct {
	RequestID string `json:"requestId"`
	Kind      string `json:"kind"`
	Action    string `json:"action"`
}

type verdictRequest struct {
	RequestID  string `json:"requestId"`
	ApprovalID string `json:"approvalId"`
}

// openResult is the wire's approvals.open result; SameAction is a pointer so
// `false` is sent where `already_open` requires it.
type openResult struct {
	State       string `json:"state"`
	ApprovalID  string `json:"approvalId,omitempty"`
	SameAction  *bool  `json:"sameAction,omitempty"`
	Class       string `json:"class,omitempty"`
	Instruction string `json:"instruction"`
}

type verdictResult struct {
	State       string  `json:"state"`
	Action      *string `json:"action,omitempty"`
	Class       string  `json:"class,omitempty"`
	Instruction string  `json:"instruction,omitempty"`
}

func (h *Handler) log() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.New(slog.DiscardHandler)
}

// open is `approvals.open`. 🔴 Sent at most once, never retried here: an open
// writes a row and asks a person.
func (h *Handler) open(ctx context.Context, payload json.RawMessage) (json.RawMessage, error) {
	if err := wire.ValidateOpPayload(wire.OpApprovalsOpen, wire.OpRequest, payload); err != nil {
		return nil, &surface.CallFailure{Class: wire.ClassMalformedPayload}
	}
	var request openRequest
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, &surface.CallFailure{Class: wire.ClassMalformedPayload}
	}
	attrs := []any{
		slog.String("op", wire.OpApprovalsOpen), slog.String("request", request.RequestID),
		slog.Int("actionLength", len(request.Action)),
	}
	answer, err := h.Host.OpenApproval(ctx, request.RequestID, request.Kind, request.Action)
	if err != nil {
		return nil, h.failed(ctx, attrs, err, false)
	}
	result := openResult{
		State: answer.State, ApprovalID: answer.ApprovalID, Class: answer.Class, Instruction: answer.Instruction,
	}
	if answer.State == contracts.ApprovalAlreadyOpen {
		same := answer.SameAction
		result.SameAction = &same
	}
	attrs = append(attrs, slog.String("approval", answer.ApprovalID), slog.String("refusal", answer.Class))
	return h.answered(wire.OpApprovalsOpen, attrs, answer.State, result)
}

// verdict is `approvals.read` (claim false) and `approvals.claim` (claim
// true). 🔴 A claim is sent at most once: one that reached the platform has
// spent the grant whatever became of its answer.
func (h *Handler) verdict(op string, claim bool) surface.CallHandler {
	return func(ctx context.Context, payload json.RawMessage) (json.RawMessage, error) {
		if err := wire.ValidateOpPayload(op, wire.OpRequest, payload); err != nil {
			return nil, &surface.CallFailure{Class: wire.ClassMalformedPayload}
		}
		var request verdictRequest
		if err := json.Unmarshal(payload, &request); err != nil {
			return nil, &surface.CallFailure{Class: wire.ClassMalformedPayload}
		}
		attrs := []any{
			slog.String("op", op), slog.String("request", request.RequestID),
			slog.String("approval", request.ApprovalID),
		}
		answer, err := h.Host.ApprovalVerdicts(ctx, request.RequestID, request.ApprovalID, claim)
		if err != nil {
			return nil, h.failed(ctx, attrs, err, claim)
		}
		result := verdictResult{State: answer.State, Class: answer.Class, Instruction: answer.Instruction}
		if answer.State == contracts.ApprovalUsable || answer.State == contracts.ApprovalGranted {
			action := answer.Action
			result.Action = &action
		}
		attrs = append(attrs, slog.Int("actionLength", len(answer.Action)), slog.String("refusal", answer.Class))
		return h.answered(op, attrs, answer.State, result)
	}
}

// answered checks the result against the wire's schema and logs the op.
func (h *Handler) answered(op string, attrs []any, state string, result any) (json.RawMessage, error) {
	encoded, err := json.Marshal(result)
	if err != nil || len(encoded) > wire.MaxCallPayloadBytes-256 ||
		wire.ValidateOpPayload(op, wire.OpResult, encoded) != nil {
		h.log().Warn("approval op failed",
			append(attrs, slog.String("class", string(wire.ClassUpstreamFailed)), slog.String("upstream", "unreadable"))...)
		return nil, &surface.CallFailure{Class: wire.ClassUpstreamFailed, Instruction: UnreadableInstruction}
	}
	h.log().Info("approval op answered", append(attrs, slog.String("state", state))...)
	return encoded, nil
}

// failed answers a host failure: a request never rung is `not_permitted` and
// nothing was sent; a missed deadline is the platform unavailable — 🔴 for a
// claim, a grant that may have been spent; anything else carries the
// platform's class and sentence.
func (h *Handler) failed(ctx context.Context, attrs []any, err error, claim bool) *surface.CallFailure {
	if errors.Is(err, contracts.ErrUnknownRequest) {
		h.log().Warn("approval op failed", append(attrs, slog.String("class", string(wire.ClassNotPermitted)),
			slog.String("upstream", "unknown_request"))...)
		return &surface.CallFailure{Class: wire.ClassNotPermitted, Instruction: UnknownRequestInstruction}
	}
	failure := &surface.CallFailure{Class: wire.ClassUpstreamFailed, Instruction: UnavailableInstruction}
	if claim {
		failure.Instruction = UncertainClaimInstruction
	}
	upstream := "internal"
	var classified contracts.ClassifiedError
	switch {
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
		upstream = "platform_unavailable"
	case errors.As(err, &classified):
		upstream = classified.ErrorClass()
		if instruction := classified.ErrorInstruction(); instruction != "" {
			failure.Instruction = instruction
		}
	}
	if upstream != "internal" {
		raw, _ := json.Marshal(map[string]string{"class": upstream})
		failure.Upstream = raw
	}
	h.log().Warn("approval op failed", append(attrs, slog.String("class", string(failure.Class)),
		slog.String("upstream", upstream))...)
	return failure
}
