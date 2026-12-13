package hosttest

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
)

// settingsSecret is secret-shaped on purpose: the block reaches the handler
// byte-equal, whatever it holds — the companion reads no key (#3433).
const settingsSecret = `{"model":"gpt-6.2-sol","future.key":"sk-live-0123456789abcdefABCDEF"}` // a fake, credential-shaped value — secret-scan: allow gitleaks:allow

// settingsRecorder collects what OnHarnessSettings hands on.
type settingsRecorder struct {
	mu     sync.Mutex
	blocks []contracts.HarnessSettings
}

func (r *settingsRecorder) handlers() contracts.Handlers {
	handlers := noopHandlers()
	handlers.OnHarnessSettings = func(block contracts.HarnessSettings) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.blocks = append(r.blocks, block)
	}
	return handlers
}

// await returns the delivered blocks once there are n, failing after a bound.
func (r *settingsRecorder) await(t *testing.T, n int) []contracts.HarnessSettings {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		got := append([]contracts.HarnessSettings(nil), r.blocks...)
		r.mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d block(s) delivered, want %d", len(got), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// runHarnessSettings is the #3433 part of the contract: the latest block, and
// each block handed on once per host, across connections.
func runHarnessSettings(t *testing.T, factory Factory) {
	t.Helper()
	open := func(t *testing.T, subject Subject, recorder *settingsRecorder) contracts.DoorbellClaim {
		t.Helper()
		claim, err := subject.Host.OpenDoorbell(context.Background(), recorder.handlers())
		if err != nil {
			t.Fatalf("OpenDoorbell: %v", err)
		}
		if subject.AwaitConnected != nil {
			if err := subject.AwaitConnected(); err != nil {
				t.Fatalf("AwaitConnected: %v", err)
			}
		}
		return claim
	}

	t.Run("no block is known before the platform sends one", func(t *testing.T) {
		subject := factory(t)
		if block, known := subject.Host.HarnessSettings(); known {
			t.Fatalf("known before any block: %+v", block)
		}
	})

	t.Run("a block is handed on once, byte-equal, and kept across connections", func(t *testing.T) {
		subject := factory(t)
		subject.ChangeOrganization(orgFirst)
		recorder := &settingsRecorder{}
		claim := open(t, subject, recorder)
		_ = subject.SetHarnessSettings(1, json.RawMessage(settingsSecret))
		got := recorder.await(t, 1)[0]
		if got.Revision != 1 || got.OrganizationID != orgFirst || got.AgentID == "" {
			t.Fatalf("delivered %+v, want revision 1 in %s with the agent's id", got, orgFirst)
		}
		if !bytes.Equal(got.Settings, []byte(settingsSecret)) {
			t.Fatalf("the settings were rewritten:\n got  %s\n want %s", got.Settings, settingsSecret)
		}
		if kept, known := subject.Host.HarnessSettings(); !known || kept.Revision != 1 || !bytes.Equal(kept.Settings, got.Settings) {
			t.Fatalf("HarnessSettings answered %+v %v", kept, known)
		}

		// The same block again, then a new one: the NEXT delivery must be the new
		// one — the duplicate delivered nothing.
		_ = subject.SetHarnessSettings(1, json.RawMessage(settingsSecret))
		_ = subject.SetHarnessSettings(2, json.RawMessage(`{}`))
		if second := recorder.await(t, 2)[1]; second.Revision != 2 {
			t.Fatalf("the second delivery is revision %d — the duplicate was handed on", second.Revision)
		}

		// A new connection bringing the same block delivers nothing either.
		if err := claim.Close(); err != nil {
			t.Fatalf("closing the claim: %v", err)
		}
		claim = open(t, subject, recorder)
		t.Cleanup(func() { _ = claim.Close() })
		_ = subject.SetHarnessSettings(3, json.RawMessage(`{}`))
		if third := recorder.await(t, 3)[2]; third.Revision != 3 {
			t.Fatalf("after a reconnect the next delivery is revision %d — the reconnect redelivered", third.Revision)
		}
	})

	t.Run("the same revision in another organization is a new block", func(t *testing.T) {
		subject := factory(t)
		subject.ChangeOrganization(orgFirst)
		recorder := &settingsRecorder{}
		claim := open(t, subject, recorder)
		t.Cleanup(func() { _ = claim.Close() })
		_ = subject.SetHarnessSettings(4, json.RawMessage(`{}`))
		recorder.await(t, 1)
		subject.ChangeOrganization(orgSecond)
		_ = subject.SetHarnessSettings(4, json.RawMessage(`{}`))
		if moved := recorder.await(t, 2)[1]; moved.OrganizationID != orgSecond {
			t.Fatalf("delivered %+v, want the block in %s", moved, orgSecond)
		}
	})

	t.Run("a refused block is not handed on and the previous one stays", func(t *testing.T) {
		subject := factory(t)
		subject.ChangeOrganization(orgFirst)
		recorder := &settingsRecorder{}
		claim := open(t, subject, recorder)
		t.Cleanup(func() { _ = claim.Close() })
		_ = subject.SetHarnessSettings(1, json.RawMessage(`{"a":"b"}`))
		recorder.await(t, 1)
		big := json.RawMessage(`{"k":"` + strings.Repeat("x", contracts.HarnessSettingsMaxBytes) + `"}`)
		for _, refused := range []json.RawMessage{json.RawMessage(`[1]`), json.RawMessage(`"x"`), big} {
			_ = subject.SetHarnessSettings(2, refused)
		}
		if kept, known := subject.Host.HarnessSettings(); !known || kept.Revision != 1 {
			t.Fatalf("after refusals HarnessSettings answered %+v %v, want revision 1", kept, known)
		}
		_ = subject.SetHarnessSettings(3, json.RawMessage(`{}`))
		if next := recorder.await(t, 2)[1]; next.Revision != 3 {
			t.Fatalf("the next delivery is revision %d — a refused block was handed on", next.Revision)
		}
	})
}
