package gatewaytest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/coder/websocket"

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

// SetHarnessSettings sets the block every later hello carries (#3433); nil
// carries none.
func (d *Double) SetHarnessSettings(block *protocol.HarnessSettings) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if block == nil {
		d.harnessSettings = nil
		return
	}
	copied := *block
	d.harnessSettings = &copied
}

// SendSettings sends a `settings` frame on the live doorbell (#3433), checked
// against the embedded protocol first: the double never sends a frame the
// gateway could not.
func (d *Double) SendSettings(block protocol.HarnessSettings) error {
	raw := mustJSON(protocol.Settings{
		Envelope: protocol.Envelope{Type: protocol.FrameSettings, V: 1}, HarnessSettings: block,
	})
	if err := protocol.Validate("settings", raw); err != nil {
		return fmt.Errorf("gatewaytest: the settings frame is outside the protocol: %w", err)
	}
	return d.SendFrame(raw)
}

// SendRefresh sends a `refresh` frame on the live doorbell (#3606), checked
// against the embedded protocol first, as SendSettings is.
func (d *Double) SendRefresh(refreshID int64) error {
	raw := mustJSON(protocol.Refresh{
		Envelope: protocol.Envelope{Type: protocol.FrameRefresh, V: 1}, RefreshID: refreshID,
	})
	if err := protocol.Validate("refresh", raw); err != nil {
		return fmt.Errorf("gatewaytest: the refresh frame is outside the protocol: %w", err)
	}
	return d.SendFrame(raw)
}

// SendFrame writes raw bytes on the live doorbell, unchecked — a gateway that
// broke its own protocol, for the companion's refusal cases.
func (d *Double) SendFrame(raw []byte) error {
	s, err := d.live()
	if err != nil {
		return err
	}
	return s.conn.Write(context.Background(), websocket.MessageText, raw)
}

// Organization is the organization later ticket answers name (#3420).
func (d *Double) Organization() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.organizationID
}
