// Package memory is an AgentsHost held entirely in memory, seeded by its
// caller rather than by a script.
//
// 🔴 Its only job is to prove the contract suite is a suite and not a second
// description of the fixture. A suite written against one implementation drifts
// into testing that implementation's shape — its script format, its validation,
// its file loading — and then passes for the real gateway host on the day it
// arrives while asserting nothing about it. Two implementations from one table
// is what keeps the assertions about the CONTRACT.
//
// It is deliberately the dumbest thing that can satisfy the interface: no
// script, no validation, no files. Where it and the fixture agree, the suite is
// testing the contract; where they would have to differ, the suite has no
// business asserting.
package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/approvalsim"
	"github.com/uffici-ai/uffici-companion/internal/infra/logsim"
	"github.com/uffici-ai/uffici-companion/internal/protocol"
)

// Host is an in-memory AgentsHost.
type Host struct {
	// Recorder is the log side (#2264), shared with the fixture.
	*logsim.Recorder

	mu       sync.Mutex
	handlers contracts.Handlers
	open     bool

	conversations map[string]*conversation
	requests      map[string]openRequest
	acked         []string
	posts         int
	questions     []contracts.Question
	openerReads   int
	deltaReads    int
	// The budgets every read was given, in order (#2331).
	deltaBudgets  []int
	openerBudgets []int
	// rung is every request a ring delivered, never forgotten at close (#2349).
	rung      map[string]string
	tools     map[string][]contracts.Tool
	answers   map[string]contracts.ToolResult
	toolCalls []ToolCall
	// callNames maps each URN a call was answered with to its tool (#2454), so
	// a re-run resolves the URN the way the platform does: by a call made.
	callNames map[string]string
	extras    []contracts.PostExtras
	// The agent's memory (#2385): every op served, and what each answers.
	memoryCalls   []OpCall
	memoryAnswers map[contracts.MemoryOp]json.RawMessage
	memoryErr     error
	// The platform facts (#3420).
	org          string
	features     []string
	connectFacts *contracts.ConnectFacts
	statuses     map[string]contracts.ConversationStatus
	statusErr    error
	// agentID is the stand-in agent's id, stamped on its harness settings.
	agentID string
	// settings is the agent's harness settings block (#3433).
	settings protocol.SettingsRelay
	// approvals is the harness approvals (#3416), the stand-ins' shared table.
	approvals *approvalsim.Book
}

// AgentID is the stand-in agent's id the memory host stamps on its harness
// settings blocks (#3433).
const AgentID = "9a1c2b3d-4e5f-4a6b-8c7d-0e1f2a3b4c5d"

// ToolCall is one recorded tool call (#2349).
type ToolCall struct {
	RequestID string
	Name      string
	Arguments json.RawMessage
	// RerunOf is the URN a re-run named (#2454); empty for a first call.
	RerunOf string
}

type conversation struct {
	offset  string
	entries []contracts.Entry
	context *contracts.Context
	changed []contracts.ContextChange
	send    *contracts.ChannelSend
	person  *contracts.PersonRequested
}

type openRequest struct {
	conversationID string
	throughCursor  string
}

// New returns an empty host.
func New() *Host {
	return &Host{
		Recorder:      logsim.NewRecorder(),
		conversations: map[string]*conversation{},
		requests:      map[string]openRequest{},
		rung:          map[string]string{},
		tools:         map[string][]contracts.Tool{},
		answers:       map[string]contracts.ToolResult{},
		callNames:     map[string]string{},
		statuses:      map[string]contracts.ConversationStatus{},
		agentID:       AgentID,
		approvals:     approvalsim.NewBook(),
	}
}

// Seed adds a conversation with its entries and committed offset.
func (h *Host) Seed(conversationID, offset string, entries []contracts.Entry) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.conversations[conversationID] = &conversation{offset: offset, entries: entries}
}

// SetContext gives a seeded conversation the context its delta read carries
// (#2331); nil reads as a gateway that sends none.
func (h *Host) SetContext(conversationID string, context *contracts.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if state, ok := h.conversations[conversationID]; ok {
		state.context = context
	}
}

// SetContextChanged gives a seeded conversation the levels its delta read names
// as changed since the agent's last answer (2026-10-12).
func (h *Host) SetContextChanged(conversationID string, changed []contracts.ContextChange) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if state, ok := h.conversations[conversationID]; ok {
		state.changed = changed
	}
}

// SetPersonRequested gives a seeded conversation the request for a person its
// delta read names (#3190); nil reads as nobody asked.
func (h *Host) SetPersonRequested(conversationID string, person *contracts.PersonRequested) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if state, ok := h.conversations[conversationID]; ok {
		state.person = person
	}
}

// SetChannelSend gives a seeded conversation the closed send window its delta
// read names (#3179); nil reads as a channel that sends.
func (h *Host) SetChannelSend(conversationID string, send *contracts.ChannelSend) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if state, ok := h.conversations[conversationID]; ok {
		state.send = send
	}
}

// OpenDoorbell registers the handlers.
func (h *Host) OpenDoorbell(ctx context.Context, handlers contracts.Handlers) (contracts.DoorbellClaim, error) {
	if handlers.OnRing == nil || handlers.OnCancel == nil || handlers.OnDisconnect == nil {
		return nil, fmt.Errorf("memory: OpenDoorbell needs all three handlers")
	}
	// A stand-in host's one connection is its open: the steps before the first
	// ring run here, once, before any ring can be played (#3254 requirement 39).
	if handlers.BeforeRings != nil {
		if err := handlers.BeforeRings(ctx); err != nil {
			return nil, fmt.Errorf("memory: the steps before the first ring did not pass: %w", err)
		}
	}
	h.mu.Lock()
	if h.open {
		h.mu.Unlock()
		return nil, fmt.Errorf("memory: the doorbell is already open")
	}
	h.handlers = handlers
	h.open = true
	h.mu.Unlock()
	// A connection carries the latest block, as the doorbell's hello does: one
	// set while no doorbell was open is delivered now, the same one again is not.
	if block, known := h.settings.Latest(); known && h.settings.Deliver(block) && handlers.OnHarnessSettings != nil {
		handlers.OnHarnessSettings(block)
	}
	return claimFunc(func() error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.open = false
		return nil
	}), nil
}

type claimFunc func() error

func (c claimFunc) Close() error { return c() }

// Ack records the acknowledgement.
func (h *Host) Ack(_ context.Context, ringID string) error {
	if ringID == "" {
		return fmt.Errorf("memory: Ack with no ring id")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.acked = append(h.acked, ringID)
	return nil
}

// ReadSince returns (since, through], omitting the agent's own entries, and the
// conversation's context.
func (h *Host) ReadSince(_ context.Context, conversationID, since, through string, contextBudgetTokens int) (contracts.Read, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	state, ok := h.conversations[conversationID]
	if !ok {
		return contracts.Read{}, fmt.Errorf("memory: no conversation %q", conversationID)
	}
	h.deltaReads++
	h.deltaBudgets = append(h.deltaBudgets, contextBudgetTokens)
	out := make([]contracts.Entry, 0, len(state.entries))
	for _, entry := range state.entries {
		if since != "" && entry.Cursor <= since {
			continue
		}
		if through != "" && entry.Cursor > through {
			continue
		}
		if entry.Author.Self {
			continue
		}
		out = append(out, entry)
	}
	return contracts.Read{Entries: out, Context: state.context, ContextChanged: state.changed, ChannelSend: state.send, PersonRequested: state.person}, nil
}

// ReadOpener returns the tail through `through`, including the agent's own.
func (h *Host) ReadOpener(_ context.Context, conversationID, through string, budgetTokens int) ([]contracts.Entry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	state, ok := h.conversations[conversationID]
	if !ok {
		return nil, fmt.Errorf("memory: no conversation %q", conversationID)
	}
	h.openerReads++
	h.openerBudgets = append(h.openerBudgets, budgetTokens)
	out := make([]contracts.Entry, 0, len(state.entries))
	for _, entry := range state.entries {
		if through != "" && entry.Cursor > through {
			continue
		}
		out = append(out, entry)
	}
	return out, nil
}

// Post records one outbound message.
func (h *Host) Post(_ context.Context, requestID, conversationID, _ string, extras *contracts.PostExtras) (string, error) {
	if requestID == "" || conversationID == "" {
		return "", fmt.Errorf("memory: Post needs a request and a conversation")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.posts++
	if extras != nil {
		h.extras = append(h.extras, *extras)
		if extras.Question != nil {
			h.questions = append(h.questions, *extras.Question)
		}
	}
	return fmt.Sprintf("msg_%03d", h.posts), nil
}

// SetTools gives a conversation its tool catalog (#2349).
func (h *Host) SetTools(conversationID string, tools []contracts.Tool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.tools[conversationID] = tools
}

// SetToolResult is what a call of one tool answers. 🔴 The URN is the
// caller's, never built here: a call URN is opaque to the companion.
func (h *Host) SetToolResult(name string, result contracts.ToolResult) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.answers[name] = result
}

// ListTools returns a conversation's catalog; an unseeded one lists none.
func (h *Host) ListTools(_ context.Context, conversationID string) ([]contracts.Tool, error) {
	if conversationID == "" {
		return nil, fmt.Errorf("memory: ListTools needs a conversation")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]contracts.Tool{}, h.tools[conversationID]...), nil
}

// CallTool records a call on a rung request and answers the tool's configured
// result — `{"ok":true}` and no URN when none was set; a request no ring
// delivered is refused before anything is recorded.
func (h *Host) CallTool(_ context.Context, requestID, name string, arguments json.RawMessage) (contracts.ToolResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, known := h.rung[requestID]; !known {
		return contracts.ToolResult{}, contracts.ErrUnknownRequest
	}
	h.toolCalls = append(h.toolCalls, ToolCall{RequestID: requestID, Name: name, Arguments: arguments})
	return h.answerLocked(name), nil
}

// RerunTool records a re-run on a rung request and answers the original tool's
// configured result (#2454). A URN no call here was answered with is an error,
// as the platform's `not_found` is; a request no ring delivered is refused
// before anything is recorded.
func (h *Host) RerunTool(_ context.Context, requestID, call string) (contracts.ToolResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, known := h.rung[requestID]; !known {
		return contracts.ToolResult{}, contracts.ErrUnknownRequest
	}
	name, made := h.callNames[call]
	if !made {
		return contracts.ToolResult{}, fmt.Errorf("memory: no call %s was made", call)
	}
	h.toolCalls = append(h.toolCalls, ToolCall{RequestID: requestID, Name: name, RerunOf: call})
	return h.answerLocked(name), nil
}

// answerLocked is one tool's configured answer — `{"ok":true}` and no URN when
// none was set — remembering the URN it carries for a later re-run.
func (h *Host) answerLocked(name string) contracts.ToolResult {
	answer, ok := h.answers[name]
	if !ok {
		return contracts.ToolResult{Result: json.RawMessage(`{"ok":true}`)}
	}
	if answer.CallURN != "" {
		h.callNames[answer.CallURN] = name
	}
	return answer
}

// OpCall is one memory op the in-memory host served (#2385).
type OpCall struct {
	Op        contracts.MemoryOp
	RequestID string
	Body      json.RawMessage
}

// Memory records an op on a rung request and answers the op's configured answer —
// `SetMemoryAnswer` — or the error set by `SetMemoryError`; a request no ring
// delivered is refused before anything is recorded.
func (h *Host) Memory(_ context.Context, op contracts.MemoryOp, requestID string, body json.RawMessage) (json.RawMessage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, known := h.rung[requestID]; !known {
		return nil, contracts.ErrUnknownRequest
	}
	h.memoryCalls = append(h.memoryCalls, OpCall{Op: op, RequestID: requestID, Body: append(json.RawMessage(nil), body...)})
	if h.memoryErr != nil {
		return nil, h.memoryErr
	}
	if answer, ok := h.memoryAnswers[op]; ok {
		return answer, nil
	}
	return nil, fmt.Errorf("memory: no answer configured for %q", op)
}

// SetMemoryAnswer configures what one memory op answers.
func (h *Host) SetMemoryAnswer(op contracts.MemoryOp, answer json.RawMessage) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.memoryAnswers == nil {
		h.memoryAnswers = map[contracts.MemoryOp]json.RawMessage{}
	}
	h.memoryAnswers[op] = answer
}

// SetMemoryError makes every memory op fail with err; nil clears it.
func (h *Host) SetMemoryError(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.memoryErr = err
}

// MemoryCalls returns the recorded memory ops.
func (h *Host) MemoryCalls() []OpCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]OpCall(nil), h.memoryCalls...)
}

// PostExtras returns every post's extras that carried any, in order.
func (h *Host) PostExtras() []contracts.PostExtras {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]contracts.PostExtras(nil), h.extras...)
}

// ToolCalls returns the recorded tool calls.
func (h *Host) ToolCalls() []ToolCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]ToolCall(nil), h.toolCalls...)
}

// CloseRequest closes a request, committing the offset only when the outcome
// earns it.
func (h *Host) CloseRequest(_ context.Context, requestID string, outcome contracts.Outcome, _ string) error {
	if requestID == "" {
		return fmt.Errorf("memory: CloseRequest with no request id")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	request, known := h.requests[requestID]
	if !known {
		return nil
	}
	delete(h.requests, requestID)
	if !outcome.AdvancesOffset() {
		return nil
	}
	if state, ok := h.conversations[request.conversationID]; ok {
		if request.throughCursor > state.offset {
			state.offset = request.throughCursor
		}
	}
	return nil
}

// Close releases the host.
func (h *Host) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.open = false
	return nil
}

// DeliverRing plays a ring at the companion.
func (h *Host) DeliverRing(ring contracts.Ring) error {
	h.mu.Lock()
	if !h.open {
		h.mu.Unlock()
		return fmt.Errorf("memory: no doorbell is open")
	}
	handler := h.handlers.OnRing
	h.requests[ring.RequestID] = openRequest{
		conversationID: ring.ConversationID, throughCursor: ring.ThroughCursor,
	}
	h.rung[ring.RequestID] = ring.ConversationID
	h.mu.Unlock()
	handler(ring)
	return nil
}

// OffsetOf reports a conversation's committed offset.
func (h *Host) OffsetOf(conversationID string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	state, ok := h.conversations[conversationID]
	if !ok {
		return "", fmt.Errorf("memory: no conversation %q", conversationID)
	}
	return state.offset, nil
}

// ReadCounts reports the delta and opener reads served.
func (h *Host) ReadCounts() (delta, opener int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.deltaReads, h.openerReads
}

// DeliverCancel withdraws an open request at the companion.
//
// The fixture host's counterpart. Both delivery doors sit outside AgentsHost
// deliberately — the real host delivers because the platform rang — but the two
// stand-ins must offer the same ones, or a test written against one cannot run
// against the other.
func (h *Host) DeliverCancel(requestID string, reason contracts.CancelReason) error {
	h.mu.Lock()
	if !h.open {
		h.mu.Unlock()
		return fmt.Errorf("memory: no doorbell is open")
	}
	handler := h.handlers.OnCancel
	h.mu.Unlock()
	handler(requestID, reason)
	return nil
}

// DeliverRelease tells the companion a conversation was released (#2356), as
// the doorbell would. A nil OnRelease drops it, as the real host does.
func (h *Host) DeliverRelease(conversationID string, reason contracts.ReleaseReason) error {
	h.mu.Lock()
	if !h.open {
		h.mu.Unlock()
		return fmt.Errorf("memory: no doorbell is open")
	}
	handler := h.handlers.OnRelease
	h.mu.Unlock()
	if handler != nil {
		handler(conversationID, reason)
	}
	return nil
}

// Questions returns every question a post carried (#2232), in order.
func (h *Host) Questions() []contracts.Question {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]contracts.Question(nil), h.questions...)
}

// Budgets reports the context budget every delta read and the budget every
// opener read was given, in order.
func (h *Host) Budgets() (delta, opener []int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]int(nil), h.deltaBudgets...), append([]int(nil), h.openerBudgets...)
}

// The platform facts (#3420) — what the stub answers, set by its caller.

// SetOrganization sets what Organization answers; empty is not known.
func (h *Host) SetOrganization(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.org = id
}

// Organization answers what SetOrganization set.
func (h *Host) Organization() (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.org, h.org != ""
}

// SetConnectFacts records the facts; ConnectFactsSet reads them back.
func (h *Host) SetConnectFacts(facts contracts.ConnectFacts) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.connectFacts = &facts
}

// ConnectFactsSet reports the facts last set, nil when none were.
func (h *Host) ConnectFactsSet() *contracts.ConnectFacts {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.connectFacts
}

// SetPlatformFeatures sets what PlatformFeatures answers; nil is not known.
func (h *Host) SetPlatformFeatures(features []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.features = slices.Clone(features)
}

// PlatformFeatures answers what SetPlatformFeatures set.
func (h *Host) PlatformFeatures() ([]string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.features == nil {
		return nil, false
	}
	return slices.Clone(h.features), true
}

// SetConversationStatus sets one conversation's status; an unset id is unknown.
func (h *Host) SetConversationStatus(conversationID string, status contracts.ConversationStatus) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.statuses[conversationID] = status
}

// RefuseStatuses makes every status call answer err (nil answers again).
func (h *Host) RefuseStatuses(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.statusErr = err
}

// ConversationStatuses answers what was set, unknown for the rest.
func (h *Host) ConversationStatuses(_ context.Context, conversationIDs []string) (map[string]contracts.ConversationStatus, error) {
	if len(conversationIDs) > contracts.ConversationStatusMaxIDs {
		return nil, contracts.ErrTooManyConversations
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.statusErr != nil {
		return nil, h.statusErr
	}
	out := make(map[string]contracts.ConversationStatus, len(conversationIDs))
	for _, id := range conversationIDs {
		status, ok := h.statuses[id]
		if !ok {
			status = contracts.StatusUnknown
		}
		out[id] = status
	}
	return out, nil
}

// HarnessSettings is the latest block SetHarnessSettings accepted (#3433).
func (h *Host) HarnessSettings() (contracts.HarnessSettings, bool) { return h.settings.Latest() }

// SetHarnessSettings plays the platform relaying a harness settings block
// (#3433): stamped with the stand-in agent's id and the current organization,
// through the one parse every block takes. A refusal is returned unchanged and
// the previous block stays; an accepted block reaches OnHarnessSettings — now,
// when a doorbell is open, else when one opens — only when its revision or
// organization differs from the last delivered.
func (h *Host) SetHarnessSettings(revision int, settings json.RawMessage) error {
	h.mu.Lock()
	agent, org := h.agentID, h.org
	h.mu.Unlock()
	block, err := h.settings.StandInBlock(agent, org, revision, settings)
	if err != nil {
		return err
	}
	h.mu.Lock()
	open, handler := h.open, h.handlers.OnHarnessSettings
	h.mu.Unlock()
	if open && h.settings.Deliver(block) && handler != nil {
		handler(block)
	}
	return nil
}

// HarnessSettingsRefused is the byte count of the last block refused, 0 when
// none was (#3433).
func (h *Host) HarnessSettingsRefused() int { return h.settings.RefusedBytes() }

// SendCatalogRefresh plays a person asking the machine to read its model
// catalog again (#3606): the id reaches OnCatalogRefresh while a doorbell is
// open, and is dropped while none is — never queued, never replayed by a later
// connection, as the platform's `refresh` frame is not.
func (h *Host) SendCatalogRefresh(refreshID int64) error {
	h.mu.Lock()
	open, handler := h.open, h.handlers.OnCatalogRefresh
	h.mu.Unlock()
	if open && handler != nil {
		handler(refreshID)
	}
	return nil
}
