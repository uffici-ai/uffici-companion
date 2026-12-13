package approvalsim

import (
	"crypto/rand"
	"fmt"
	"sync"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
)

// The states a row moves through. `approved` is a person's allow_once that no
// claim has spent yet; every other is the protocol's word.
const (
	statePending  = contracts.ApprovalPending
	stateApproved = "approved"
	stateDenied   = contracts.ApprovalDenied
	stateExpired  = contracts.ApprovalExpired
	stateConsumed = contracts.ApprovalConsumed
)

// Row is one approval as a stand-in holds it. 🔴 Action is tenant content in
// the real system; a stand-in keeps it to answer a read and a claim, and logs
// none of it.
type Row struct {
	ID             string
	ConversationID string
	Action         string
	// State is pending, approved, denied, expired or consumed.
	State string
}

// Book is the stand-ins' approval table: one pending approval per
// conversation, a grant claimed exactly once. Safe for concurrent use.
type Book struct {
	mu         sync.Mutex
	rows       map[string]*Row
	order      []string
	refuseNext string
}

// NewBook returns an empty table.
func NewBook() *Book { return &Book{rows: map[string]*Row{}} }

// Open answers an open in a conversation, by the platform's order: a scripted
// refusal, the action's form, a pending approval already there (the same
// action, or another), and only then a new row.
func (b *Book) Open(conversationID, kind, action string) contracts.ApprovalOpen {
	b.mu.Lock()
	defer b.mu.Unlock()
	if class := b.refuseNext; class != "" {
		b.refuseNext = ""
		return refused(class)
	}
	if kind != contracts.ApprovalKindHarnessCommand {
		return refused(ClassInvalidAction)
	}
	if class := FormRefusal(action); class != "" {
		return refused(class)
	}
	for _, id := range b.order {
		row := b.rows[id]
		if row.ConversationID != conversationID || row.State != statePending {
			continue
		}
		if row.Action == action {
			return contracts.ApprovalOpen{
				State: contracts.ApprovalAlreadyOpen, ApprovalID: row.ID, SameAction: true, Instruction: NeedsApproval,
			}
		}
		return contracts.ApprovalOpen{State: contracts.ApprovalAlreadyOpen, ApprovalID: row.ID, Instruction: Busy}
	}
	row := &Row{ID: newUUID(), ConversationID: conversationID, Action: action, State: statePending}
	b.rows[row.ID] = row
	b.order = append(b.order, row.ID)
	return contracts.ApprovalOpen{State: contracts.ApprovalOpened, ApprovalID: row.ID, Instruction: NeedsApproval}
}

func refused(class string) contracts.ApprovalOpen {
	return contracts.ApprovalOpen{State: contracts.ApprovalRefused, Class: class, Instruction: Refusals[class]}
}

// Verdict reads (claim false) or claims (claim true) an approval asked in this
// conversation. Another conversation's, or one never opened, is not_found. A
// claim of an approved row answers its action ONCE and spends it.
func (b *Book) Verdict(conversationID, approvalID string, claim bool) contracts.ApprovalVerdict {
	b.mu.Lock()
	defer b.mu.Unlock()
	row, ok := b.rows[approvalID]
	if !ok || row.ConversationID != conversationID {
		return contracts.ApprovalVerdict{State: contracts.ApprovalNotFound}
	}
	if row.State != stateApproved {
		return contracts.ApprovalVerdict{State: row.State}
	}
	if !claim {
		return contracts.ApprovalVerdict{State: contracts.ApprovalUsable, Action: row.Action}
	}
	row.State = stateConsumed
	return contracts.ApprovalVerdict{State: contracts.ApprovalGranted, Action: row.Action}
}

// Answer records a person's verdict on a pending approval: allow_once or
// deny_once. It returns the row as it now stands.
func (b *Book) Answer(approvalID, verdict string) (Row, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	row, err := b.pendingLocked(approvalID)
	if err != nil {
		return Row{}, err
	}
	switch verdict {
	case VerdictAllowOnce:
		row.State = stateApproved
	case VerdictDenyOnce:
		row.State = stateDenied
	default:
		return Row{}, fmt.Errorf("approvalsim: %q is not a verdict; allow_once or deny_once", verdict)
	}
	return *row, nil
}

// Expire ends a pending approval nobody decided.
func (b *Book) Expire(approvalID string) (Row, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	row, err := b.pendingLocked(approvalID)
	if err != nil {
		return Row{}, err
	}
	row.State = stateExpired
	return *row, nil
}

func (b *Book) pendingLocked(approvalID string) (*Row, error) {
	row, ok := b.rows[approvalID]
	if !ok {
		return nil, fmt.Errorf("approvalsim: no approval %s was opened", approvalID)
	}
	if row.State != statePending {
		return nil, fmt.Errorf("approvalsim: approval %s is %s, not pending", approvalID, row.State)
	}
	return row, nil
}

// RefuseNext makes the next open answer refused with class and its sentence.
func (b *Book) RefuseNext(class string) error {
	if Refusals[class] == "" {
		return fmt.Errorf("approvalsim: %q is not a refusal class", class)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refuseNext = class
	return nil
}

// Opened is every approval opened, oldest first, as each now stands.
func (b *Book) Opened() []Row {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Row, 0, len(b.order))
	for _, id := range b.order {
		out = append(out, *b.rows[id])
	}
	return out
}

// newUUID is a random version-4 UUID: the protocol's approvalId shape.
func newUUID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
}
