package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/created"
)

// commandLog is a Runner that records every command and runs none; a command
// whose words hold `failing` answers an error (a unit that is not active).
type commandLog struct {
	calls   [][]string
	failing string
}

func (c *commandLog) Run(_ context.Context, name string, args ...string) (string, error) {
	c.calls = append(c.calls, append([]string{name}, args...))
	if c.failing != "" && strings.Contains(strings.Join(c.calls[len(c.calls)-1], " "), c.failing) {
		return "", errors.New("exit status 3")
	}
	return "", nil
}

func (c *commandLog) Stdout(ctx context.Context, name string, args ...string) (string, error) {
	return c.Run(ctx, name, args...)
}

// uninstallRig is a person's home directory holding one companion home set up
// the way `uffici setup` lays it out today: every directory it created marked.
type uninstallRig struct {
	user, home, program, unit string
	runner                    *commandLog
	out                       *bytes.Buffer
	steps                     int
	stopped                   int
}

const conversationFolder = "3e1f5a7c-2b4d-4c6e-8f0a-1b3d5e7f9a2c"

func newUninstallRig(t *testing.T) *uninstallRig {
	t.Helper()
	user := t.TempDir()
	r := &uninstallRig{user: user, home: filepath.Join(user, ".uffici"), runner: &commandLog{}, out: &bytes.Buffer{}}
	for _, dir := range []string{
		filepath.Join(r.home, PluginsDir, "uffici-for-acp-codex", "1.0.0"),
		filepath.Join(r.home, PluginDataDir, "uffici-for-acp-codex", "home"),
		filepath.Join(r.home, "instances", "codex"),
		filepath.Join(r.home, "workspace", "conversations", conversationFolder),
		filepath.Join(r.home, "workspace", "files"),
	} {
		mustDo(t, created.MkdirAll(dir, 0o700, r.home))
	}
	for name, body := range map[string]string{
		"agent-key": "key", "wire-token": "token", "instance-id": "id", RecordFile: "{}", PolicyFile: "{}",
		"state/plugin-status.json":                                      "{}",
		"instances/codex/.codex/auth.json":                              "signed-in",
		"workspace/conversations/" + conversationFolder + "/report.pdf": "x",
	} {
		path := filepath.Join(r.home, filepath.FromSlash(name))
		mustDo(t, os.MkdirAll(filepath.Dir(path), 0o700))
		mustDo(t, os.WriteFile(path, []byte(body), 0o600))
	}
	r.program = filepath.Join(user, ".local", "bin", "uffici")
	mustDo(t, os.MkdirAll(filepath.Dir(r.program), 0o700))
	mustDo(t, os.WriteFile(r.program, []byte("#!/bin/sh\n"), 0o700))
	r.unit = filepath.Join(user, "Library", "LaunchAgents", ServiceLabel+".plist")
	mustDo(t, os.MkdirAll(filepath.Dir(r.unit), 0o700))
	mustDo(t, os.WriteFile(r.unit, []byte(LaunchdPlist(r.program, DefaultGatewayURL, r.home, LogSettings{})), 0o600))
	return r
}

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (r *uninstallRig) options() UninstallOptions {
	return UninstallOptions{
		Home: r.home, UserHome: r.user, Workspace: filepath.Join(r.home, "workspace"),
		Executable: r.program, GOOS: "darwin", UID: "501", Yes: true, Out: r.out, Runner: r.runner,
		PluginStep:    func(context.Context) error { r.steps++; return nil },
		StopPlugin:    func() { r.stopped++ },
		DaemonRunning: func() bool { return false },
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// The whole home, the service and the program go; the plugin's own clean-up
// runs first, and nothing is left running.
func TestUninstallRemovesAMarkedHomeWhole(t *testing.T) {
	r := newUninstallRig(t)
	if err := Uninstall(context.Background(), r.options()); err != nil {
		t.Fatalf("%v\n%s", err, r.out)
	}
	for _, path := range []string{r.home, r.unit, r.program} {
		if exists(path) {
			t.Fatalf("%s is still there\n%s", path, r.out)
		}
	}
	if r.steps != 1 || r.stopped != 1 {
		t.Fatalf("plugin step %d, plugin stop %d", r.steps, r.stopped)
	}
	if len(r.runner.calls) != 1 || r.runner.calls[0][1] != "bootout" {
		t.Fatalf("service commands %v", r.runner.calls)
	}
	text := r.out.String()
	for _, want := range []string{"It will remove:", "still valid on Uffici until you rotate it", "an approved command or an extra write folder"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the output says no %q:\n%s", want, text)
		}
	}
}

// An uninstalled agent stops counting on this machine (#3426): its agent.json
// goes with the home, so a different agent may be set up after it.
func TestUninstallRemovesTheHomesAgentFile(t *testing.T) {
	r := newUninstallRig(t)
	mustDo(t, WriteAgentIdentity(r.home, AgentIdentity{AgentID: agentA, Slug: "smith", OrganizationID: otherOrg}))
	if err := Uninstall(context.Background(), r.options()); err != nil {
		t.Fatalf("%v\n%s", err, r.out)
	}
	if exists(r.home) || exists(filepath.Join(r.home, AgentFile)) {
		t.Fatalf("the agent file stayed\n%s", r.out)
	}
	homes, err := ListHomes(HomeSources{UserHome: r.user, GOOS: "linux", UnitHomes: []string{}})
	if err != nil || len(homes) != 0 {
		t.Fatalf("homes after the uninstall: %+v, %v", homes, err)
	}
	check := PairedCheck{UserHome: r.user, GOOS: "linux", GatewayURL: choiceGateway, UnitHomes: []string{}, Home: DefaultHome(r.user)}
	if _, err := CheckPairedAgent(check, agentB, "archer", orgOne); err != nil {
		t.Fatalf("a different agent after the uninstall: %v", err)
	}
}

// 🔴 A directory without this home's marker is never removed, and is named.
func TestUninstallLeavesAndNamesWhatItDidNotCreate(t *testing.T) {
	r := newUninstallRig(t)
	person := filepath.Join(r.home, "notes")
	mustDo(t, os.MkdirAll(person, 0o700))
	mustDo(t, os.WriteFile(filepath.Join(person, "mine.txt"), []byte("x"), 0o600))
	other := filepath.Join(r.home, "elsewhere")
	mustDo(t, os.MkdirAll(other, 0o700))
	mustDo(t, created.Mark(other, filepath.Join(r.user, "another-home")))
	if err := Uninstall(context.Background(), r.options()); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(person, "mine.txt"), other, r.home} {
		if !exists(path) {
			t.Fatalf("%s was removed", path)
		}
	}
	if exists(filepath.Join(r.home, "agent-key")) || exists(filepath.Join(r.home, "instances")) {
		t.Fatal("the companion's own entries stayed")
	}
	for _, want := range []string{person + " — not the companion's", other + " — not the companion's", r.home + " — it still holds"} {
		if !strings.Contains(r.out.String(), want) {
			t.Fatalf("not named: %q\n%s", want, r.out)
		}
	}
}

// A workspace a person named keeps their file and itself; only the companion's
// marked folders in it go.
func TestUninstallKeepsANamedWorkspace(t *testing.T) {
	r := newUninstallRig(t)
	named := filepath.Join(r.user, "work")
	mustDo(t, os.MkdirAll(named, 0o700))
	// 🔴 Even marked for this home (an older companion marked one it created),
	// a named workspace is never removed whole.
	mustDo(t, created.Mark(named, r.home))
	mustDo(t, os.WriteFile(filepath.Join(named, "plan.md"), []byte("x"), 0o600))
	mustDo(t, created.MkdirAll(filepath.Join(named, "conversations"), 0o700, r.home))
	mustDo(t, os.MkdirAll(filepath.Join(named, "conversations", conversationFolder), 0o700))
	mustDo(t, os.MkdirAll(filepath.Join(named, "files"), 0o700))
	options := r.options()
	options.Workspace, options.WorkspaceNamed = named, true
	if err := Uninstall(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(named, "conversations")) {
		t.Fatal("the marked conversations folder stayed")
	}
	for _, path := range []string{filepath.Join(named, "plan.md"), filepath.Join(named, "files")} {
		if !exists(path) {
			t.Fatalf("%s was removed", path)
		}
	}
	if !strings.Contains(r.out.String(), named+" — the workspace you named") || !strings.Contains(r.out.String(), filepath.Join(named, "files")+" — not created by the companion") {
		t.Fatalf("the named workspace is not named:\n%s", r.out)
	}
}

// The program stays while another home uses it, or when the installer did not
// put it there; the other home is untouched.
func TestUninstallKeepsTheProgramForAnotherHomeOrPath(t *testing.T) {
	r := newUninstallRig(t)
	second := filepath.Join(r.user, ".uffici-profiles", "archer")
	mustDo(t, os.MkdirAll(second, 0o700))
	mustDo(t, os.WriteFile(filepath.Join(second, "agent-key"), []byte("k"), 0o600))
	if err := Uninstall(context.Background(), r.options()); err != nil {
		t.Fatal(err)
	}
	if !exists(r.program) || !exists(filepath.Join(second, "agent-key")) {
		t.Fatal("the program or the second home was removed")
	}
	if !strings.Contains(r.out.String(), "1 other companion home(s) on this machine still use it") {
		t.Fatalf("not said:\n%s", r.out)
	}

	r = newUninstallRig(t)
	elsewhere := filepath.Join(r.user, "bin", "uffici")
	mustDo(t, os.MkdirAll(filepath.Dir(elsewhere), 0o700))
	mustDo(t, os.WriteFile(elsewhere, []byte("x"), 0o700))
	options := r.options()
	options.Executable = elsewhere
	if err := Uninstall(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	if !exists(elsewhere) || !strings.Contains(r.out.String(), elsewhere+" — not the program the installer put in") {
		t.Fatalf("a program at another path:\n%s", r.out)
	}
}

// With no terminal and no --yes, or a wrong word, nothing is removed; a typed
// word goes ahead.
func TestUninstallAsksFirst(t *testing.T) {
	r := newUninstallRig(t)
	options := r.options()
	options.Yes = false
	if err := Uninstall(context.Background(), options); !errors.Is(err, ErrUninstallRefused) {
		t.Fatalf("no terminal answered %v", err)
	}
	options.Confirm = func(string) (string, bool) { return "yes\n", true }
	if err := Uninstall(context.Background(), options); !errors.Is(err, ErrUninstallRefused) {
		t.Fatalf("a wrong word answered %v", err)
	}
	if !exists(filepath.Join(r.home, "agent-key")) || !exists(r.unit) || len(r.runner.calls) != 0 || r.steps != 0 {
		t.Fatal("something was removed or run before the confirmation")
	}
	options.Confirm = func(string) (string, bool) { return UninstallConfirmWord + "\n", true }
	if err := Uninstall(context.Background(), options); err != nil || exists(r.home) {
		t.Fatalf("the typed word: %v, home left %v", err, exists(r.home))
	}
}

// A companion started by hand that still serves the home stops the uninstall
// after the service, before anything of the home is removed.
func TestUninstallStopsForADaemonStillRunning(t *testing.T) {
	r := newUninstallRig(t)
	options := r.options()
	options.DaemonRunning = func() bool { return true }
	if err := Uninstall(context.Background(), options); !errors.Is(err, ErrUninstallRefused) {
		t.Fatalf("answered %v", err)
	}
	if !exists(filepath.Join(r.home, "agent-key")) || r.steps != 0 {
		t.Fatal("the home was touched while a companion still served it")
	}
	if !strings.Contains(r.out.String(), "The service "+ServiceLabel+" was stopped and removed") {
		t.Fatalf("the refusal hides that the service was removed:\n%s", r.out)
	}
}

// 🔴 A companion started by hand — answering while the home's service is not
// active — is refused BEFORE anything changes: the unit is only asked about.
func TestUninstallRefusesAHandStartedCompanionBeforeTouchingTheService(t *testing.T) {
	r := newUninstallRig(t)
	r.runner.failing = "print"
	options := r.options()
	options.DaemonRunning = func() bool { return true }
	if err := Uninstall(context.Background(), options); !errors.Is(err, ErrUninstallRefused) {
		t.Fatalf("answered %v", err)
	}
	if !exists(r.unit) || r.stopped != 0 || r.steps != 0 || !exists(filepath.Join(r.home, "agent-key")) {
		t.Fatal("something changed before the refusal")
	}
	if len(r.runner.calls) != 1 || r.runner.calls[0][1] != "print" {
		t.Fatalf("the service manager was asked %v", r.runner.calls)
	}
	if !strings.Contains(r.out.String(), "Nothing was removed.") {
		t.Fatalf("the refusal does not say nothing changed:\n%s", r.out)
	}
}

// In a workspace a person named, a `conversations/` they made is kept with their
// file in it; only the conversation folders the companion made and marked go.
func TestUninstallRemovesOnlyTheCompanionsFoldersInsideAPersonsFolder(t *testing.T) {
	r := newUninstallRig(t)
	named := filepath.Join(r.user, "work")
	conversations := filepath.Join(named, "conversations")
	mustDo(t, os.MkdirAll(conversations, 0o700))
	mustDo(t, os.WriteFile(filepath.Join(conversations, "notes.md"), []byte("x"), 0o600))
	mustDo(t, os.MkdirAll(filepath.Join(conversations, "mine"), 0o700))
	ours := filepath.Join(conversations, conversationFolder)
	mustDo(t, os.MkdirAll(ours, 0o700))
	mustDo(t, created.Mark(ours, r.home))
	options := r.options()
	options.Workspace, options.WorkspaceNamed = named, true
	if err := Uninstall(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	if exists(ours) {
		t.Fatal("the companion's conversation folder stayed")
	}
	for _, path := range []string{filepath.Join(conversations, "notes.md"), filepath.Join(conversations, "mine"), named} {
		if !exists(path) {
			t.Fatalf("%s was removed", path)
		}
	}
}

// The service unit is removed only when it names this home; a plugin step that
// fails is said and the uninstall goes on; Linux stops and disables its unit.
func TestUninstallServiceAndPluginStep(t *testing.T) {
	r := newUninstallRig(t)
	mustDo(t, os.WriteFile(r.unit, []byte(LaunchdPlist(r.program, DefaultGatewayURL, "/elsewhere", LogSettings{})), 0o600))
	options := r.options()
	options.PluginStep = func(context.Context) error { return errors.New("exit status 3") }
	if err := Uninstall(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	if !exists(r.unit) || len(r.runner.calls) != 0 {
		t.Fatal("another home's service was removed")
	}
	if !strings.Contains(r.out.String(), "did not complete (it failed); going on") || strings.Contains(r.out.String(), "exit status 3") {
		t.Fatalf("the step's failure is not said:\n%s", r.out)
	}

	r = newUninstallRig(t)
	unit := filepath.Join(r.user, ".config", "systemd", "user", ServiceLabel+".service")
	mustDo(t, os.MkdirAll(filepath.Dir(unit), 0o700))
	mustDo(t, os.WriteFile(unit, []byte(SystemdUnit(r.program, DefaultGatewayURL, r.home, LogSettings{})), 0o600))
	options = r.options()
	options.GOOS = "linux"
	options.PluginStep = func(context.Context) error { return ErrNoUninstallStep }
	if err := Uninstall(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	if exists(unit) || len(r.runner.calls) != 2 || r.runner.calls[0][2] != "disable" {
		t.Fatalf("the systemd unit: exists %v, calls %v", exists(unit), r.runner.calls)
	}
	if _, err := planUninstall(UninstallOptions{Home: filepath.Join(r.user, "absent")}); err == nil {
		t.Fatal("an absent home was planned")
	}
}
