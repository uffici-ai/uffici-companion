package reconcile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/surface"
	"github.com/uffici-ai/uffici-companion/internal/wire"
)

const (
	conversation = "0b6c2f4e-8a1d-4c3b-9e7f-2a5d6c8e1f30"
	other        = "7d2e9a41-3c5b-4f86-a1d0-9e8c7b6a5f43"
)

var errNotOwn = errors.New("not own")

// statusHost answers what was set, unknown for the rest, and counts its calls.
type statusHost struct {
	statuses map[string]contracts.ConversationStatus
	refuse   bool
	asked    [][]string
}

func (h *statusHost) ConversationStatuses(_ context.Context, ids []string) (map[string]contracts.ConversationStatus, error) {
	h.asked = append(h.asked, append([]string(nil), ids...))
	if h.refuse {
		return nil, errors.New("refused")
	}
	out := map[string]contracts.ConversationStatus{}
	for _, id := range ids {
		if status, ok := h.statuses[id]; ok {
			out[id] = status
		}
	}
	return out, nil
}

// folders records each removal; fail answers it instead.
type folders struct {
	removed []string
	fail    error
}

func (f *folders) RemoveConversationFolder(id string) error {
	if f.fail != nil {
		return f.fail
	}
	f.removed = append(f.removed, id)
	return nil
}

type rig struct {
	host    *statusHost
	folders *folders
	open    map[string]bool
	logs    *bytes.Buffer
	calls   map[string]surface.CallHandler
}

func newRig() *rig {
	r := &rig{host: &statusHost{statuses: map[string]contracts.ConversationStatus{}}, folders: &folders{}, open: map[string]bool{}, logs: &bytes.Buffer{}}
	r.calls = (&Handler{
		Host: r.host, Folders: r.folders, NotOwn: IsNotOwn(errNotOwn),
		Open:   func(id string) bool { return r.open[id] },
		Logger: slog.New(slog.NewJSONHandler(r.logs, nil)),
	}).Handlers()
	return r
}

func (r *rig) remove(t *testing.T, id string) removeResult {
	t.Helper()
	payload, _ := json.Marshal(map[string]string{"conversationId": id})
	raw, err := r.calls[wire.OpFilesRemoveFolder](context.Background(), payload)
	if err != nil {
		t.Fatalf("remove_folder %q failed: %v", id, err)
	}
	if err := wire.ValidateOpPayload(wire.OpFilesRemoveFolder, wire.OpResult, raw); err != nil {
		t.Fatalf("the result is outside the wire: %v", err)
	}
	var result removeResult
	_ = json.Unmarshal(raw, &result)
	return result
}

func TestBothOpsOrNone(t *testing.T) {
	if len(newRig().calls) != 2 {
		t.Fatal("want both ops served")
	}
	if (&Handler{Host: &statusHost{}, Open: func(string) bool { return false }}).Handlers() != nil {
		t.Fatal("no workspace must serve neither op")
	}
	var none *Handler
	if none.Handlers() != nil {
		t.Fatal("a nil handler serves nothing")
	}
}

// 🔴 The companion asks Uffici ITSELF and removes only on its own purged or left.
func TestRemoveFolderRemovesOnlyOnUfficisOwnPurgedOrLeft(t *testing.T) {
	for _, status := range []contracts.ConversationStatus{contracts.StatusPurged, contracts.StatusLeft} {
		r := newRig()
		r.host.statuses[conversation] = status
		if got := r.remove(t, conversation); !got.Removed || got.Reason != "" {
			t.Fatalf("%s: answered %+v, want removed", status, got)
		}
		if len(r.folders.removed) != 1 || r.folders.removed[0] != conversation {
			t.Fatalf("%s: removed %v, want exactly that folder", status, r.folders.removed)
		}
		if len(r.host.asked) != 1 || r.host.asked[0][0] != conversation {
			t.Fatalf("%s: the companion did not ask Uffici itself: %v", status, r.host.asked)
		}
	}
	for _, status := range []contracts.ConversationStatus{contracts.StatusLive, contracts.StatusTrashed, contracts.StatusUnknown, "archived"} {
		r := newRig()
		r.host.statuses[conversation] = status
		if got := r.remove(t, conversation); got.Removed || got.Reason != ReasonNotRemovable {
			t.Fatalf("%s: answered %+v, want not_removable", status, got)
		}
		if len(r.folders.removed) != 0 {
			t.Fatalf("%s: removed a folder", status)
		}
	}
	// An id Uffici did not answer for is unknown.
	r := newRig()
	if got := r.remove(t, conversation); got.Removed || got.Reason != ReasonNotRemovable {
		t.Fatalf("unanswered: %+v", got)
	}
	// Uffici refusing: nothing removed.
	r = newRig()
	r.host.statuses[conversation] = contracts.StatusPurged
	r.host.refuse = true
	if got := r.remove(t, conversation); got.Removed || got.Reason != ReasonUnavailable || len(r.folders.removed) != 0 {
		t.Fatalf("refused statuses: %+v, removed %v", got, r.folders.removed)
	}
}

func TestRemoveFolderRefusesAnIdThatIsNotACanonicalUUID(t *testing.T) {
	for _, id := range []string{"", ".", "..", strings.ToUpper(conversation), conversation + "/..", "../" + conversation, "conversations"} {
		r := newRig()
		r.host.statuses[id] = contracts.StatusPurged
		if got := r.remove(t, id); got.Removed || got.Reason != ReasonInvalidID {
			t.Fatalf("%q: answered %+v, want invalid_id", id, got)
		}
		if len(r.host.asked) != 0 || len(r.folders.removed) != 0 {
			t.Fatalf("%q: asked or removed", id)
		}
		if strings.Contains(r.logs.String(), `"`+id+`"`) && id != "" {
			t.Fatalf("%q: the refused text reached the log: %s", id, r.logs.String())
		}
	}
}

func TestRemoveFolderRefusesWhileARequestIsOpen(t *testing.T) {
	r := newRig()
	r.host.statuses[conversation] = contracts.StatusPurged
	r.open[conversation] = true
	if got := r.remove(t, conversation); got.Removed || got.Reason != ReasonRequestOpen || len(r.folders.removed) != 0 {
		t.Fatalf("answered %+v", got)
	}
	// A request opening while Uffici was asked still refuses.
	r = newRig()
	r.host.statuses[conversation] = contracts.StatusLeft
	opening := &openingHost{statusHost: r.host, open: r.open}
	r.calls = (&Handler{Host: opening, Folders: r.folders, Open: func(id string) bool { return r.open[id] }}).Handlers()
	if got := r.remove(t, conversation); got.Removed || got.Reason != ReasonRequestOpen || len(r.folders.removed) != 0 {
		t.Fatalf("opened meanwhile: answered %+v", got)
	}
}

type openingHost struct {
	*statusHost
	open map[string]bool
}

func (h *openingHost) ConversationStatuses(ctx context.Context, ids []string) (map[string]contracts.ConversationStatus, error) {
	for _, id := range ids {
		h.open[id] = true
	}
	return h.statusHost.ConversationStatuses(ctx, ids)
}

func TestRemoveFolderFailures(t *testing.T) {
	r := newRig()
	r.host.statuses[conversation] = contracts.StatusPurged
	r.folders.fail = errNotOwn
	if got := r.remove(t, conversation); got.Removed || got.Reason != ReasonNotRemovable {
		t.Fatalf("a link in the folder's place: %+v", got)
	}
	r.folders.fail = errors.New("disk")
	if got := r.remove(t, conversation); got.Removed || got.Reason != ReasonUnavailable {
		t.Fatalf("a failed removal: %+v", got)
	}
	if _, err := r.calls[wire.OpFilesRemoveFolder](context.Background(), json.RawMessage(`{"conversationId":1}`)); err == nil {
		t.Fatal("a malformed payload was answered")
	}
	if _, err := r.calls[wire.OpFilesRemoveFolder](context.Background(), json.RawMessage(`{`)); err == nil {
		t.Fatal("a broken payload was answered")
	}
}

func TestStatusesRelaysUfficisAnswerForTheIdsAsked(t *testing.T) {
	r := newRig()
	r.host.statuses[conversation] = contracts.StatusPurged
	r.host.statuses[other] = "archived"
	raw, err := r.calls[wire.OpConversationsStatus](context.Background(), json.RawMessage(`{"conversationIds":["`+conversation+`","`+other+`"]}`))
	if err != nil {
		t.Fatal(err)
	}
	var result statusResult
	_ = json.Unmarshal(raw, &result)
	if result.Statuses[conversation] != contracts.StatusPurged || result.Statuses[other] != contracts.StatusUnknown || len(result.Statuses) != 2 {
		t.Fatalf("answered %v", result.Statuses)
	}
	r.host.refuse = true
	_, err = r.calls[wire.OpConversationsStatus](context.Background(), json.RawMessage(`{"conversationIds":["`+conversation+`"]}`))
	var failure *surface.CallFailure
	if !errors.As(err, &failure) || failure.Class != wire.ClassUpstreamFailed {
		t.Fatalf("a refused read answered %v, want upstream_failed", err)
	}
	for _, bad := range []string{`{"conversationIds":[]}`, `{`, `{"conversationIds":["X"]}`} {
		if _, err := r.calls[wire.OpConversationsStatus](context.Background(), json.RawMessage(bad)); err == nil {
			t.Fatalf("%s was answered", bad)
		}
	}
}

// Ids and closed words only: a logger spy over every op.
func TestLogLinesCarryIdsAndClosedWordsOnly(t *testing.T) {
	r := newRig()
	r.host.statuses[conversation] = contracts.StatusPurged
	r.remove(t, conversation)
	r.remove(t, "../secret")
	_, _ = r.calls[wire.OpConversationsStatus](context.Background(), json.RawMessage(`{"conversationIds":["`+conversation+`"]}`))
	for _, line := range strings.Split(strings.TrimSpace(r.logs.String()), "\n") {
		var fields map[string]any
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatal(err)
		}
		for key, value := range fields {
			switch key {
			case "time", "level", "msg", "event", "status", "removed", "reason", "asked":
			case "conversation":
				if value != conversation && value != "" {
					t.Fatalf("a conversation field carried %v", value)
				}
			default:
				t.Fatalf("an unexpected field %q in %s", key, line)
			}
		}
		if strings.Contains(line, "secret") || strings.Contains(line, "/") {
			t.Fatalf("a path reached the log: %s", line)
		}
	}
}
