package gateway_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/protocol"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

// 🔴 #3254 requirement 39: the steps before the first ring run after EVERY
// connect ticket, and while they have not passed no frame reaches a handler —
// held in order, so a cancel never overtakes the ring it withdraws.
func TestStepsBeforeRingsRunPerConnectionAndHoldFramesInOrder(t *testing.T) {
	r := newRig(t)
	var runs atomic.Int32
	var pass atomic.Bool
	order := make(chan string, 8)
	claim, err := r.host.OpenDoorbell(context.Background(), contracts.Handlers{
		OnRing:       func(ring contracts.Ring) { order <- "ring:" + ring.RequestID },
		OnCancel:     func(id string, _ contracts.CancelReason) { order <- "cancel:" + id },
		OnDisconnect: func(reason string) { r.ended <- reason },
		BeforeRings: func(context.Context) error {
			runs.Add(1)
			if !pass.Load() {
				return errors.New("not yet")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = claim.Close() })
	r.connected(t)
	waitFor(t, "the first connection's steps", func() bool { return runs.Load() == 1 })

	if err := r.double.Ring(protocol.Ring{
		RingID: ringID, RequestID: requestID, ConversationID: conversationID, Reason: "mention",
		Cause:    protocol.RingCause{EntryID: "1042", Author: protocol.RingAuthor{Type: "external", ID: "c-1"}},
		Deadline: time.Now().Add(5 * time.Minute).UTC(), Since: "1040", Through: "1042",
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.double.Cancel(requestID, "stop"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-order:
		t.Fatalf("%s reached a handler before the steps passed", got)
	case <-time.After(300 * time.Millisecond):
	}

	pass.Store(true)
	if err := r.double.CloseSocket(websocket.StatusInternalError, "boom"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the second connection's steps", func() bool { return runs.Load() >= 2 })
	for _, want := range []string{"ring:" + requestID, "cancel:" + requestID} {
		select {
		case got := <-order:
			if got != want {
				t.Fatalf("got %s, want %s — a held frame was delivered out of order", got, want)
			}
		case <-time.After(testwait.Eventually):
			t.Fatalf("%s was never delivered once the steps passed", want)
		}
	}
}

// A doorbell with no steps delivers at once, and a ring after a pass is not held.
func TestNoStepsBeforeRingsHoldNothing(t *testing.T) {
	r := newRig(t)
	r.open(t)
	r.ring(t)
}
