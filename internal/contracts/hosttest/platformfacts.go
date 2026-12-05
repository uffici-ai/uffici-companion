package hosttest

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
)

// The conversations the status cases ask about: uuids, as the platform's are.
const (
	statusTrashed = "0e7c1b52-3f4a-4c8d-9b1e-2a6f5d4c3b21"
	statusPurged  = "1f8d2c63-4a5b-4d9e-8c2f-3b7a6e5d4c32"
	statusUnset   = "2a9e3d74-5b6c-4eaf-9d3a-4c8b7f6e5d43"
	orgFirst      = "3b0f4e85-6c7d-4fb0-8e4b-5d9c8a7f6e54"
	orgSecond     = "4c1a5f96-7d8e-4ac1-9f5c-6e0d9b8a7f65"
)

// runPlatformFacts is the #3420 part of the contract: where the agent stands —
// the conversations' statuses, the organization and the platform's features.
func runPlatformFacts(t *testing.T, factory Factory) {
	t.Helper()
	t.Run("a status call answers what the platform says, unknown for the rest", func(t *testing.T) {
		subject := factory(t)
		subject.SetConversationStatus(statusTrashed, contracts.StatusTrashed)
		subject.SetConversationStatus(statusPurged, contracts.StatusPurged)
		got, err := subject.Host.ConversationStatuses(context.Background(), []string{statusTrashed, statusPurged, statusUnset})
		if err != nil {
			t.Fatalf("ConversationStatuses: %v", err)
		}
		want := map[string]contracts.ConversationStatus{
			statusTrashed: contracts.StatusTrashed, statusPurged: contracts.StatusPurged, statusUnset: contracts.StatusUnknown,
		}
		if len(got) != len(want) {
			t.Fatalf("answered %v, want %v", got, want)
		}
		for id, status := range want {
			if got[id] != status {
				t.Fatalf("%s answered %q, want %q", id, got[id], status)
			}
		}
	})

	t.Run("a status call over the bound is refused before anything is asked", func(t *testing.T) {
		subject := factory(t)
		ids := make([]string, contracts.ConversationStatusMaxIDs+1)
		for i := range ids {
			ids[i] = statusUnset
		}
		if _, err := subject.Host.ConversationStatuses(context.Background(), ids); !errors.Is(err, contracts.ErrTooManyConversations) {
			t.Fatalf("201 ids answered %v, want ErrTooManyConversations", err)
		}
	})

	t.Run("an unanswered status call is an error, never a status", func(t *testing.T) {
		subject := factory(t)
		subject.SetConversationStatus(statusTrashed, contracts.StatusTrashed)
		subject.RefuseStatuses()
		got, err := subject.Host.ConversationStatuses(context.Background(), []string{statusTrashed})
		if err == nil {
			t.Fatalf("an unanswered call answered %v — the caller would act on a status nobody gave", got)
		}
		if got != nil {
			t.Fatalf("an error came with statuses %v", got)
		}
	})

	t.Run("the organization is the newest ticket's", func(t *testing.T) {
		subject := factory(t)
		subject.ChangeOrganization(orgFirst)
		claim := openDoorbell(t, subject)
		t.Cleanup(func() { _ = claim.Close() })
		if subject.AwaitConnected != nil {
			if err := subject.AwaitConnected(); err != nil {
				t.Fatalf("AwaitConnected: %v", err)
			}
		}
		if id, known := subject.Host.Organization(); !known || id != orgFirst {
			t.Fatalf("after connect: %q %v, want %q", id, known, orgFirst)
		}
		subject.ChangeOrganization(orgSecond)
		// The first read of the conversation takes a conversation ticket.
		if _, err := subject.Host.ReadOpener(context.Background(), subject.ConversationID, SeedThrough, 48000); err != nil {
			t.Fatalf("ReadOpener: %v", err)
		}
		if id, known := subject.Host.Organization(); !known || id != orgSecond {
			t.Fatalf("after a conversation ticket: %q %v, want %q", id, known, orgSecond)
		}
	})

	t.Run("the platform's features are what it last said", func(t *testing.T) {
		subject := factory(t)
		subject.SetPlatformFeatures([]string{"reconcile", "harness_settings"})
		claim := openDoorbell(t, subject)
		t.Cleanup(func() { _ = claim.Close() })
		if subject.AwaitConnected != nil {
			if err := subject.AwaitConnected(); err != nil {
				t.Fatalf("AwaitConnected: %v", err)
			}
		}
		if _, err := subject.Host.ReadOpener(context.Background(), subject.ConversationID, SeedThrough, 48000); err != nil {
			t.Fatalf("ReadOpener: %v", err)
		}
		features, known := subject.Host.PlatformFeatures()
		if !known || !slices.Equal(features, []string{"reconcile", "harness_settings"}) {
			t.Fatalf("PlatformFeatures: %v %v", features, known)
		}
		// A copy: the caller cannot change what the host holds.
		features[0] = "changed"
		if again, _ := subject.Host.PlatformFeatures(); again[0] != "reconcile" {
			t.Fatalf("the host handed out its own list: %v", again)
		}
		subject.Host.SetConnectFacts(contracts.ConnectFacts{})
	})
}
