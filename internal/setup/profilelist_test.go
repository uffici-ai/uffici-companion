package setup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// listRunner answers every command with ok, recording what it was asked.
type listRunner struct {
	ok    bool
	asked [][]string
}

func (r *listRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	r.asked = append(r.asked, append([]string{name}, args...))
	if r.ok {
		return "", nil
	}
	return "", errors.New("inactive")
}

func (r *listRunner) Stdout(ctx context.Context, name string, args ...string) (string, error) {
	return r.Run(ctx, name, args...)
}

// `uffici profiles` names each home by its agent, its plugin, whether that
// plugin confines its commands, its service and its key: never a secret.
func TestProfileLinesDescribeEachHome(t *testing.T) {
	if got := ProfileLines(nil, nil, "linux"); len(got) != 1 || !strings.Contains(got[0], "no agent is set up") {
		t.Errorf("no homes: %v", got)
	}
	user := t.TempDir()
	first := DefaultHome(user)
	second := filepath.Join(ProfilesRoot(user), "second")
	for _, dir := range []string{first, second} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(first, "agent-key"), []byte("k\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(second, "agent-key"), []byte("k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	homes := []ListedHome{
		{Path: first, Record: &Record{Plugin: "kit", Harness: "example"}},
		{Path: second, Identity: &AgentIdentity{AgentID: "a-2", Slug: "second", OrganizationID: "o-1"},
			Record: &Record{Plugin: "kit", Harness: "example", PluginFacts: &PluginFacts{ConfinesCommands: true}}},
		{Refused: "a symbolic link among the homes"},
	}
	running := &listRunner{ok: true}
	text := strings.Join(ProfileLines(homes, running, "linux"), "\n")
	for _, want := range []string{
		"(no agent named yet)", "agent id:          a-2", "organization id:   o-1",
		"plugin / kind:     kit / example", "confines commands: yes", "confines commands: no",
		"ai.uffici.companion (running)", "ai.uffici.companion.second (running)",
		"readable by other users", "key:               present\n", "! a symbolic link among the homes",
	} {
		if !strings.Contains(text+"\n", want) {
			t.Errorf("the list lacks %q:\n%s", want, text)
		}
	}
	if len(running.asked) != 2 || running.asked[1][len(running.asked[1])-1] != "ai.uffici.companion.second.service" {
		t.Errorf("asked %v", running.asked)
	}
	if text := strings.Join(ProfileLines(homes[:1], &listRunner{}, "darwin"), "\n"); !strings.Contains(text, "ai.uffici.companion (not running)") {
		t.Errorf("a stopped launch agent: %s", text)
	}
	for runner, goos := range map[Runner]string{nil: "linux", &listRunner{ok: true}: "plan9"} {
		if text := strings.Join(ProfileLines(homes[:1], runner, goos), "\n"); !strings.Contains(text, "service:           unknown") || !strings.Contains(text, "key:               present, readable") {
			t.Errorf("%s: %s", goos, text)
		}
	}
	if text := strings.Join(ProfileLines([]ListedHome{{Path: t.TempDir()}}, nil, "linux"), "\n"); !strings.Contains(text, "key:               none") || !strings.Contains(text, "plugin / kind:     -") {
		t.Errorf("an empty home: %s", text)
	}
}

// The services this user installed name their homes, on both systems.
func TestServiceUnitHomesReadEveryUnitsHome(t *testing.T) {
	user := t.TempDir()
	units := filepath.Join(user, ".config", "systemd", "user")
	agents := filepath.Join(user, "Library", "LaunchAgents")
	for _, dir := range []string{units, agents} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, text := range map[string]string{
		filepath.Join(units, "ai.uffici.companion.service"):        "[Service]\nEnvironment=\"UFFICI_HOME=/home/a/.uffici\"\n",
		filepath.Join(units, "ai.uffici.companion.second.service"): "[Service]\nEnvironment=\"UFFICI_HOME=/home/a/100%% \\\"x\\\"\"\n",
		filepath.Join(units, "ai.uffici.companion.none.service"):   "[Service]\n",
		filepath.Join(units, "other.service"):                      "Environment=\"UFFICI_HOME=/nope\"\n",
		filepath.Join(agents, "ai.uffici.companion.plist"):         "<key>UFFICI_HOME</key><string>/Users/a/a&amp;b</string>",
		filepath.Join(agents, "ai.uffici.companion.none.plist"):    "<dict></dict>",
	} {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	homes := ServiceUnitHomes("linux", user)
	slices.Sort(homes)
	if linux := strings.Join(homes, "|"); linux != `/home/a/.uffici|/home/a/100% "x"` {
		t.Errorf("linux: %q", linux)
	}
	if darwin := strings.Join(ServiceUnitHomes("darwin", user), "|"); darwin != "/Users/a/a&b" {
		t.Errorf("darwin: %q", darwin)
	}
	if got := ServiceUnitHomes("plan9", user); len(got) != 0 {
		t.Errorf("another system: %v", got)
	}
	if got := ServiceUnitHomes("linux", t.TempDir()); len(got) != 0 {
		t.Errorf("no unit folder: %v", got)
	}
}
