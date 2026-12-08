package gatewaytest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/protocol"
)

// SetOrganization makes every later connect-ticket and conversation-ticket
// answer name id (#3420); empty names none, as a gateway older than the field.
func (d *Double) SetOrganization(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.organizationID = id
}

// SetPlatformFeatures sets the list every later hello and conversation-ticket
// answer carries (#3420); nil carries none, as an older gateway.
func (d *Double) SetPlatformFeatures(features []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.platformFeatures = slices.Clone(features)
}

// SetConversationStatus sets what the status route answers for one
// conversation; an unset one answers `unknown`.
func (d *Double) SetConversationStatus(conversationID, status string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.statuses[conversationID] = status
}

// mintReconcile serves `POST /v1/tickets/reconcile`: the agent key, a reusable
// ticket for the status route alone.
func (d *Double) mintReconcile(w http.ResponseWriter, r *http.Request) {
	if answer, ok := d.next("reconcile-ticket"); ok {
		writeInjected(w, answer)
		return
	}
	if bearer(r) != Key {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if err := protocol.Validate("reconcile-ticket-request", readBody(r)); err != nil {
		d.refuse("reconcile-ticket: " + err.Error())
		fail(w, http.StatusBadRequest, "invalid_request")
		return
	}
	d.mu.Lock()
	d.ticketSeq++
	d.mints["reconcile"]++
	token := fmt.Sprintf("reconcile-ticket-%d", d.ticketSeq)
	d.reconcileTickets[token] = true
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(protocol.TicketResponse{Ticket: token, ExpiresAt: time.Now().Add(300 * time.Second).UTC()})
}

// reconcileStatus serves `POST /v1/reconcile/conversations/status`: only a
// reconcile ticket opens it, as the gateway verifies each route's audience.
func (d *Double) reconcileStatus(w http.ResponseWriter, r *http.Request) {
	if answer, ok := d.next("reconcile-status"); ok {
		writeInjected(w, answer)
		return
	}
	token := bearer(r)
	d.mu.Lock()
	reconcile := d.reconcileTickets[token]
	_, conversation := d.convTickets[token]
	other := conversation || d.connectTicket[token] || d.logsTickets[token]
	d.mu.Unlock()
	if !reconcile {
		if other {
			fail(w, http.StatusUnauthorized, "ticket_audience")
			return
		}
		fail(w, http.StatusUnauthorized, "ticket_invalid")
		return
	}
	raw := readBody(r)
	if err := protocol.Validate("conversation-status-request", raw); err != nil {
		d.refuse("reconcile-status: " + err.Error())
		fail(w, http.StatusBadRequest, "invalid_request")
		return
	}
	var body protocol.ConversationStatusRequest
	_ = json.Unmarshal(raw, &body)
	d.mu.Lock()
	answer := protocol.ConversationStatusResponse{Statuses: map[string]string{}}
	for _, id := range body.ConversationIDs {
		status, ok := d.statuses[id]
		if !ok {
			status = "unknown"
		}
		answer.Statuses[id] = status
	}
	d.mu.Unlock()
	out := mustJSON(answer)
	if err := protocol.Validate("conversation-status-response", out); err != nil {
		d.refuse("reconcile-status answer: " + err.Error())
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)
}
