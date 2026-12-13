package fixture

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func instanceStep() Step {
	revision := 2
	return Step{Step: "expectInstanceReport", Key: "model", State: "in_force", Revision: &revision, WithinMs: 1000}
}

// 🔴 #3432: a script whose platform never names `instanceFacts` is sent no
// instance report, so the step could only fail at its end — refused at load.
func TestAnInstanceReportStepNeedsThePlatformFeature(t *testing.T) {
	script := valid()
	script.Steps = append(script.Steps, instanceStep())
	if err := script.Validate(); err == nil || !strings.Contains(err.Error(), "instanceFacts") {
		t.Fatalf("a script without instanceFacts was not refused: %v", err)
	}
	script.PlatformFeatures = []string{"instanceFacts"}
	if err := script.Validate(); err != nil {
		t.Fatalf("refused with the feature: %v", err)
	}
	for name, mutate := range map[string]func(*Step){
		"no key":      func(s *Step) { s.Key = "" },
		"no state":    func(s *Step) { s.State = "" },
		"no revision": func(s *Step) { s.Revision = nil },
		"no withinMs": func(s *Step) { s.WithinMs = 0 },
	} {
		step := instanceStep()
		mutate(&step)
		script.Steps[len(script.Steps)-1] = step
		if err := script.Validate(); err == nil {
			t.Errorf("%s: not refused", name)
		}
	}
}

func TestASetSettingsStepNeedsARevisionAndSettings(t *testing.T) {
	revision := 1
	for name, step := range map[string]Step{
		"no revision": {Step: "setSettings", Settings: json.RawMessage(`{}`)},
		"no settings": {Step: "setSettings", Revision: &revision},
	} {
		script := valid()
		script.Steps = append(script.Steps, step)
		if err := script.Validate(); err == nil {
			t.Errorf("%s: not refused", name)
		}
	}
}

// #3606: a refresh with no id could relay nothing a plugin answers by.
func TestARefreshCatalogStepNeedsAnID(t *testing.T) {
	script := valid()
	script.Steps = append(script.Steps, Step{Step: "refreshCatalog"})
	if err := script.Validate(); err == nil || !strings.Contains(err.Error(), "refreshId") {
		t.Fatalf("a refresh with no id was not refused: %v", err)
	}
	script.Steps[len(script.Steps)-1].RefreshID = 3
	if err := script.Validate(); err != nil {
		t.Fatalf("refused with an id: %v", err)
	}
}

// The shipped settings script loads: the schema and the loader agree on both
// steps and on `agentId`.
func TestTheSettingsScriptLoads(t *testing.T) {
	file, err := os.Open(filepath.Join("..", "..", "..", "fixture", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	script, err := Load(file)
	if err != nil {
		t.Fatalf("the settings script was refused: %v", err)
	}
	kinds := map[string]bool{}
	for _, step := range script.Steps {
		kinds[step.Step] = true
	}
	if !kinds["setSettings"] || !kinds["expectInstanceReport"] || script.AgentID == "" {
		t.Fatalf("the script lost a step or its agent: %+v", kinds)
	}
}

// 🔴 #3433: a refused block is the fixture host's error and the previous
// block stays.
func TestTheFixtureHostRefusesABlockAndKeepsThePrevious(t *testing.T) {
	host, err := New(valid())
	if err != nil {
		t.Fatal(err)
	}
	if err := host.SetHarnessSettings(1, json.RawMessage(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := host.SetHarnessSettings(2, json.RawMessage(`[1]`)); err == nil {
		t.Fatal("a non-object block was accepted")
	}
	if block, _ := host.HarnessSettings(); block.Revision != 1 || host.HarnessSettingsRefused() == 0 {
		t.Fatalf("after a refusal: %+v, refused %d", block, host.HarnessSettingsRefused())
	}
}
