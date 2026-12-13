package requests

import (
	"context"
	"errors"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
)

// A brief held for an organization change is neither failed nor closed: the
// request stays open, and the next redelivery briefs it (#3427).
func TestABriefIsHeldWhileTheOrganizationChangeIsOwed(t *testing.T) {
	holding := true
	r := newRig(t, Options{HoldBrief: func() bool { return holding }})
	r.ring(t, "req_1", "c0001", "c0003")
	if len(r.sink.briefs) != 0 || len(r.sink.failures) != 0 || !r.manager.OpenFor("conv_1") {
		t.Fatalf("a held brief: %d briefs, failures %v, open %v", len(r.sink.briefs), r.sink.failures, r.manager.OpenFor("conv_1"))
	}
	holding = false
	if err := r.manager.RedeliverOpen(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.sink.briefs) != 1 || r.sink.briefs[0].RequestID != "req_1" {
		t.Fatalf("the redelivery briefed %d", len(r.sink.briefs))
	}
}

// 🔴 A change ends the requests the plugin was briefed — told to the plugin and
// closed upstream as an error, so the person learns — and never one it was not.
func TestAnOrganizationChangeEndsOnlyTheBriefedRequests(t *testing.T) {
	ctx := context.Background()
	host := &failingHost{Host: seededHost()}
	manager, sink := failingRig(t, host)
	if err := manager.OnRing(ctx, ring("req_1", "c0001", "c0003")); err != nil {
		t.Fatal(err)
	}
	if dropped := manager.DropBriefed(ctx); dropped != 1 {
		t.Fatalf("dropped %d", dropped)
	}
	if got := sink.failures["req_1"]; got[0] != "no_runtime" || got[1] == "" {
		t.Fatalf("the plugin was told %v", got)
	}
	if len(host.closes) != 1 || host.closes[0].outcome != contracts.OutcomeError || host.closes[0].errorClass != "no_runtime" {
		t.Fatalf("closed upstream as %+v", host.closes)
	}
	if manager.Open() != 0 || manager.DropBriefed(ctx) != 0 {
		t.Fatal("a dropped request is still held, or dropped twice")
	}
	if err := manager.OnDone(ctx, "conn-1", "req_1", "answered", ""); !errors.Is(err, ErrClosedRequest) {
		t.Fatalf("a frame for a dropped request answered %v", err)
	}

	held := newRig(t, Options{HoldBrief: func() bool { return true }})
	held.ring(t, "req_2", "c0001", "c0003")
	if held.manager.DropBriefed(ctx) != 0 || !held.manager.OpenFor("conv_1") {
		t.Fatal("an unbriefed request was dropped")
	}
}
