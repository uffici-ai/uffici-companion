package fixture

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The shipped approvals script loads: the schema and the loader agree on all
// four approval steps (#3416).
func TestTheApprovalsScriptLoads(t *testing.T) {
	file, err := os.Open(filepath.Join("..", "..", "..", "fixture", "approvals.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	script, err := Load(file)
	if err != nil {
		t.Fatalf("the approvals script was refused: %v", err)
	}
	kinds := map[string]bool{}
	for _, step := range script.Steps {
		kinds[step.Step] = true
	}
	for _, kind := range []string{"awaitApproval", "answerApproval", "expireApproval", "refuseNextApproval"} {
		if !kinds[kind] {
			t.Errorf("the script lost its %s step", kind)
		}
	}
}

// 🔴 #3416: an approval step that could not act truthfully is refused at load.
func TestApprovalStepsThatCouldNotActAreRefused(t *testing.T) {
	await := Step{Step: "awaitApproval", Conversation: "invoices", As: "a", WithinMs: 1000}
	for name, tc := range map[string]struct {
		steps []Step
		want  string
	}{
		"an undeclared conversation": {[]Step{{Step: "awaitApproval", Conversation: "nope", As: "a"}}, "does not declare"},
		"no label":                   {[]Step{{Step: "awaitApproval", Conversation: "invoices"}}, "empty or already bound"},
		"a label bound twice":        {[]Step{await, await}, "already bound"},
		"an answer to nothing":       {[]Step{{Step: "answerApproval", Approval: "a", Verdict: "allow_once"}}, "no earlier awaitApproval"},
		"an expiry to nothing":       {[]Step{{Step: "expireApproval", Approval: "a"}}, "no earlier awaitApproval"},
		"an unknown verdict":         {[]Step{await, {Step: "answerApproval", Approval: "a", Verdict: "allow_always"}}, "allow_once or deny_once"},
		"an unknown class":           {[]Step{{Step: "refuseNextApproval", Class: "nope"}}, "refusal classes"},
	} {
		t.Run(name, func(t *testing.T) {
			script := valid()
			script.Steps = append(script.Steps, tc.steps...)
			if _, ok := script.Conversations["invoices"]; !ok {
				for key := range script.Conversations {
					for i := range tc.steps {
						if tc.steps[i].Conversation == "invoices" {
							script.Steps[len(script.Steps)-len(tc.steps)+i].Conversation = key
						}
					}
					break
				}
			}
			err := script.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want %q", err, tc.want)
			}
		})
	}
}
