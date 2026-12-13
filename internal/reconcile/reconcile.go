// Package reconcile serves the machine's housekeeping on the local wire (#3427):
// the `conversations.status` and `files.remove_folder` call ops.
//
// 🔴 The platform decides; the companion checks. `conversations.status` relays
// Uffici's answer unread, so a plugin learns which of its conversations were
// deleted for good (`purged`) or are no longer the agent's (`left`).
// `files.remove_folder` never acts on the plugin's word: it refuses an id that is
// not a canonical lower-case UUID, refuses while the companion holds an open
// request for that conversation, and asks Uffici ITSELF for that one id —
// removing `<workspace>/conversations/<id>/`, and nothing else, only on `purged`
// or `left`. `unknown` never removes anything.
//
// 🔴 Ids and closed words only in a log line: never a path, a folder's content or a
// conversation's title.
package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/surface"
	"github.com/uffici-ai/uffici-companion/internal/wire"
)

// The closed reasons a `files.remove_folder` that removed nothing carries.
const (
	ReasonInvalidID     = "invalid_id"
	ReasonRequestOpen   = "request_open"
	ReasonNotRemovable  = "not_removable"
	ReasonUnavailable   = "unavailable"
	statusesUnavailable = "Uffici could not say which of these conversations are still yours, so nothing was removed; try again later."
)

// canonicalID is the one shape a conversation's folder takes: a canonical
// lower-case UUID. Never `.`, `..`, empty, upper case or a separator.
var canonicalID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Host is the part of the agents host this package needs.
type Host interface {
	ConversationStatuses(ctx context.Context, conversationIDs []string) (map[string]contracts.ConversationStatus, error)
}

// Folders removes one conversation's folder (the transfer engine): nil when it is
// gone, already gone included.
type Folders interface {
	RemoveConversationFolder(conversationID string) error
}

// Handler serves the two ops.
type Handler struct {
	Host Host
	// Folders is the workspace's conversation folders; nil serves neither op, so the
	// hello announces no `reconcile`.
	Folders Folders
	// NotOwn reports whether an error from Folders is a folder that is not a
	// directory of its own (a link, a file).
	NotOwn func(error) bool
	// Open reports whether the companion holds an open request for a conversation.
	Open func(conversationID string) bool
	// Logger receives one line per op: ids, a status and a closed reason. Nil discards.
	Logger *slog.Logger
}

// Handlers maps both ops to their CallHandlers, or none: `reconcile` is announced
// only when both are served.
func (h *Handler) Handlers() map[string]surface.CallHandler {
	if h == nil || h.Folders == nil || h.Host == nil || h.Open == nil {
		return nil
	}
	return map[string]surface.CallHandler{
		wire.OpConversationsStatus: h.statuses,
		wire.OpFilesRemoveFolder:   h.removeFolder,
	}
}

func (h *Handler) log() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.New(slog.DiscardHandler)
}

type statusRequest struct {
	ConversationIDs []string `json:"conversationIds"`
}

type statusResult struct {
	Statuses map[string]contracts.ConversationStatus `json:"statuses"`
}

// statuses is `conversations.status`: Uffici's answer, unread. Any failure is the
// op's error, which the plugin reads as `unknown` for every id.
func (h *Handler) statuses(ctx context.Context, payload json.RawMessage) (json.RawMessage, error) {
	if err := wire.ValidateOpPayload(wire.OpConversationsStatus, wire.OpRequest, payload); err != nil {
		return nil, &surface.CallFailure{Class: wire.ClassMalformedPayload}
	}
	var request statusRequest
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, &surface.CallFailure{Class: wire.ClassMalformedPayload}
	}
	answer, err := h.Host.ConversationStatuses(ctx, request.ConversationIDs)
	if err != nil {
		h.log().Warn("reconcile statuses unavailable",
			slog.String("event", "reconcile.statuses_unavailable"), slog.Int("asked", len(request.ConversationIDs)))
		return nil, &surface.CallFailure{Class: wire.ClassUpstreamFailed, Instruction: statusesUnavailable}
	}
	// Only the ids asked, each one of the five: an extra or an unknown word is dropped
	// and the id reads `unknown`.
	out := make(map[string]contracts.ConversationStatus, len(request.ConversationIDs))
	for _, id := range request.ConversationIDs {
		status, ok := answer[id]
		if !ok || !status.Valid() {
			status = contracts.StatusUnknown
		}
		out[id] = status
	}
	encoded, err := json.Marshal(statusResult{Statuses: out})
	if err != nil || wire.ValidateOpPayload(wire.OpConversationsStatus, wire.OpResult, encoded) != nil {
		return nil, &surface.CallFailure{Class: wire.ClassUpstreamFailed, Instruction: statusesUnavailable}
	}
	h.log().Info("reconcile statuses answered", slog.Int("asked", len(request.ConversationIDs)))
	return encoded, nil
}

type removeRequest struct {
	ConversationID string `json:"conversationId"`
}

type removeResult struct {
	Removed bool   `json:"removed"`
	Reason  string `json:"reason,omitempty"`
}

// removeFolder is `files.remove_folder`. 🔴 Uffici's own answer for that one id
// decides; the plugin's word never does.
//
// The open-request check runs before Uffici is asked and again after it, but
// not under the request manager's lock: a ring that arrives between the second
// check and the removal can have its prefetch write into a folder that is
// being removed. That residual is accepted rather than closed with a lock. The
// conversation is already purged or left on Uffici's side, so such a ring is
// one Uffici should not send, and if it does, the brief downloads its files
// again into a fresh folder.
func (h *Handler) removeFolder(ctx context.Context, payload json.RawMessage) (json.RawMessage, error) {
	if err := wire.ValidateOpPayload(wire.OpFilesRemoveFolder, wire.OpRequest, payload); err != nil {
		return nil, &surface.CallFailure{Class: wire.ClassMalformedPayload}
	}
	var request removeRequest
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, &surface.CallFailure{Class: wire.ClassMalformedPayload}
	}
	id := request.ConversationID
	if !canonicalID.MatchString(id) {
		// Never the refused text: it is the plugin's, possibly a path.
		return h.removal("", "", false, ReasonInvalidID)
	}
	if h.Open(id) {
		return h.removal(id, "", false, ReasonRequestOpen)
	}
	answer, err := h.Host.ConversationStatuses(ctx, []string{id})
	if err != nil {
		return h.removal(id, "", false, ReasonUnavailable)
	}
	status := answer[id]
	if status != contracts.StatusPurged && status != contracts.StatusLeft {
		if !status.Valid() {
			status = contracts.StatusUnknown
		}
		return h.removal(id, status, false, ReasonNotRemovable)
	}
	// A request may have opened while Uffici was asked.
	if h.Open(id) {
		return h.removal(id, status, false, ReasonRequestOpen)
	}
	if err := h.Folders.RemoveConversationFolder(id); err != nil {
		if h.NotOwn != nil && h.NotOwn(err) {
			return h.removal(id, status, false, ReasonNotRemovable)
		}
		return h.removal(id, status, false, ReasonUnavailable)
	}
	return h.removal(id, status, true, "")
}

func (h *Handler) removal(id string, status contracts.ConversationStatus, removed bool, reason string) (json.RawMessage, error) {
	encoded, err := json.Marshal(removeResult{Removed: removed, Reason: reason})
	if err != nil {
		return nil, &surface.CallFailure{Class: wire.ClassUpstreamFailed}
	}
	attrs := []any{
		slog.String("event", "reconcile.folder"), slog.String("conversation", id),
		slog.String("status", string(status)), slog.Bool("removed", removed),
	}
	if reason != "" {
		attrs = append(attrs, slog.String("reason", reason))
	}
	h.log().Info("reconcile folder", attrs...)
	return encoded, nil
}

// IsNotOwn is the transfer engine's "not a directory of its own", for NotOwn.
func IsNotOwn(target error) func(error) bool {
	return func(err error) bool { return errors.Is(err, target) }
}
