package hosttest

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
)

// refreshRecorder collects what OnCatalogRefresh hands on.
type refreshRecorder struct {
	mu  sync.Mutex
	ids []int64
}

func (r *refreshRecorder) handlers() contracts.Handlers {
	handlers := noopHandlers()
	handlers.OnCatalogRefresh = func(id int64) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.ids = append(r.ids, id)
	}
	return handlers
}

func (r *refreshRecorder) got() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int64(nil), r.ids...)
}

// await returns the handed-on ids once there are n, failing after a bound.
func (r *refreshRecorder) await(t *testing.T, n int) []int64 {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := r.got(); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d refresh(es) handed on, want %d", len(r.got()), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// runCatalogRefresh is the #3606 part of the contract: every ask the platform
// sends on an open doorbell is handed on once, with its id, and a reconnect
// replays none.
func runCatalogRefresh(t *testing.T, factory Factory) {
	t.Helper()
	t.Run("a catalog refresh is handed on once per ask, and a reconnect replays none", func(t *testing.T) {
		subject := factory(t)
		if subject.SendCatalogRefresh == nil {
			t.Fatal("the subject cannot send a catalog refresh — every implementation relays one")
		}
		recorder := &refreshRecorder{}
		open := func() contracts.DoorbellClaim {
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
		claim := open()
		for _, id := range []int64{5, 6, 6} {
			if err := subject.SendCatalogRefresh(id); err != nil {
				t.Fatalf("SendCatalogRefresh(%d): %v", id, err)
			}
		}
		if got := recorder.await(t, 3); len(got) != 3 || got[0] != 5 || got[1] != 6 || got[2] != 6 {
			t.Fatalf("handed on %v, want [5 6 6] — each ask once, in order, never deduplicated", got)
		}
		if err := claim.Close(); err != nil {
			t.Fatalf("closing the claim: %v", err)
		}
		claim = open()
		t.Cleanup(func() { _ = claim.Close() })
		time.Sleep(100 * time.Millisecond)
		if got := recorder.got(); len(got) != 3 {
			t.Fatalf("a reconnect replayed a refresh: %v", got)
		}
		if err := subject.SendCatalogRefresh(7); err != nil {
			t.Fatalf("SendCatalogRefresh(7): %v", err)
		}
		if got := recorder.await(t, 4); got[3] != 7 {
			t.Fatalf("handed on %v, want 7 last", got)
		}
	})
}
