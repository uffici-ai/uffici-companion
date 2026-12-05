package gatewaytest

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/protocol"
)

// #3420: the reconcile routes refuse what the gateway refuses — a wrong key, an
// off-contract body, and above all a ticket of another audience.
func TestTheDoublesReconcileRoutesRefuseWhatTheGatewayRefuses(t *testing.T) {
	d := New()
	t.Cleanup(d.Close)
	d.Seed(conversation, Conversation{Offset: "1"})
	conversationTicketToken := conversationTicket(t, d, conversation)
	const status = "/v1/reconcile/conversations/status"
	body := `{"conversationIds":["` + conversation + `"]}`
	for name, testCase := range map[string]struct {
		method, path, bearer, body string
		status                     int
		class                      string
	}{
		"a wrong key":               {"POST", "/v1/tickets/reconcile", "nope", `{}`, 401, "unauthorized"},
		"a bad mint body":           {"POST", "/v1/tickets/reconcile", Key, `{"instanceId":"x","extra":1}`, 400, "invalid_request"},
		"a conversation ticket":     {"POST", status, conversationTicketToken, body, 401, "ticket_audience"},
		"no ticket at all":          {"POST", status, "nope", body, 401, "ticket_invalid"},
		"the agent key as a ticket": {"POST", status, Key, body, 401, "ticket_invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			code, envelope := call(t, d, testCase.method, testCase.path, testCase.bearer, testCase.body)
			if code != testCase.status || envelope.Error.Class != testCase.class {
				t.Fatalf("answered %d %q, want %d %q", code, envelope.Error.Class, testCase.status, testCase.class)
			}
		})
	}

	req, _ := http.NewRequest(http.MethodPost, d.URL()+"/v1/tickets/reconcile",
		strings.NewReader(`{"instanceId":"d4c3b2a1-f6e5-4d7c-8b9a-0f1e2d3c4b5a"}`))
	req.Header.Set("Authorization", "Bearer "+Key)
	resp, err := d.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var ticket protocol.TicketResponse
	_ = json.NewDecoder(resp.Body).Decode(&ticket)
	_ = resp.Body.Close()
	if code, envelope := call(t, d, "POST", status, ticket.Ticket, `{"conversationIds":[]}`); code != 400 || envelope.Error.Class != "invalid_request" {
		t.Fatalf("an empty list answered %d %q", code, envelope.Error.Class)
	}
	if code, _ := call(t, d, "POST", status, ticket.Ticket, body); code != 200 {
		t.Fatalf("a reconcile ticket was refused: %d", code)
	}
	if len(d.Refusals()) < 2 {
		t.Fatalf("the off-contract bodies were not recorded: %v", d.Refusals())
	}
}
