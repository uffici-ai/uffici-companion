// Package contracts holds the interfaces the companion depends on, and nothing
// else: no implementation, no I/O, no third-party import.
//
// This is the platform's interface-first pattern carried into Go idiom
// (the platform's architecture and contracts rules): code depends on the
// interface, implementations live under `internal/infra/<backend>/`, and
// `internal/registry` hands out the one selected by configuration. A test
// substitutes an implementation; it never reaches for a concrete type.
//
// 🔴 `AgentsHost` is named for the REAL host, not for the fixture. Wave 1 shipped
// a scripted implementation so the local surface could be built and proven
// without a platform; wave 1b's `GatewayAgentsHost` (#2077) slots in behind this
// interface with its METHODS unchanged. Two struct-level amendments were made
// when it did, both to say what the platform's protocol says: `Cause` carries
// the author's type (the ring's `cause.author.type`), and the person's stop is
// `stop`, the protocol's word — the local wire keeps its own `stopped`, mapped at
// the surface. Every method here is written for what the platform can actually
// answer, not for what a script finds convenient — if the fixture ever needs a
// method the gateway could not implement, the interface is wrong and the
// fixture is the thing to change.
package contracts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Ring is the platform's doorbell envelope: **ids and a reason, never content**.
//
// 🔴 The word is deliberate and reserved. A ring travels the network hop; a
// brief travels the local wire and carries the conversation content the
// platform authorized. Calling either by the other's name is how the content
// boundary between the two hops stops being visible in the code.
type Ring struct {
	// RingID identifies this delivery, and is what Ack acknowledges. A
	// redelivery of the same request carries a NEW ring id.
	RingID string
	// RequestID identifies the request across redeliveries.
	RequestID string
	// ConversationID is the conversation this request answers in.
	ConversationID string
	// Reason is the platform's wake vocabulary, carried through verbatim.
	Reason string
	// Cause is the recorded human cause: the entry and its author.
	Cause Cause
	// Deadline is when the companion must give up and close as expired.
	Deadline time.Time
	// SinceCursor is the exclusive lower bound of the delta; empty for a
	// conversation's first request.
	SinceCursor string
	// ThroughCursor is the inclusive upper bound, fixed when the request opened,
	// so a redelivery recomputes the same range.
	ThroughCursor string
	// ResetSession tells the plugin it must not resume a harness session.
	ResetSession bool
}

// Cause is the entry that caused a request, and who wrote it — by type and id,
// never by name: a ring carries ids only.
type Cause struct {
	EntryID string
	// AuthorType is the protocol's author type: `user`, `agent`, `system` or
	// `external`. Empty from a host that does not know it.
	AuthorType string
	AuthorID   string
}

// Entry is one transcript entry as the platform read it.
//
// It mirrors the wire's entry, deliberately: the companion maps one to one and
// composes nothing. Keeping a separate type here is what stops the wire's JSON
// shape from becoming the host's interface — they are versioned separately, and
// the day they diverge the mapping is one function rather than a rewrite.
type Entry struct {
	ID          string
	Cursor      string
	At          time.Time
	Author      Author
	Kind        string
	Text        string
	Attachments []Attachment
}

// EntryKindSummary is the platform's summary entry (#2451): its own text
// standing for earlier messages, carried on an opener and never on a delta.
// The one kind the companion names — to count it and to script it; it renders
// nothing and parses nothing in it.
const EntryKindSummary = "summary"

// Context is what the agent is told before the conversation (#2331): the
// identity block first, then the organization's and each place's pinned
// context, composed by the PLATFORM. The companion forwards it one to one and
// composes nothing; a part the platform could not get is named in Missing.
type Context struct {
	Blocks  []ContextBlock
	Tokens  int
	Bounded bool
	Missing []ContextMissing
}

// ContextBlock is one composed level. Depth is absent on the identity block.
type ContextBlock struct {
	Name   string
	Scope  string
	Depth  *int
	Tokens int
	Text   string
}

// ContextMissing is a part the brief should have had, with the sentence the
// agent relays to the person.
type ContextMissing struct {
	Part        string
	Class       string
	Instruction string
}

// Read is one delta read: the entries, whether the platform trimmed them, and
// the context the brief carries — nil when the platform sent none (an older
// gateway), never an empty stand-in.
type Read struct {
	Entries []Entry
	Bounded bool
	Context *Context
	// ContextChanged names the levels a person changed since the agent last
	// answered here (2026-10-12); empty when nothing changed or none was sent.
	ContextChanged []ContextChange
	// ChannelSend names a conversation whose channel will not send a free-form
	// reply now (#3179), with the class and the sentence the agent relays; nil
	// whenever the channel sends, and from an older gateway.
	ChannelSend *ChannelSend
	// PersonRequested names a conversation whose correspondent asked for a
	// person (#3190), with the class and the sentence the agent relays; nil when
	// nobody asked, and from an older gateway.
	PersonRequested *PersonRequested
}

// PersonRequested is a correspondent's request for a person as the platform
// named it: the transport, when, the class and the instruction. The companion
// forwards it one to one and reads none of it.
type PersonRequested struct {
	Channel     string
	RequestedAt string
	Class       string
	Instruction string
}

// ChannelSend is a closed send window as the platform named it: the transport,
// its verdict, when the window closed (empty for a channel with none), the class
// and the instruction. The companion forwards it one to one and reads none of it.
type ChannelSend struct {
	Channel     string
	Verdict     string
	ClosesAt    string
	Class       string
	Instruction string
}

// ContextChange is one context level that changed since the agent's last answer.
type ContextChange struct {
	Name  string
	Scope string
}

// Author is who wrote an entry.
type Author struct {
	Type   string
	ID     string
	Label  string
	Handle string
	// Self is true for the answering agent's own entries: a delta omits them,
	// an opener includes them.
	Self bool
}

// Attachment is a file an entry carries, by reference.
type Attachment struct {
	ID   string
	Name string
	Ref  string
	// LocalPath is where the companion prefetched the file, relative to the
	// workspace (#2673) — or to the conversation's folder when the plugin asked
	// for one (#3255) — the companion's own fact, never the platform's. Empty
	// when it was not prefetched.
	LocalPath string
	// PrefetchClass says why a prefetch the plugin asked for did not happen
	// (`over_budget`, a platform class, …); empty when it did or was not asked.
	PrefetchClass string
}

// Outcome is how a request closed.
type Outcome string

const (
	// OutcomeAnswered — the agent answered. Advances the offset.
	OutcomeAnswered Outcome = "answered"
	// OutcomeEmpty — the agent had nothing to say, explicitly. Advances the
	// offset: the entries WERE considered.
	OutcomeEmpty Outcome = "empty"
	// OutcomeError — the turn failed. 🔴 Leaves the offset.
	OutcomeError Outcome = "error"
	// OutcomeCancelled — stopped, superseded or expired. 🔴 Leaves the offset.
	OutcomeCancelled Outcome = "cancelled"
)

// AdvancesOffset reports whether closing with this outcome commits the
// conversation's offset.
//
// 🔴 ONLY answered and empty. This is the one-line rule behind the most
// expensive silent bug this design admits: advancing on a cancelled or errored
// request means the next brief starts AFTER entries nobody answered, so a
// superseded turn's messages are never seen by any agent, ever. It is a
// function rather than a `switch` at each call site precisely so there is one
// place to get it right and one place to test (decision 40).
func (o Outcome) AdvancesOffset() bool {
	return o == OutcomeAnswered || o == OutcomeEmpty
}

// CancelReason is why an open request was withdrawn.
type CancelReason string

const (
	// CancelStop — a person stopped the turn. The protocol's word; the local
	// wire calls it `stopped`, and the surface maps one onto the other.
	CancelStop CancelReason = "stop"
	// CancelSuperseded — a newer request arrived for the same conversation.
	CancelSuperseded CancelReason = "superseded"
	// CancelExpired — the deadline passed with no close.
	CancelExpired CancelReason = "expired"
)

// ReleaseReason is why the platform released a conversation (#2356) — the
// protocol's words, carried to the local wire verbatim.
type ReleaseReason string

const (
	// ReleasePassEnded — the agent's lane pass on a card ended.
	ReleasePassEnded ReleaseReason = "pass_ended"
	// ReleaseArchived — the card was archived.
	ReleaseArchived ReleaseReason = "archived"
	// ReleaseDeleted — the card's conversation was deleted.
	ReleaseDeleted ReleaseReason = "deleted"
)

// Handlers is what an AgentsHost calls on the companion. Every one is invoked
// on the host's own goroutine and must not block.
type Handlers struct {
	// OnRing delivers a new request.
	OnRing func(Ring)
	// OnCancel withdraws an open request.
	OnCancel func(requestID string, reason CancelReason)
	// OnRelease says the harness may let go of a conversation (#2356). Optional:
	// a nil handler drops the frame.
	OnRelease func(conversationID string, reason ReleaseReason)
	// OnDisconnect reports the doorbell closing, with a classified reason.
	OnDisconnect func(reason string)
	// BeforeRings runs after EVERY connect ticket, before any frame that
	// connection carries reaches the handlers above (#3254 requirement 39).
	// Optional. An error holds every later frame, in order, until it passes on a
	// later connection; the context's error ends delivery.
	BeforeRings func(ctx context.Context) error
	// OnHarnessSettings hands on the agent's harness settings block (#3433).
	// Optional: a nil handler drops it, as OnRelease. Called for each accepted
	// block whose revision or organization differs from the last one this host
	// delivered, across connections: a reconnect that brings the same block
	// delivers nothing. 🔴 The block is never read, logged or written to disk.
	OnHarnessSettings func(HarnessSettings)
	// OnCatalogRefresh hands on a person's ask that the machine read its
	// harness's model catalog again (#3606): the ask's id, once per `refresh`
	// frame, never deduplicated and never replayed by a reconnect. Optional: a
	// nil handler drops it. The id is the only thing ever logged of it.
	OnCatalogRefresh func(refreshID int64)
	// OnPlatformFeatures says the platform's feature list changed on the open
	// doorbell (#3432) — the list as PlatformFeatures now answers it. Optional:
	// a nil handler drops it. The companion re-reads what it sets through
	// SetConnectFacts, which depends on the list.
	OnPlatformFeatures func(features []string)
}

// HarnessSettings is the agent's harness settings block as the platform relays
// it (#3433): the two ids, opaque; the revision; and the settings object,
// which the companion never reads — the plugin does (#3431).
type HarnessSettings struct {
	AgentID        string
	OrganizationID string
	Revision       int
	Settings       json.RawMessage
}

// HarnessSettingsMaxBytes bounds the serialized `settings` field (#3433): a
// larger block is refused, and the previous one stays.
const HarnessSettingsMaxBytes = 16 << 10

// DoorbellClaim is one open doorbell connection. Closing it stops delivery.
type DoorbellClaim interface {
	Close() error
}

// AgentsHost is the platform, as the companion sees it.
//
// 🔴 The companion acknowledges a ring ON RECEIPT — before the harness has seen
// anything — because the acknowledgement means "this daemon has it", not "the
// agent answered it". Conflating the two would make every slow harness look
// like a dropped delivery and trigger redelivery storms.
type AgentsHost interface {
	// OpenDoorbell starts delivery and returns the claim that stops it.
	OpenDoorbell(ctx context.Context, handlers Handlers) (DoorbellClaim, error)

	// Ack tells the platform this companion has the ring.
	Ack(ctx context.Context, ringID string) error

	// ReadSince returns the delta for a request: (sinceCursor, throughCursor],
	// with the answering agent's own entries omitted, and the context the brief
	// carries (#2331). `contextBudgetTokens` is the plugin's declared budget,
	// passed through for the platform to size the context; 0 sends none.
	ReadSince(ctx context.Context, conversationID, sinceCursor, throughCursor string, contextBudgetTokens int) (Read, error)

	// ReadOpener returns the verbatim recent tail within the harness's declared
	// budget, INCLUDING the agent's own entries.
	//
	// 🔴 Called only after an ack naming a FRESH session. The local hop is free
	// and the network hop is not: a resumed session already has its context, so
	// reading an opener for one would buy nothing and cost a platform read on
	// every turn (decision 43).
	ReadOpener(ctx context.Context, conversationID, throughCursor string, budgetTokens int) ([]Entry, error)

	// Post sends one outbound message. Every post means "more coming"; the
	// request closes with CloseRequest. Extras, optional, carry what a post may
	// add: a question makes the post the harness ASKING the person (#2232), and
	// citations and activity say what the answer rests on (#2349).
	Post(ctx context.Context, requestID, conversationID, text string, extras *PostExtras) (messageID string, err error)

	// ListTools returns the agent's Uffici tools for one conversation, as the
	// platform lists them (#2349). A denied tool is never listed.
	ListTools(ctx context.Context, conversationID string) ([]Tool, error)

	// CallTool makes one tool call on a request this companion was rung for,
	// under that request's conversation (#2349). 🔴 A tool is not idempotent: an
	// implementation NEVER sends the call twice once it may have reached the
	// platform. Arguments and the result are tenant content and never logged.
	CallTool(ctx context.Context, requestID, name string, arguments json.RawMessage) (ToolResult, error)

	// RerunTool re-runs a call the platform recorded, named by its `tool_call`
	// URN, on a request this companion was rung for (#2454): the platform runs
	// the recorded tool with the recorded arguments as a NEW call, through
	// today's approvals. 🔴 Never sent twice once it may have reached the
	// platform — a re-run is a tool call, and a tool is not idempotent. The
	// result is tenant content and never logged (the URN is an id and may be).
	// A request never rung is ErrUnknownRequest, before anything is sent.
	RerunTool(ctx context.Context, requestID, call string) (ToolResult, error)

	// Memory runs one of the agent's memory ops on a request this companion was
	// rung for, under that request's conversation (#2385). Body is the op's wire
	// payload; 🔴 the request it is bound to is ALWAYS the argument, never one the
	// body carries. The answer is the platform's, as JSON. 🔴 Never sent twice
	// once it may have reached the platform (a remember is not idempotent), and
	// neither the body nor the answer is ever logged — facts and queries are tenant
	// content. A request never rung is ErrUnknownRequest, before anything is sent.
	Memory(ctx context.Context, op MemoryOp, requestID string, body json.RawMessage) (json.RawMessage, error)

	// OpenApproval asks a person to approve the harness's own command, on a
	// request this companion was rung for (#3416). kind is the approval kind
	// (ApprovalKindHarnessCommand); action is the command's text. The answer is
	// the platform's, one of three states: ApprovalOpened (a new approval, its id
	// and the sentence the agent relays), ApprovalAlreadyOpen (one is still
	// pending in this conversation — its id, whether it is the same action, the
	// sentence) or ApprovalRefused (a class and the sentence). 🔴 The request it
	// is bound to is ALWAYS the argument; a request never rung is
	// ErrUnknownRequest, before anything is sent. Never sent twice once it may
	// have reached the platform. 🔴 action is tenant content: never logged — a
	// log line carries ids, the state and the action's length.
	OpenApproval(ctx context.Context, requestID, kind, action string) (ApprovalOpen, error)

	// ApprovalVerdicts reads (claim false) or claims (claim true) an approval
	// the asking agent opened in this conversation, on ANY request of this agent
	// this companion was rung for there (#3416). The read changes nothing and
	// answers ApprovalUsable with the approved action, or a state alone
	// (pending, consumed, expired, denied, not_found). The claim is the moment
	// of use: it answers ApprovalGranted with the action EXACTLY ONCE — a repeat,
	// from any request, is ApprovalConsumed — or ApprovalRefused with a class
	// (terms_overdue, approvals_off) and the sentence, or a state alone. 🔴 A
	// claim is never sent twice once it may have reached the platform; a request
	// never rung is ErrUnknownRequest, before anything is sent. The action is
	// tenant content and never logged.
	ApprovalVerdicts(ctx context.Context, requestID, approvalID string, claim bool) (ApprovalVerdict, error)

	// CloseRequest closes a request with its outcome, and an error class when
	// the outcome is an error.
	CloseRequest(ctx context.Context, requestID string, outcome Outcome, errorClass string) error

	// ConversationStatuses asks which of the conversations this machine holds are
	// still live, in the Trash, purged, left or unknown, for this agent (#3420).
	// At most ConversationStatusMaxIDs ids a call; an empty list answers an empty
	// map and asks nothing. 🔴 Every failure — a refusal, an older platform that
	// does not serve the read (`unsupported`), an answer this build cannot read —
	// is a returned error, NEVER a status: a caller that acts on `purged` must
	// only ever hear it from the platform.
	ConversationStatuses(ctx context.Context, conversationIDs []string) (map[string]ConversationStatus, error)

	// Organization is the organization id from the newest connect-ticket or
	// conversation-ticket answer this host received (#3420); known is false
	// until one carried it.
	Organization() (id string, known bool)

	// SetConnectFacts sets what the NEXT connect-ticket request carries beyond
	// the host's construction-time fields (#3420).
	SetConnectFacts(facts ConnectFacts)

	// PlatformFeatures is the platform's feature list as this host last heard it
	// (#3420) — from a doorbell hello or a conversation-ticket answer, or the
	// copy kept from an earlier run; known is false until either. A list the
	// companion does not understand is carried, never branched on.
	PlatformFeatures() (features []string, known bool)

	// HarnessSettings is the latest harness settings block this host accepted
	// (#3433), kept across doorbell reconnects; known is false until the first
	// one arrived. A refused block never replaces it.
	HarnessSettings() (settings HarnessSettings, known bool)

	// Close releases the host's resources.
	Close() error
}

// ConversationStatus is what the platform answers about one conversation this
// machine holds (#3420) — a closed set of five.
type ConversationStatus string

const (
	// StatusLive — the conversation is live and the agent still takes part.
	StatusLive ConversationStatus = "live"
	// StatusTrashed — a person put the conversation in the Trash; it may return.
	StatusTrashed ConversationStatus = "trashed"
	// StatusPurged — the conversation was deleted for good, with this agent in it.
	StatusPurged ConversationStatus = "purged"
	// StatusLeft — the conversation is live, but the agent no longer takes part.
	StatusLeft ConversationStatus = "left"
	// StatusUnknown — the platform cannot say: never seen, another organization's,
	// or a purge older than the platform keeps.
	StatusUnknown ConversationStatus = "unknown"
)

// ConversationStatuses are the five, in the protocol's order.
var ConversationStatuses = []ConversationStatus{StatusLive, StatusTrashed, StatusPurged, StatusLeft, StatusUnknown}

// Valid reports whether s is one of the five.
func (s ConversationStatus) Valid() bool {
	for _, known := range ConversationStatuses {
		if s == known {
			return true
		}
	}
	return false
}

// ConversationStatusMaxIDs bounds one ConversationStatuses call — the platform's
// own bound.
const ConversationStatusMaxIDs = 200

// ErrTooManyConversations is a status call over ConversationStatusMaxIDs,
// refused before anything is sent.
var ErrTooManyConversations = errors.New("at most 200 conversations may be asked about in one call")

// ConnectFacts is what a connect-ticket request carries beyond the host's
// construction-time fields (#3420).
type ConnectFacts struct {
	// Instance is the dedicated instance's facts (#3432), built from the
	// surface's InstanceFacts() and nothing else, and set only while the
	// platform's features name FeatureInstanceFacts; nil sends none.
	Instance *InstanceFacts
}

// FeatureInstanceFacts is the platform feature that says the connect ticket
// takes the instance's facts (#3432).
const FeatureInstanceFacts = "instanceFacts"

// InstanceFacts is what the companion relays of its instance (#3432) — never
// read or branched on here. Ready and NotReadyReason are the plugin's status;
// SignInState and SettingsInForce its last `instance.report`; Model and
// AdapterVersion its hello. 🔴 States, reasons and indexes only: never a path,
// an account or a token.
type InstanceFacts struct {
	Ready          *bool
	NotReadyReason string
	SignInState    string
	// SettingsInForce is the report's object as the plugin sent it, already
	// checked against the local wire's schema; nil when it sent none.
	SettingsInForce json.RawMessage
	Model           string
	AdapterVersion  string
	// Models is the report's model catalog as the plugin sent it (#3605),
	// already checked against the local wire's schema; nil when it sent none.
	// 🔴 Relayed, never read: the companion learns nothing about models.
	Models json.RawMessage
	// CatalogRefresh is the report's `{answered}` as the plugin sent it
	// (#3606), nil when it sent none. 🔴 Relayed, never read.
	CatalogRefresh json.RawMessage
}

// Equal reports whether two facts say the same thing — what decides that a
// report changed nothing (#3432).
func (f *InstanceFacts) Equal(other *InstanceFacts) bool {
	if f == nil || other == nil {
		return f == nil && other == nil
	}
	sameReady := (f.Ready == nil && other.Ready == nil) ||
		(f.Ready != nil && other.Ready != nil && *f.Ready == *other.Ready)
	return sameReady && f.NotReadyReason == other.NotReadyReason && f.SignInState == other.SignInState &&
		bytes.Equal(f.SettingsInForce, other.SettingsInForce) && f.Model == other.Model &&
		f.AdapterVersion == other.AdapterVersion && bytes.Equal(f.Models, other.Models) &&
		bytes.Equal(f.CatalogRefresh, other.CatalogRefresh)
}

// ClassifiedError is a host failure with decision 32's two halves: a class for
// the machine and an instruction the agent relays to the person. A host
// returns one wherever it can say more than "it failed", and the request
// machine relays both instead of flattening them into a generic error.
type ClassifiedError interface {
	error
	ErrorClass() string
	ErrorInstruction() string
}

// ClassRequestClosed is the platform's class for a request that is already
// over: posting to it again is pointless, and closing it again is harmless.
const ClassRequestClosed = "request_closed"

// Question is what a harness's question offers (#2232) — the choices the
// question card shows, and whether several may be picked. The id is the
// harness's own, and the person's answer names it.
type Question struct {
	ID          string
	Choices     []string
	MultiSelect bool
}

// PostExtras is what a post may carry beside its text.
type PostExtras struct {
	// Question makes the post the harness ASKING the person (#2232).
	Question *Question
	// Citations are the `callUrn`s of the agent's own tool calls the answer
	// rests on (#2349).
	Citations []string
	// Activity is what the agent did with its harness's own tools, by name.
	Activity []Activity
	// Attachments are files uploaded on the same request, which the post
	// carries by reference (#2673).
	Attachments []Attachment
}

// Activity is one harness-tool use a post reports: a name and a summary, never
// arguments or a result.
type Activity struct {
	Tool    string
	Summary string
}

// Tool is one tool the agent may call in a conversation (#2349). Parameters is
// the tool's JSON Schema as the platform wrote it; Permission is `allow` or
// `ask`.
type Tool struct {
	Name        string
	Description string
	Parameters  json.RawMessage
	Permission  string
}

// ToolResult is a tool call's answer: the result as the platform returned it
// (an actionable refusal is a result, never an error), and the call's ledger
// URN when it ran — empty when it did not.
type ToolResult struct {
	CallURN string
	Result  json.RawMessage
}

// MemoryOp is one of the agent's four memory operations (#2385).
type MemoryOp string

// The memory operations, as the platform's routes name them.
const (
	MemoryRecall   MemoryOp = "recall"
	MemoryRemember MemoryOp = "remember"
	MemoryForget   MemoryOp = "forget"
	MemoryUnfold   MemoryOp = "unfold"
)

// MemoryOps are the four, in the order the platform documents them.
var MemoryOps = []MemoryOp{MemoryRecall, MemoryRemember, MemoryForget, MemoryUnfold}

// ErrUnknownRequest is a tool call naming a request this companion was never
// rung for: refused before anything is sent (#2349).
var ErrUnknownRequest = errors.New("no ring was received for this request")

// ApprovalKindHarnessCommand is the one approval kind (#3416): a harness's own
// command, to run outside its sandbox.
const ApprovalKindHarnessCommand = "harness_command"

// The states an approval's open, read and claim answer (#3416) — the protocol's
// words, relayed verbatim.
const (
	ApprovalOpened      = "opened"
	ApprovalAlreadyOpen = "already_open"
	ApprovalRefused     = "refused"
	ApprovalUsable      = "usable"
	ApprovalGranted     = "granted"
	ApprovalPending     = "pending"
	ApprovalConsumed    = "consumed"
	ApprovalExpired     = "expired"
	ApprovalDenied      = "denied"
	ApprovalNotFound    = "not_found"
)

// ApprovalOpen is an open's answer (#3416), mirroring the protocol's
// approval-open-response: State is opened, already_open or refused.
// ApprovalID is set for opened and already_open; SameAction only means
// something for already_open; Class only for refused. Instruction is always
// the sentence the agent relays.
type ApprovalOpen struct {
	State       string
	ApprovalID  string
	SameAction  bool
	Class       string
	Instruction string
}

// ApprovalVerdict is a read's or a claim's answer (#3416), mirroring the
// protocol's approval-read-response and approval-claim-response: Action is set
// only for usable and granted; Class and Instruction only for refused. 🔴
// Action is tenant content: never logged.
type ApprovalVerdict struct {
	State       string
	Action      string
	Class       string
	Instruction string
}
