package setup

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParsePluginOptionsNormalizes(t *testing.T) {
	cases := map[string]string{
		"claude-plan":           "claude-plan",
		" b , a,b ":             "a,b",
		PluginOptionsNone:       "",
		" " + PluginOptionsNone: "",
	}
	for in, want := range cases {
		got, err := ParsePluginOptions(in)
		if err != nil || got != want {
			t.Errorf("ParsePluginOptions(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestParsePluginOptionsRefusesWhatIsNotAWord(t *testing.T) {
	for _, in := range []string{"", "a,,b", "Claude", "a=b", "x y", "a,b,c,d,e,f,g,h,i", "-a", "none,claude-plan", "claude-plan, none"} {
		if got, err := ParsePluginOptions(in); err == nil {
			t.Errorf("ParsePluginOptions(%q) = %q, want an error", in, got)
		}
	}
}

func TestStepEnvPassesPluginOptionsOnlyToStepsInThePluginsHomes(t *testing.T) {
	facts := StepFacts{DataDir: "/d", InstanceHome: "/i", PluginOptions: "claude-plan", TempHome: "/t"}
	want := EnvPluginOptions + "=claude-plan"
	for _, kind := range []StepKind{StepInstall, StepRun, StepSignIn, StepDoctor} {
		if !slices.Contains(StepEnv(kind, facts), want) {
			t.Errorf("%v: %s missing", kind, want)
		}
	}
	for _, kind := range []StepKind{StepPreflight, StepProbe} {
		if slices.Contains(StepEnv(kind, facts), want) {
			t.Errorf("%v: %s passed to a step outside the plugin's homes", kind, want)
		}
	}
	facts.PluginOptions = ""
	for _, line := range StepEnv(StepRun, facts) {
		if len(line) >= len(EnvPluginOptions) && line[:len(EnvPluginOptions)] == EnvPluginOptions {
			t.Errorf("no options, yet %s", line)
		}
	}
}

func TestKeptPluginOptionsKeepsReplacesAndClears(t *testing.T) {
	if got := KeptPluginOptions("claude-plan", false, ""); got != "claude-plan" {
		t.Errorf("a re-run without the flag: %q, want the recorded options kept", got)
	}
	if got := KeptPluginOptions("claude-plan", true, "other"); got != "other" {
		t.Errorf("a re-run with the flag: %q, want its value", got)
	}
	if got := KeptPluginOptions("claude-plan", true, ""); got != "" {
		t.Errorf("a re-run with none: %q, want the options cleared", got)
	}
}

func TestRerunPluginOptionsReadsTheRecordAndRefusesAFlagWithoutThePlugin(t *testing.T) {
	home := t.TempDir()
	if got, err := RerunPluginOptions(home, true, "claude-plan", false); err != nil || got != "claude-plan" {
		t.Fatalf("no record yet: %q, %v", got, err)
	}
	if err := WriteRecord(home, Record{
		ManifestVersion: 2, Plugin: "claude-code", Harness: "claude-code", PluginOptions: "claude-plan",
		PluginPath: "/p", DataDir: "/d", InstanceHome: "/i",
		PluginSource: PluginSourceRelease, RunStep: &PluginStep{Command: []string{"node", "main.js"}},
	}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(home, RecordFile))
	if got, err := RerunPluginOptions(home, false, "", true); err != nil || got != "claude-plan" {
		t.Errorf("a re-run without the flag: %q, %v; want the recorded options kept", got, err)
	}
	if got, err := RerunPluginOptions(home, true, "", true); err != nil || got != "" {
		t.Errorf("a re-run with none: %q, %v; want the options cleared", got, err)
	}
	if _, err := RerunPluginOptions(home, true, "", false); err == nil || !strings.Contains(err.Error(), "--plugin") {
		t.Errorf("the flag without --plugin on a plugin's home: %v, want a refusal naming --plugin", err)
	}
	after, _ := os.ReadFile(filepath.Join(home, RecordFile))
	if !bytes.Equal(before, after) {
		t.Error("the record changed")
	}
}
