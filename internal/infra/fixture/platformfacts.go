package fixture

import (
	"context"
	"errors"
	"slices"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
)

// errStatusesRefused is the fixture's "no answer" to a status call (#3420): what
// the gateway host returns for any failure — an error, never a status.
var errStatusesRefused = errors.New("fixture: the conversation statuses were not answered")

// ConnectRecord is one doorbell opening (#3420): the connect facts set at that
// moment, and the organization the connection's ticket answered.
type ConnectRecord struct {
	Facts          contracts.ConnectFacts
	OrganizationID string
}

// factsState is what the stand-in platform says about where the agent stands.
// It is held under the host's mutex.
type factsState struct {
	// current is the organization the NEXT connect or conversation ticket
	// answers; answered is the one the newest ticket did.
	current, answered string
	features          []string
	connectFacts      contracts.ConnectFacts
	connects          []ConnectRecord
	// lastInstance is the instance's facts as last set, and reports every
	// change of them logged (#3432).
	lastInstance   *contracts.InstanceFacts
	reports        []InstanceReport
	statuses       map[string]contracts.ConversationStatus
	refuseStatuses bool
}

func newFactsState(script *Script) factsState {
	features := slices.Clone(script.PlatformFeatures)
	if features == nil {
		features = []string{}
	}
	return factsState{
		current: script.OrganizationID, features: features,
		statuses: map[string]contracts.ConversationStatus{},
	}
}

// answerTicket is a ticket the stand-in answers: it names the current
// organization, which Organization then reports. Called with h.mu held.
func (h *Host) answerTicket() string {
	if h.platform.current != "" {
		h.platform.answered = h.platform.current
	}
	return h.platform.current
}

// conversationTicket plays a conversation-ticket answer: a stand-in host has no
// tickets, so every conversation read is one (#3420).
func (h *Host) conversationTicket() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.answerTicket()
}

// ChangeOrganization makes the next connect-ticket and conversation-ticket
// answers carry id; Organization reports it once one has.
func (h *Host) ChangeOrganization(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.platform.current = id
}

// Organization is the organization the newest ticket answered.
func (h *Host) Organization() (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.platform.answered, h.platform.answered != ""
}

// SetConnectFacts sets what the next doorbell opening records, and logs one
// `instance report` line when the instance's facts differ from the last it
// logged (#3432).
func (h *Host) SetConnectFacts(facts contracts.ConnectFacts) {
	h.mu.Lock()
	h.platform.connectFacts = facts
	changed := !facts.Instance.Equal(h.platform.lastInstance)
	h.platform.lastInstance = cloneInstance(facts.Instance)
	var report *InstanceReport
	if changed && facts.Instance != nil {
		parsed := instanceReportOf(facts.Instance)
		h.platform.reports = append(h.platform.reports, parsed)
		report = &parsed
	}
	logger := h.logger
	h.mu.Unlock()
	if report != nil && logger != nil {
		logger.Info("instance report", report.logAttrs()...)
	}
}

// Connects is every doorbell opening, in order.
func (h *Host) Connects() []ConnectRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.platform.connects)
}

// SetPlatformFeatures sets what PlatformFeatures answers.
func (h *Host) SetPlatformFeatures(features []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.platform.features = slices.Clone(features)
	if h.platform.features == nil {
		h.platform.features = []string{}
	}
}

// PlatformFeatures answers the script's list from the start — empty when it
// names none — and what SetPlatformFeatures set after.
func (h *Host) PlatformFeatures() ([]string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.platform.features), true
}

// SetConversationStatus sets one conversation's status; an unset id is unknown.
func (h *Host) SetConversationStatus(conversationID string, status contracts.ConversationStatus) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.platform.statuses[conversationID] = status
}

// RefuseStatuses makes every status call answer "no answer" while on.
func (h *Host) RefuseStatuses(on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.platform.refuseStatuses = on
}

// ConversationStatuses answers what was set, unknown for the rest.
func (h *Host) ConversationStatuses(_ context.Context, conversationIDs []string) (map[string]contracts.ConversationStatus, error) {
	if len(conversationIDs) > contracts.ConversationStatusMaxIDs {
		return nil, contracts.ErrTooManyConversations
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.platform.refuseStatuses {
		return nil, errStatusesRefused
	}
	out := make(map[string]contracts.ConversationStatus, len(conversationIDs))
	for _, id := range conversationIDs {
		status, ok := h.platform.statuses[id]
		if !ok {
			status = contracts.StatusUnknown
		}
		out[id] = status
	}
	return out, nil
}
