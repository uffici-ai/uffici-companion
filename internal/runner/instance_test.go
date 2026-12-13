package runner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/fixture"
)

func reportFacts(revision int, state, entryState string) contracts.ConnectFacts {
	settings, _ := json.Marshal(map[string]any{"revision": revision, "keys": map[string]any{
		"folders": map[string]any{"state": state, "entries": []any{map[string]any{"index": 1, "state": entryState}}},
	}})
	return contracts.ConnectFacts{Instance: &contracts.InstanceFacts{AdapterVersion: "1", SettingsInForce: settings}}
}

// 🔴 #3432: the step reads the LAST logged report, one logged before the step
// included — a report that once matched and was replaced does not pass.
func TestExpectInstanceReportReadsTheLastReport(t *testing.T) {
	script := script([]fixture.Step{{Step: "ring", Conversation: "invoices", Reason: "mentioned", CauseEntry: "e2"}}, fixture.Assertions{RingsDelivered: 1})
	script.PlatformFeatures = []string{"instanceFacts"}
	host, err := fixture.New(script)
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(script, host, nil)
	if err != nil {
		t.Fatal(err)
	}
	revision := 3
	step := fixture.Step{Step: "expectInstanceReport", Key: "folders", State: "in_force", Revision: &revision,
		Entry: &fixture.EntryExpectation{Index: 1, State: "in_force"}, WithinMs: 50}

	host.SetConnectFacts(reportFacts(3, "in_force", "in_force"))
	if miss := r.play(context.Background(), 0, step); miss != "" {
		t.Fatalf("a matching report logged before the step failed: %s", miss)
	}
	host.SetConnectFacts(reportFacts(3, "refused", "refused"))
	if miss := r.play(context.Background(), 1, step); !strings.Contains(miss, "no instance report") {
		t.Fatalf("an older matching report passed: %q", miss)
	}
	for name, facts := range map[string]contracts.ConnectFacts{
		"another revision":  reportFacts(4, "in_force", "in_force"),
		"the entry's state": reportFacts(3, "in_force", "refused"),
	} {
		host.SetConnectFacts(facts)
		if miss := r.play(context.Background(), 2, step); miss == "" {
			t.Errorf("%s: passed", name)
		}
	}
	step.Entry = &fixture.EntryExpectation{Index: 0, State: "in_force"}
	host.SetConnectFacts(reportFacts(3, "in_force", "in_force"))
	if miss := r.play(context.Background(), 3, step); miss == "" {
		t.Error("an entry index the report does not carry passed")
	}
}
