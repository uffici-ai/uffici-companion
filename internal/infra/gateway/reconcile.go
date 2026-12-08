package gateway

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/protocol"
)

// reconcileTicket returns the live reconcile ticket (#3420), minting one with
// the agent key when there is none or the cached one is within a minute of
// expiring. One ticket serves every status call for its life.
func (c *client) reconcileTicket(ctx context.Context) (string, error) {
	c.mu.Lock()
	cached := c.reconcile
	c.mu.Unlock()
	if cached.token != "" && c.now().Before(cached.expiresAt.Add(-ticketRenewBefore)) {
		return cached.token, nil
	}
	var answer protocol.TicketResponse
	err := c.call(ctx, http.MethodPost, "/v1/tickets/reconcile", nil, c.key,
		protocol.ReconcileTicketRequest{InstanceID: c.instanceID}, &answer)
	if err != nil {
		return "", err
	}
	if answer.Ticket == "" {
		return "", localError(ClassPlatformError, http.StatusOK)
	}
	c.mu.Lock()
	c.reconcile = conversationTicket{token: answer.Ticket, expiresAt: answer.ExpiresAt}
	c.mu.Unlock()
	return answer.Ticket, nil
}

func (c *client) forgetReconcile() {
	c.mu.Lock()
	c.reconcile = conversationTicket{}
	c.mu.Unlock()
}

// ConversationStatuses asks the platform which of these conversations are live,
// in the Trash, purged, left or unknown for this agent (#3420), under the
// reconcile ticket (`POST /v1/reconcile/conversations/status`).
//
// 🔴 Every failure is a returned error, never a status — a refused ticket is
// re-minted once, and nothing else is retried: the caller asks again on its own
// schedule. An answer naming a status outside the five is this build failing
// to read the platform, an error too. An id the answer leaves out is `unknown`.
// The ticket never reaches a log line: a line carries the count.
func (h *Host) ConversationStatuses(ctx context.Context, conversationIDs []string) (map[string]contracts.ConversationStatus, error) {
	if len(conversationIDs) > contracts.ConversationStatusMaxIDs {
		return nil, contracts.ErrTooManyConversations
	}
	out := make(map[string]contracts.ConversationStatus, len(conversationIDs))
	if len(conversationIDs) == 0 {
		return out, nil
	}
	unanswered := func(err error) (map[string]contracts.ConversationStatus, error) {
		h.log.Info("the conversation statuses were not answered",
			slog.Int("count", len(conversationIDs)), slog.String("errorClass", classOf(err)))
		return nil, err
	}
	body := protocol.ConversationStatusRequest{ConversationIDs: append([]string(nil), conversationIDs...)}
	var answer protocol.ConversationStatusResponse
	remint := true
	for {
		ticket, err := h.api.reconcileTicket(ctx)
		if err == nil {
			err = h.api.call(ctx, http.MethodPost, "/v1/reconcile/conversations/status", nil, ticket, body, &answer)
		}
		if err != nil && ticketRefusals[classOf(err)] && remint {
			remint = false
			h.api.forgetReconcile()
			continue
		}
		if err != nil {
			return unanswered(err)
		}
		break
	}
	if answer.Statuses == nil {
		return unanswered(localError(ClassPlatformError, http.StatusOK))
	}
	for _, id := range conversationIDs {
		out[id] = contracts.StatusUnknown
	}
	for id, raw := range answer.Statuses {
		if _, asked := out[id]; !asked {
			continue
		}
		status := contracts.ConversationStatus(raw)
		if !status.Valid() {
			return unanswered(localError(ClassPlatformError, http.StatusOK))
		}
		out[id] = status
	}
	h.log.Info("the conversation statuses were answered", slog.Int("count", len(out)))
	return out, nil
}
