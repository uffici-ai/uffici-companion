// Package fixture is a scripted AgentsHost: the platform, played from a file.
//
// 🔴 It exists so the local surface and the request state machine can be built
// and PROVEN before a real gateway exists — and so wave 1b's real host slots in
// behind the same interface without the surface changing a line. The script
// format is deliberately the one the smoke's fixture plugin will also play, so
// there is one scripted-host format in the product rather than two that drift.
//
// The fixture is a platform stand-in, not a convenience: it holds a transcript
// store with monotonic cursors and reads the delta OUT of it, from the
// conversation's committed offset to the through cursor. Nothing is canned. A
// canned delta would make the one piece of logic worth testing — which entries
// a brief carries, and when the offset moves — untestable.
package fixture

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/approvalsim"
	"github.com/uffici-ai/uffici-companion/internal/schemas"

	contract "github.com/uffici-ai/uffici-companion/fixture"
)

// ScriptVersion is the only script version this build plays.
const ScriptVersion = 1

// Script is a whole scripted run.
type Script struct {
	V             int                      `json:"v"`
	Conversations map[string]*Conversation `json:"conversations"`
	Steps         []Step                   `json:"steps"`
	Assert        Assertions               `json:"assert"`
	// Logs is what the host answers a logs ticket with; nil is the platform's
	// default (on, harness at warn).
	Logs *ScriptLogs `json:"logs,omitempty"`
	// Tools is the AGENT's tool catalog (#2349), served as written for every
	// conversation — on the platform the catalog is the agent's, the same in
	// each conversation it works in. Nil lists none.
	Tools []ScriptTool `json:"tools,omitempty"`
	// Results is each tool's scripted answer, by tool name, served verbatim to
	// every call in any conversation; a listed tool with none answers
	// `{"ok":true}` and a null `callUrn`.
	Results map[string]ScriptResult `json:"results,omitempty"`
	// Memory scripts the agent's memory (#2385); nil is a working memory.
	Memory *ScriptMemory `json:"memory,omitempty"`
	// OrganizationID is the organization the connect and conversation tickets
	// answer (#3420); empty is not known.
	OrganizationID string `json:"organizationId,omitempty"`
	// PlatformFeatures is the platform's feature list PlatformFeatures answers
	// from the start (#3420); nil is the empty list.
	PlatformFeatures []string `json:"platformFeatures,omitempty"`
	// AgentID is the stand-in agent's id, stamped on its harness settings
	// blocks (#3433); empty is DefaultAgentID.
	AgentID string `json:"agentId,omitempty"`
}

// DefaultAgentID is the stand-in agent's id when the script names none.
const DefaultAgentID = "5c4b3a29-1807-4f6e-9d5c-4b3a29180716"

// ScriptMemory scripts the agent's memory (#2385).
type ScriptMemory struct {
	// Unavailable answers every memory op `platform_unavailable` — knowledge-api down.
	Unavailable bool `json:"unavailable"`
	// UnavailableIn names the conversations whose memory ops answer
	// `platform_unavailable`, so one run can show memory working in one
	// conversation and an outage in another.
	UnavailableIn []string `json:"unavailableIn,omitempty"`
	// Brain is the agent's brain memories (#4165): answered, level `brain`, on
	// every recall that asks for the brain, whatever its query; the companion
	// asks only for a plugin that declared `brainRecall`.
	Brain []string `json:"brain,omitempty"`
}

// ScriptLogs scripts the logs ticket's answer (#2267).
type ScriptLogs struct {
	// HarnessLevel is the portal's harness floor the host reports.
	HarnessLevel string `json:"harnessLevel"`
}

// Conversation is one named conversation's store.
type Conversation struct {
	// ID is the conversation id the wire carries.
	ID string `json:"id"`
	// Offset is the companion's agent's COMMITTED position: the exclusive lower
	// bound of the next delta.
	//
	// 🔴 It advances only when a request closes as answered or empty
	// (decision 40). Cancelled, superseded, expired and errored leave it, so the
	// next brief covers the union — entries nobody answered stay in range.
	Offset string `json:"offset"`
	// Entries is the transcript, in cursor order. Already bounded: the platform
	// bounds, the fixture serves.
	Entries []ScriptEntry `json:"entries"`
	// Context is what this conversation's delta read carries (#2331), served as
	// written — the platform composes it, the fixture only serves it. Nil reads
	// as an older gateway's answer, with no context at all.
	Context *ScriptContext `json:"context,omitempty"`
}

// ScriptResult is one tool's scripted answer. 🔴 CallURN is the script's DATA,
// never built by the host: a call URN is an opaque string the companion
// relays. Absent answers null — a call that did not run.
type ScriptResult struct {
	CallURN string          `json:"callUrn,omitempty"`
	Result  json.RawMessage `json:"result"`
}

// ScriptTool is one tool as the platform lists it.
type ScriptTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Permission  string          `json:"permission"`
}

// ScriptContext is the platform's composed context, as a script writes it.
type ScriptContext struct {
	Blocks  []ScriptContextBlock   `json:"blocks"`
	Tokens  int                    `json:"tokens"`
	Bounded bool                   `json:"bounded"`
	Missing []ScriptContextMissing `json:"missing,omitempty"`
}

// ScriptContextBlock is one composed level; depth is absent on identity.
type ScriptContextBlock struct {
	Name   string `json:"name"`
	Scope  string `json:"scope"`
	Depth  *int   `json:"depth,omitempty"`
	Tokens int    `json:"tokens"`
	Text   string `json:"text"`
}

// ScriptContextMissing is a part the platform could not get, with the
// sentence the agent relays.
type ScriptContextMissing struct {
	Part        string `json:"part"`
	Class       string `json:"class"`
	Instruction string `json:"instruction"`
}

// ScriptEntry is one transcript entry as the script writes it.
type ScriptEntry struct {
	ID          string             `json:"id"`
	Cursor      string             `json:"cursor"`
	At          string             `json:"at"`
	Author      ScriptAuthor       `json:"author"`
	Kind        string             `json:"kind"`
	Text        string             `json:"text"`
	Attachments []ScriptAttachment `json:"attachments,omitempty"`
}

// ScriptAuthor is who wrote a scripted entry.
type ScriptAuthor struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Label  string `json:"label"`
	Handle string `json:"handle,omitempty"`
	Self   bool   `json:"self"`
}

// ScriptAttachment is a file an entry carries, by reference.
type ScriptAttachment struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Ref  string `json:"ref"`
	// ContentType and Data are the platform's copy of the file (#2679), served to
	// a download granted for it — never on the wire's entry. Data is base64 in the
	// script. An attachment without Data cannot be downloaded (`not_found`).
	ContentType string `json:"contentType,omitempty"`
	Data        []byte `json:"data,omitempty"`
}

// Step is one timeline entry. `Step` names which kind; the rest are that kind's
// fields, and a field belonging to another kind is simply absent.
type Step struct {
	Step string `json:"step"`

	// ring
	Conversation  string `json:"conversation,omitempty"`
	Reason        string `json:"reason,omitempty"`
	CauseEntry    string `json:"causeEntry,omitempty"`
	DeadlineMs    int    `json:"deadlineMs,omitempty"`
	ThroughCursor string `json:"throughCursor,omitempty"`
	ResetSession  bool   `json:"resetSession,omitempty"`

	// appendEntries
	Entries []ScriptEntry `json:"entries,omitempty"`

	// expectAck
	Outcome string `json:"outcome,omitempty"`
	Session string `json:"session,omitempty"`

	// expectPost
	Matcher string `json:"matcher,omitempty"`
	Value   string `json:"value,omitempty"`

	// expectOffset
	Cursor string `json:"cursor,omitempty"`

	// expectToolCall
	Name             string `json:"name,omitempty"`
	ArgumentsContain string `json:"argumentsContain,omitempty"`

	// expectMemory: the memory op (`recall`, `remember`, `forget`, `unfold`).
	Op string `json:"op,omitempty"`

	// expectPost: when set, a matching post carries exactly this many attachments,
	// each one an upload of this request that arrived intact (#2679).
	Attachments *int `json:"attachments,omitempty"`

	// expectPost (#3263): when set, a matching post's `activity` carries exactly
	// these `tool` values, in order — an empty list, none at all. ActivityForbids
	// are strings no `tool` and no `summary` of that list may contain; it needs
	// ActivityTools, so a step cannot forbid while saying nothing of the list.
	ActivityTools   *[]string `json:"activityTools,omitempty"`
	ActivityForbids []string  `json:"activityForbids,omitempty"`

	// expectUpload (#2679): `to` is the Files path it was saved at (absent: attached
	// to the reply); `contains` a string its bytes must carry.
	To       string `json:"to,omitempty"`
	Contains string `json:"contains,omitempty"`

	// interruptNextUpload (#2679): the next upload's connection drops after this
	// many bytes of a PATCH, once.
	AfterBytes int `json:"afterBytes,omitempty"`

	// setSettings (#3433): the platform relays this harness settings block —
	// stamped with the script's agent id and organization — to the companion.
	// expectInstanceReport (#3432): the settings in force carry this revision.
	Revision *int            `json:"revision,omitempty"`
	Settings json.RawMessage `json:"settings,omitempty"`

	// refreshCatalog (#3606): the id of the platform's `refresh` ask.
	RefreshID int64 `json:"refreshId,omitempty"`

	// expectInstanceReport (#3432): the key, its state, its reason when set
	// (shared with ring's `reason`), and one path-list entry by its saved index.
	Key   string            `json:"key,omitempty"`
	State string            `json:"state,omitempty"`
	Entry *EntryExpectation `json:"entry,omitempty"`

	// awaitApproval (#3416): the label the opened approval's id is bound to.
	// answerApproval / expireApproval: the label of an approval an earlier
	// awaitApproval bound; answerApproval's verdict (allow_once | deny_once).
	// refuseNextApproval: the refusal class the next open answers.
	As       string `json:"as,omitempty"`
	Approval string `json:"approval,omitempty"`
	Verdict  string `json:"verdict,omitempty"`
	Class    string `json:"class,omitempty"`

	// injectCancel
	AfterFirstPost bool `json:"afterFirstPost,omitempty"`
	AfterMs        int  `json:"afterMs,omitempty"`

	// Note is prose for the reader; the runner ignores it.
	Note string `json:"note,omitempty"`

	// timing, shared by several kinds
	WithinMs int `json:"withinMs,omitempty"`
	ForMs    int `json:"forMs,omitempty"`
	Ms       int `json:"ms,omitempty"`
}

// EntryExpectation is one path-list entry an `expectInstanceReport` names
// (#3432): its index in the SAVED list, its state, and its reason when set.
type EntryExpectation struct {
	Index  int    `json:"index"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// Assertions is the terminal tally: what must have happened by the end.
//
// 🔴 Counts, not a transcript. A run that asserted only "no expectation failed"
// would pass over a script whose steps never fired at all, which is why
// `RingsDelivered` has a floor in Validate and why `--once` refuses a script
// that delivered nothing.
type Assertions struct {
	RingsDelivered int            `json:"ringsDelivered"`
	Acks           map[string]int `json:"acks,omitempty"`
	Sessions       map[string]int `json:"sessions,omitempty"`
	OpenersSent    int            `json:"openersSent"`
	Posts          int            `json:"posts"`
	Closes         map[string]int `json:"closes,omitempty"`
	Cancels        map[string]int `json:"cancels,omitempty"`
	// ToolCalls, when present, is exactly how many tool calls reached the host
	// (#2349) — zero included, so a script can assert that none did.
	ToolCalls *int `json:"toolCalls,omitempty"`
	// ToolReruns, when present, is exactly how many of those tool calls were
	// re-runs of a recorded call (#2454) — a re-run counts in ToolCalls too.
	ToolReruns *int `json:"toolReruns,omitempty"`
	// MemoryOps is how many of each memory op reached the host, for the ops it
	// names; an op it does not name is not asserted.
	MemoryOps map[string]int `json:"memoryOps,omitempty"`
	// Uploads, Downloads and UploadsResumed, when present, are exactly how many
	// uploads were recorded, downloads served to their last byte, and uploads
	// that resumed after a dropped connection (#2679).
	Uploads        *int `json:"uploads,omitempty"`
	Downloads      *int `json:"downloads,omitempty"`
	UploadsResumed *int `json:"uploadsResumed,omitempty"`
	// 🔴 There is deliberately no `unmetExpectations`. It existed, pinned to 0
	// by the schema and read by nothing — and wiring it into the tally produced
	// a SECOND note for every miss, restating the list of misses that is already
	// the run's verdict and its exit code. A declared field nothing consults
	// reads as coverage, so it is gone from here and from the schema rather than
	// given a job it duplicates.
	// Note is prose for the reader; the runner ignores it.
	Note string `json:"note,omitempty"`
}

// Known step kinds. A script naming anything else is refused at load, not
// ignored: a typo in a step name would otherwise silently remove an assertion
// and leave the run green.
var knownSteps = map[string]bool{
	"ring": true, "appendEntries": true,
	"expectAck": true, "expectOpener": true, "expectNoOpener": true,
	"expectPost": true, "expectNoPost": true, "expectClose": true,
	"expectOffset": true, "injectCancel": true,
	"disconnectPlugin": true, "expectRedelivery": true,
	"secondConnection": true, "wait": true,
	"refuseNextQuestion": true, "restartHarness": true, "endHarnessSession": true,
	"expectToolCall": true, "expectToolRerun": true, "expectMemory": true,
	"interruptNextUpload": true, "expectUpload": true,
	"setSettings": true, "expectInstanceReport": true, "refreshCatalog": true,
	"awaitApproval": true, "answerApproval": true, "expireApproval": true, "refuseNextApproval": true,
}

var knownMatchers = map[string]bool{"nonEmpty": true, "contains": true, "matches": true, "question": true}

// Load reads and validates a script.
func Load(r io.Reader) (*Script, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("fixture: reading the script: %w", err)
	}

	// 🔴 The SCHEMA first, then Validate. The schema says what shape a script
	// has — and a Go decoder alone would not: an unknown or misspelled field
	// decodes to the zero value in silence, so `withinMs` typed `withinMS` would
	// turn every timed expectation into the default and pass. Validate then
	// checks what a schema cannot: that a ring names a conversation that exists
	// and a cause entry that is in it.
	if err := validateAgainstSchema(raw); err != nil {
		return nil, err
	}

	var script Script
	if err := json.Unmarshal(raw, &script); err != nil {
		return nil, fmt.Errorf("fixture: parsing the script: %w", err)
	}
	if err := script.Validate(); err != nil {
		return nil, err
	}
	// 🔴 The floor belongs to a script somebody WROTE, which is why it is here
	// and not in Validate: the host is also built directly from a Script in unit
	// tests that drive it without a timeline, and those legitimately assert
	// nothing about rings. `--once` refuses a run that delivered none, but that
	// verdict arrives after the script has played — an authored tally expecting
	// zero is one nobody meant, and catching it at load costs nothing
	// (defect-ledger class 1: green is the expensive failure).
	if script.Assert.RingsDelivered < 1 {
		return nil, fmt.Errorf("fixture: the script's assert block expects %d ring(s) delivered; "+
			"a run that delivers none asserts nothing, so the floor is 1", script.Assert.RingsDelivered)
	}
	return &script, nil
}

// compiledSchema is the script schema, compiled once.
var (
	schemaOnce sync.Once
	schemaDoc  *jsonschema.Schema
	schemaErr  error
)

func validateAgainstSchema(raw []byte) error {
	schemaOnce.Do(func() {
		compiler := jsonschema.NewCompiler()
		const id = "https://uffici.ai/companion/fixture/v1/script.schema.json"
		if err := schemas.AddResource(compiler, id, contract.Schema()); err != nil {
			schemaErr = fmt.Errorf("fixture: the embedded script schema did not load: %w", err)
			return
		}
		schemaDoc, schemaErr = compiler.Compile(id)
		if schemaErr != nil {
			schemaErr = fmt.Errorf("fixture: the embedded script schema did not compile: %w", schemaErr)
		}
	})
	if schemaErr != nil {
		return schemaErr
	}

	instance, err := schemas.Parse(raw)
	if err != nil {
		return fmt.Errorf("fixture: parsing the script: %w", err)
	}
	if err := schemaDoc.Validate(instance); err != nil {
		if locations := schemas.SafeLocations(err); len(locations) > 0 {
			return fmt.Errorf("fixture: the script does not match fixture/schema.json at %s",
				strings.Join(locations, ", "))
		}
		// Unreachable today — jsonschema's Validate always returns a
		// *ValidationError — and deliberately NOT `%w`: this is the one path that
		// bypasses leafLocations, and some of the library's error kinds render the
		// offending VALUE, which here is transcript text.
		return fmt.Errorf("fixture: the script does not match fixture/schema.json")
	}
	return nil
}

// Validate refuses a script this build cannot play truthfully.
//
// 🔴 Refuses rather than warns. Every check here is a way a script could run to
// completion while asserting less than its author believed — an unknown step
// name, a ring naming a conversation that does not exist, a cause entry that is
// not in the store. Each would produce a green run and a false conclusion.
func (s *Script) Validate() error {
	if s.V != ScriptVersion {
		return fmt.Errorf("fixture: script version %d, this build plays v%d", s.V, ScriptVersion)
	}
	if len(s.Conversations) == 0 {
		return fmt.Errorf("fixture: the script declares no conversations, so no ring could name one")
	}
	if len(s.Steps) == 0 {
		return fmt.Errorf("fixture: the script has no steps, so it would assert nothing and exit 0")
	}
	if s.Memory != nil {
		for _, name := range s.Memory.UnavailableIn {
			if _, ok := s.Conversations[name]; !ok {
				return fmt.Errorf("fixture: memory is unavailable in %q, which is not a conversation of this script", name)
			}
		}
	}

	// 🔴 Entries a step APPENDS count as present for every later step. Without
	// this, a script that rings on a message it just appended is refused — which
	// is the most ordinary shape there is ("a message arrives, the agent is
	// woken by it"), and the refusal would push authors towards declaring
	// everything up front and never exercising `appendEntries` at all.
	appended := map[string]map[string]bool{}
	rings := 0
	// approvals is every label an earlier awaitApproval bound (#3416).
	approvals := map[string]bool{}
	for i, step := range s.Steps {
		if !knownSteps[step.Step] {
			return fmt.Errorf("fixture: step %d names an unknown kind %q — a typo here removes an assertion silently", i, step.Step)
		}
		switch step.Step {
		case "ring":
			rings++
			conversation, ok := s.Conversations[step.Conversation]
			if !ok {
				return fmt.Errorf("fixture: step %d rings conversation %q, which the script does not declare", i, step.Conversation)
			}
			if step.Reason == "" {
				return fmt.Errorf("fixture: step %d rings with no reason", i)
			}
			if step.CauseEntry == "" {
				return fmt.Errorf("fixture: step %d rings with no cause entry", i)
			}
			if !conversation.hasEntry(step.CauseEntry) &&
				!appended[step.Conversation][step.CauseEntry] {
				return fmt.Errorf("fixture: step %d names cause entry %q, which is neither in conversation %q nor appended by an earlier step", i, step.CauseEntry, step.Conversation)
			}
		case "endHarnessSession":
			if _, ok := s.Conversations[step.Conversation]; !ok {
				return fmt.Errorf("fixture: step %d ends the harness session of conversation %q, which the script does not declare", i, step.Conversation)
			}
			if step.WithinMs <= 0 {
				return fmt.Errorf("fixture: step %d ends a harness session with no withinMs, so the driver is given no time to do it", i)
			}
		case "appendEntries":
			if _, ok := s.Conversations[step.Conversation]; !ok {
				return fmt.Errorf("fixture: step %d appends to conversation %q, which the script does not declare", i, step.Conversation)
			}
			if len(step.Entries) == 0 {
				return fmt.Errorf("fixture: step %d appends no entries", i)
			}
			if appended[step.Conversation] == nil {
				appended[step.Conversation] = map[string]bool{}
			}
			for _, entry := range step.Entries {
				appended[step.Conversation][entry.ID] = true
			}
		case "expectPost":
			if step.Matcher != "" && !knownMatchers[step.Matcher] {
				return fmt.Errorf("fixture: step %d uses matcher %q; known matchers are nonEmpty, contains, matches, question", i, step.Matcher)
			}
			if (step.Matcher == "contains" || step.Matcher == "matches") && step.Value == "" {
				return fmt.Errorf("fixture: step %d uses matcher %q with no value, which matches everything", i, step.Matcher)
			}
			if len(step.ActivityForbids) > 0 && step.ActivityTools == nil {
				return fmt.Errorf("fixture: step %d forbids strings in a post's activity without activityTools, which says nothing of the list it reads", i)
			}
			for _, forbidden := range step.ActivityForbids {
				if forbidden == "" {
					return fmt.Errorf("fixture: step %d forbids an empty string in a post's activity, which every list contains", i)
				}
			}
		case "expectMemory":
			if !knownMemoryOp(step.Op) {
				return fmt.Errorf("fixture: step %d expects memory op %q, which is not one of the four", i, step.Op)
			}
		case "interruptNextUpload":
			if step.AfterBytes <= 0 {
				return fmt.Errorf("fixture: step %d interrupts an upload after %d bytes; it must be after at least one, or nothing is resumed", i, step.AfterBytes)
			}
		case "setSettings":
			if step.Revision == nil || len(step.Settings) == 0 {
				return fmt.Errorf("fixture: step %d sets harness settings with no revision or no settings", i)
			}
		case "refreshCatalog":
			if step.RefreshID <= 0 {
				return fmt.Errorf("fixture: step %d asks for a catalog refresh with no refreshId", i)
			}
		case "expectInstanceReport":
			// 🔴 A platform that never named the feature is sent no instance, so
			// the step could never pass: refused at load, not failed at its end.
			if !slices.Contains(s.PlatformFeatures, contracts.FeatureInstanceFacts) {
				return fmt.Errorf("fixture: step %d expects an instance report, but the script's platformFeatures do not name %q, so none is ever sent", i, contracts.FeatureInstanceFacts)
			}
			if step.Key == "" || step.State == "" || step.Revision == nil || step.WithinMs <= 0 {
				return fmt.Errorf("fixture: step %d expects an instance report with no key, state, revision or withinMs", i)
			}
		case "awaitApproval", "answerApproval", "expireApproval", "refuseNextApproval":
			if err := s.validateApprovalStep(i, step, approvals); err != nil {
				return err
			}
		case "expectToolCall":
			if step.Name == "" {
				return fmt.Errorf("fixture: step %d expects a tool call with no name, which would match any call", i)
			}
		case "expectOffset":
			if _, ok := s.Conversations[step.Conversation]; !ok {
				return fmt.Errorf("fixture: step %d asserts the offset of conversation %q, which the script does not declare", i, step.Conversation)
			}
			if step.Cursor == "" {
				return fmt.Errorf("fixture: step %d asserts an empty offset", i)
			}
		}
	}

	// 🔴 The floor that makes `--once` mean something. A script with no ring
	// delivers nothing, meets every expectation vacuously and exits 0 — a green
	// run that proved the daemon can start. That is defect-ledger class 1.
	if rings == 0 {
		return fmt.Errorf("fixture: the script rings nothing, so a run could only ever prove the daemon starts")
	}

	for name, conversation := range s.Conversations {
		if conversation.ID == "" {
			return fmt.Errorf("fixture: conversation %q has no id", name)
		}
		if err := conversation.validateCursors(name); err != nil {
			return err
		}
	}
	return s.validateTools()
}

// validateTools refuses a catalog a call could not be answered from truthfully:
// a tool listed twice, or a scripted result for a tool the catalog does not list
// — which no call could ever reach, so the script would assert less than it says.
func (s *Script) validateTools() error {
	listed := make(map[string]bool, len(s.Tools))
	for _, tool := range s.Tools {
		if listed[tool.Name] {
			return fmt.Errorf("fixture: the script lists tool %q twice", tool.Name)
		}
		listed[tool.Name] = true
	}
	for tool := range s.Results {
		if !listed[tool] {
			return fmt.Errorf("fixture: the script scripts a result for %q, which its tools do not list", tool)
		}
	}
	return nil
}

func (c *Conversation) hasEntry(id string) bool {
	for _, entry := range c.Entries {
		if entry.ID == id {
			return true
		}
	}
	return false
}

// validateCursors refuses a store whose cursors are not strictly increasing.
//
// 🔴 The delta is a cursor RANGE, so unordered or duplicated cursors would make
// "everything since the offset" ambiguous — and the ambiguity would show up as
// a delta that is subtly wrong, not as an error.
func (c *Conversation) validateCursors(name string) error {
	seen := make(map[string]bool, len(c.Entries))
	previous := ""
	for i, entry := range c.Entries {
		if entry.Cursor == "" {
			return fmt.Errorf("fixture: conversation %q entry %d has no cursor", name, i)
		}
		if seen[entry.Cursor] {
			return fmt.Errorf("fixture: conversation %q repeats cursor %q", name, entry.Cursor)
		}
		if previous != "" && entry.Cursor <= previous {
			return fmt.Errorf("fixture: conversation %q has cursor %q after %q — cursors must strictly increase, or a delta range is ambiguous", name, entry.Cursor, previous)
		}
		seen[entry.Cursor] = true
		previous = entry.Cursor
	}
	return nil
}

// sortedConversationNames gives a stable order for logs and errors.
func (s *Script) sortedConversationNames() []string {
	names := make([]string, 0, len(s.Conversations))
	for name := range s.Conversations {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// parseAt reads a scripted timestamp, defaulting to the zero time.
func parseAt(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339, value)
}

// knownMemoryOp is whether op names one of the agent's four memory operations.
func knownMemoryOp(op string) bool {
	for _, known := range contracts.MemoryOps {
		if string(known) == op {
			return true
		}
	}
	return false
}

// validateApprovalStep refuses an approval step that could not act truthfully
// (#3416): a conversation the script does not declare, a label bound twice or
// never bound, a verdict or a refusal class the platform does not have.
func (s *Script) validateApprovalStep(i int, step Step, approvals map[string]bool) error {
	switch step.Step {
	case "awaitApproval":
		if _, ok := s.Conversations[step.Conversation]; !ok {
			return fmt.Errorf("fixture: step %d awaits an approval in conversation %q, which the script does not declare", i, step.Conversation)
		}
		if step.As == "" || approvals[step.As] {
			return fmt.Errorf("fixture: step %d binds an approval to %q, which is empty or already bound", i, step.As)
		}
		approvals[step.As] = true
	case "answerApproval", "expireApproval":
		if !approvals[step.Approval] {
			return fmt.Errorf("fixture: step %d names approval %q, which no earlier awaitApproval bound", i, step.Approval)
		}
		if step.Step == "answerApproval" && approvalsim.Answers[step.Verdict] == "" {
			return fmt.Errorf("fixture: step %d answers %q; a verdict is allow_once or deny_once", i, step.Verdict)
		}
	case "refuseNextApproval":
		if approvalsim.Refusals[step.Class] == "" {
			return fmt.Errorf("fixture: step %d refuses with %q, which is not one of the platform's refusal classes", i, step.Class)
		}
	}
	return nil
}
