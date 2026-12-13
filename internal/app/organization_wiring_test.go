package app

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/memory"
	"github.com/uffici-ai/uffici-companion/internal/reconcile"
	"github.com/uffici-ai/uffici-companion/internal/requests"
	"github.com/uffici-ai/uffici-companion/internal/statedir"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

// closingHost records every upstream close.
type closingHost struct {
	*memory.Host
	mu     sync.Mutex
	closes map[string]contracts.Outcome
}

func (h *closingHost) CloseRequest(ctx context.Context, requestID string, outcome contracts.Outcome, class string) error {
	h.mu.Lock()
	h.closes[requestID] = outcome
	h.mu.Unlock()
	return h.Host.CloseRequest(ctx, requestID, outcome, class)
}

func (h *closingHost) closed(requestID string) (contracts.Outcome, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	outcome, ok := h.closes[requestID]
	return outcome, ok
}

// briefSink is a plugin sink safe to read while the change runs.
type briefSink struct {
	mu       sync.Mutex
	briefs   map[string]bool
	failures map[string]string
	cancels  map[string]bool
}

func (s *briefSink) SendBrief(_ context.Context, brief requests.Brief) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.briefs[brief.RequestID] = true
	return nil
}
func (s *briefSink) SendOpener(context.Context, string, []contracts.Entry) error { return nil }
func (s *briefSink) SendCancel(_ context.Context, requestID string, _ contracts.CancelReason) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancels[requestID] = true
	return nil
}
func (s *briefSink) SendFailure(_ context.Context, requestID, class, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[requestID] = class
	return nil
}

func (s *briefSink) briefed(requestID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.briefs[requestID]
}

// 🔴 #3427 review: the REAL organization step wired into the REAL request
// manager. A request briefed under the old organization is ended once and
// closed upstream as an error; a ring that arrives while the change is owed is
// HELD — never dropped, never briefed — and briefed once the clear succeeds;
// the doorbell's goroutine never waits on a clear that is stuck, so a person's
// stop still lands.
func TestAnOrganizationChangeThroughTheRealRequestManager(t *testing.T) {
	const orgOld, orgNew = "5e2a9d1c-3b7f-4a8e-b6c2-9f1d4e7a2b5c", "9c1d2e3f-4a5b-4c6d-8e7f-0a1b2c3d4e5f"
	host := &closingHost{Host: memory.New(), closes: map[string]contracts.Outcome{}}
	for _, conversation := range []string{"conv_1", "conv_2", "conv_3"} {
		host.Seed(conversation, "c0001", []contracts.Entry{
			{ID: "e1" + conversation, Cursor: "c0001", Kind: "message", Text: "hello", Author: contracts.Author{Type: "member", ID: "m1"}},
			{ID: "e2" + conversation, Cursor: "c0002", Kind: "message", Text: "again", Author: contracts.Author{Type: "member", ID: "m1"}},
		})
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := statedir.WriteFile(stateDir, reconcile.OrganizationFile, []byte(orgOld)); err != nil {
		t.Fatal(err)
	}
	var current atomic.Value
	current.Store(orgOld)
	gate := make(chan struct{})
	var clears atomic.Int32
	organization := &reconcile.Organization{
		StateDir: stateDir,
		Current:  func() (string, bool) { return current.Load().(string), true },
		Clear: func() (int, error) {
			switch clears.Add(1) {
			case 1:
				return 0, errors.New("a folder could not be removed")
			case 2:
				<-gate
			}
			return 1, nil
		},
		StopPlugin:  func() {},
		StartPlugin: func() {},
		Retry:       5 * time.Millisecond,
		Logger:      slog.New(slog.DiscardHandler),
	}
	manager := requests.New(host, requests.Options{HoldBrief: organization.Owed})
	organization.DropRequests = manager.DropBriefed
	organization.Resume = func(ctx context.Context) { _ = manager.RedeliverOpen(ctx) }
	sink := &briefSink{briefs: map[string]bool{}, failures: map[string]string{}, cancels: map[string]bool{}}
	manager.Attach("conn-1", sink, 48000)
	ctx := context.Background()
	claim, err := host.OpenDoorbell(ctx, contracts.Handlers{
		OnRing:       func(ring contracts.Ring) { _ = manager.OnRing(ctx, ring) },
		OnCancel:     func(id string, reason contracts.CancelReason) { _ = manager.OnPlatformCancel(ctx, id, reason) },
		OnDisconnect: func(string) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = claim.Close() })
	ring := func(requestID, conversation string) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = host.DeliverRing(contracts.Ring{
				RingID: "ring_" + requestID, RequestID: requestID, ConversationID: conversation, Reason: "mentioned",
				Cause: contracts.Cause{EntryID: "e2" + conversation, AuthorID: "m1"}, SinceCursor: "c0001", ThroughCursor: "c0002",
			})
		}()
		select {
		case <-done:
		case <-time.After(testwait.Eventually):
			t.Fatalf("the ring of %s waited on the organization change", requestID)
		}
	}

	ring("req_old", "conv_1")
	if !sink.briefed("req_old") {
		t.Fatal("a ring under the recorded organization was not briefed")
	}

	current.Store(orgNew)
	ring("req_held", "conv_2")
	ring("req_stopped", "conv_3")
	waitUntil(t, "the clear retried and stuck", func() bool { return clears.Load() >= 2 })
	if outcome, ok := host.closed("req_old"); !ok || outcome != contracts.OutcomeError {
		t.Fatalf("the old organization's request closed upstream as %v (%v)", outcome, ok)
	}
	if sink.briefed("req_held") || !manager.OpenFor("conv_2") {
		t.Fatal("a ring during the change was briefed or dropped")
	}
	if _, closed := host.closed("req_held"); closed {
		t.Fatal("a held ring was closed upstream")
	}

	stopped := make(chan struct{})
	go func() { _ = host.DeliverCancel("req_stopped", contracts.CancelStop); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(testwait.Eventually):
		t.Fatal("a person's stop waited on the organization change")
	}
	if manager.OpenFor("conv_3") {
		t.Fatal("the stop did not end its request")
	}

	close(gate)
	organization.Wait()
	if !sink.briefed("req_held") {
		t.Fatal("the held ring was not briefed once the change completed")
	}
	if sink.briefed("req_stopped") {
		t.Fatal("a stopped request was briefed")
	}
	if got := organization.Recorded(); got != orgNew {
		t.Fatalf("recorded %q", got)
	}
}
