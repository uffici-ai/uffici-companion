package gateway_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/gateway"
	"github.com/uffici-ai/uffici-companion/internal/infra/gateway/gatewaytest"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

// openWithRefreshes opens the doorbell with a handler collecting every
// catalog refresh it hands on.
func openWithRefreshes(t *testing.T, host *gateway.Host) chan int64 {
	t.Helper()
	refreshes := make(chan int64, 16)
	claim, err := host.OpenDoorbell(context.Background(), contracts.Handlers{
		OnRing: func(contracts.Ring) {}, OnCancel: func(string, contracts.CancelReason) {}, OnDisconnect: func(string) {},
		OnCatalogRefresh: func(id int64) { refreshes <- id },
	})
	if err != nil {
		t.Fatalf("OpenDoorbell: %v", err)
	}
	t.Cleanup(func() { _ = claim.Close() })
	return refreshes
}

func nextRefresh(t *testing.T, refreshes chan int64) int64 {
	t.Helper()
	select {
	case id := <-refreshes:
		return id
	case <-time.After(testwait.Eventually):
		t.Fatal("OnCatalogRefresh was never called")
	}
	return 0
}

// 🔴 #3606: a valid `refresh` reaches the handler once, with its id; a frame
// outside the protocol is ONE warn line carrying its size and is never handed
// on, and the doorbell carries on.
func TestARefreshReachesTheHandlerOnceAndAnInvalidOneIsRefused(t *testing.T) {
	r := newRig(t)
	refreshes := openWithRefreshes(t, r.host)
	waitFor(t, "the doorbell to connect", r.double.Connected)
	if err := r.double.SendRefresh(41); err != nil {
		t.Fatalf("SendRefresh: %v", err)
	}
	if got := nextRefresh(t, refreshes); got != 41 {
		t.Fatalf("the handler was handed %d, want 41", got)
	}
	refused := []string{
		`{"type":"refresh","v":1,"refreshId":0}`,
		`{"type":"refresh","v":1}`,
		`{"type":"refresh","v":1,"refreshId":"42"}`,
		`{"type":"refresh","v":1,"refreshId":1.5}`,
	}
	for _, raw := range refused {
		if err := r.double.SendFrame([]byte(raw)); err != nil {
			t.Fatalf("SendFrame: %v", err)
		}
	}
	if err := r.double.SendRefresh(43); err != nil {
		t.Fatalf("SendRefresh: %v", err)
	}
	if got := nextRefresh(t, refreshes); got != 43 {
		t.Fatalf("the next delivery is %d — a refused frame was handed on", got)
	}
	select {
	case extra := <-refreshes:
		t.Fatalf("a refresh was handed on twice: %d", extra)
	case <-time.After(200 * time.Millisecond):
	}
	logs := r.logs.String()
	if n := strings.Count(logs, `"event":"catalog_refresh.refused"`); n != len(refused) {
		t.Fatalf("%d refusal lines for %d refused frames:\n%s", n, len(refused), logs)
	}
	if strings.Contains(logs, `"refreshId":"42"`) || strings.Contains(logs, `{"type":"refresh"`) {
		t.Fatalf("a log line carries a refused frame:\n%s", logs)
	}
	if refusals := r.double.Refusals(); len(refusals) != 0 {
		t.Fatalf("the double refused: %v", refusals)
	}
}

// 🔴 #3606: the plugin's catalogRefresh rides the connect facts byte for byte,
// inside the protocol, and a moved `answered` is a change that travels.
func TestTheCatalogRefreshRidesTheConnectFactsUnread(t *testing.T) {
	r := newRig(t, func(d *gatewaytest.Double) { d.HeartbeatSeconds = 1 })
	withAnswered := func(answered string) *contracts.InstanceFacts {
		facts := instanceFacts(true, "gpt-6.2-sol")
		facts.CatalogRefresh = json.RawMessage(answered)
		return facts
	}
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: withAnswered(`{}`)})
	r.open(t)
	r.connected(t)
	if facts := r.double.ConnectFacts(); len(facts) != 1 || facts[0].Instance == nil ||
		string(facts[0].Instance.CatalogRefresh) != `{}` {
		t.Fatalf("the first ticket carried %+v", facts)
	}
	r.host.SetConnectFacts(contracts.ConnectFacts{Instance: withAnswered(`{"answered":9}`)})
	waitFor(t, "a connection carrying the answer", func() bool {
		facts := r.double.ConnectFacts()
		return len(facts) == 2 && facts[1].Instance != nil && string(facts[1].Instance.CatalogRefresh) == `{"answered":9}`
	})
	if refusals := r.double.Refusals(); len(refusals) != 0 {
		t.Fatalf("the double refused a connect body: %v", refusals)
	}
}
