package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/setup"
)

const (
	cliAgentA = "e2a7f46c-aa42-48ec-ae37-a63815f4a700"
	cliAgentB = "5b3c1a2d-9e8f-4a7b-8c6d-0e1f2a3b4c5d"
	cliOrg    = "44ba097b-4e0a-4165-9dc3-aba24790df65"
)

// twoHomes is a user with two agents' homes and no $UFFICI_HOME.
func twoHomes(t *testing.T) (user, second string) {
	t.Helper()
	user = t.TempDir()
	t.Setenv("HOME", user)
	t.Setenv("UFFICI_HOME", "")
	second = filepath.Join(setup.ProfilesRoot(user), "archer")
	for home, id := range map[string]string{setup.DefaultHome(user): cliAgentA, second: cliAgentB} {
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		slug := "smith"
		if home == second {
			slug = "archer"
		}
		if err := setup.WriteAgentIdentity(home, setup.AgentIdentity{AgentID: id, Slug: slug, OrganizationID: cliOrg}); err != nil {
			t.Fatal(err)
		}
	}
	return user, second
}

// 🔴 A command that works on one home refuses a machine with several unless one
// is named (#3426 requirement 24).
func TestAOneHomeCommandNeedsAnAgentOnAMachineWithSeveral(t *testing.T) {
	twoHomes(t)
	for _, args := range [][]string{
		{"sign-in", "--print-command"},
		{"uninstall"},
		{"pair"},
		{"downgrade", "--dry-run"},
	} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != setup.ExitConfig || !strings.Contains(errOut.String(), "--agent") {
			t.Fatalf("%v: exit %d:\n%s%s", args, code, out.String(), errOut.String())
		}
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"sign-in", "--agent", "archer", "--home", "/x"}, &out, &errOut); code != setup.ExitConfig || !strings.Contains(errOut.String(), "not both") {
		t.Fatalf("--agent with --home: %d %s", code, errOut.String())
	}
}

func TestProfilesListsBothAgentsAndTheNotice(t *testing.T) {
	_, second := twoHomes(t)
	var out, errOut bytes.Buffer
	if code := run([]string{"profiles"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d:\n%s", code, errOut.String())
	}
	for _, want := range []string{"smith", "archer", cliAgentA, cliAgentB, second, "separate operating-system users"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("profiles lacks %q:\n%s", want, out.String())
		}
	}
	// The installer's question.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"profiles", "--check-install", "--version", "0.27.0"}, &out, &errOut); code != setup.ExitConfig || !strings.Contains(errOut.String(), setup.ProfilesSince) {
		t.Fatalf("an old program over two homes: %d %s", code, errOut.String())
	}
	if code := run([]string{"profiles", "--check-install", "--version", setup.ProfilesSince}, &out, &errOut); code != 0 {
		t.Fatalf("a new enough program: %d %s", code, errOut.String())
	}
}

// 🔴 A start or a sign-in stops while another home here is another
// organization's agent (requirement 16a).
func TestASignInStopsBesideAnotherOrganizationsAgent(t *testing.T) {
	_, second := twoHomes(t)
	if err := setup.WriteAgentIdentity(second, setup.AgentIdentity{AgentID: cliAgentB, Slug: "archer", OrganizationID: "0b0f7a52-26c4-4f0e-9d0f-5a9f3f6a7c21"}); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"sign-in", "--agent", "smith", "--print-command"}, &out, &errOut); code != setup.ExitConfig || !strings.Contains(errOut.String(), "uninstall --agent "+cliAgentB) {
		t.Fatalf("exit %d:\n%s", code, errOut.String())
	}
}

// Uninstalling one named agent with no terminal and no --yes removes nothing,
// and the machine's other agent is never in the plan (#3426 requirement 24).
func TestUninstallingOneAgentWithoutAnAnswerRemovesNothing(t *testing.T) {
	user, second := twoHomes(t)
	var out, errOut bytes.Buffer
	if code := run([]string{"uninstall", "--agent", "archer"}, &out, &errOut); code != setup.ExitConfig {
		t.Fatalf("exit %d:\n%s%s", code, out.String(), errOut.String())
	}
	if strings.Contains(out.String(), setup.DefaultHome(user)+string(filepath.Separator)) {
		t.Errorf("the plan names the other agent's home:\n%s", out.String())
	}
	for _, home := range []string{second, setup.DefaultHome(user)} {
		if _, err := os.Stat(filepath.Join(home, setup.AgentFile)); err != nil {
			t.Errorf("%s lost its agent: %v", home, err)
		}
	}
	if code := run([]string{"uninstall", "--agent", "archer", "extra"}, &out, &errOut); code != setup.ExitConfig {
		t.Errorf("an extra argument: exit %d", code)
	}
}

func TestTypedConfirmReadsOneLineFromTheTerminal(t *testing.T) {
	var out bytes.Buffer
	opened := func(text string) func() (io.ReadCloser, error) {
		return func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(text)), nil }
	}
	if line, ok := typedConfirm(opened("uninstall\n"), &out)("type it: "); !ok || line != "uninstall\n" || out.String() != "type it: " {
		t.Errorf("%q %v %q", line, ok, out.String())
	}
	if _, ok := typedConfirm(opened(""), &out)("p"); ok {
		t.Error("an empty terminal answered")
	}
	none := func() (io.ReadCloser, error) { return nil, errors.New("no terminal") }
	if _, ok := typedConfirm(none, &out)("p"); ok {
		t.Error("no terminal answered")
	}
}

func TestSocketAnswersOnlyWhenADaemonListens(t *testing.T) {
	if socketAnswers("") {
		t.Error("no path answered")
	}
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "w.sock")
	if socketAnswers(path) {
		t.Error("a missing socket answered")
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	if !socketAnswers(path) {
		t.Error("a listening socket did not answer")
	}
}

// The doctor over a machine with several agents names each by its agent.
func TestTheDoctorCoversEveryAgentOnTheMachine(t *testing.T) {
	twoHomes(t)
	t.Setenv("UFFICI_AGENTS_HOST", "fixture")
	var out, errOut bytes.Buffer
	_ = run([]string{"doctor"}, &out, &errOut)
	for _, want := range []string{"── smith (" + cliAgentA + ")", "── archer (" + cliAgentB + ")"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the doctor lacks %q:\n%s%s", want, out.String(), errOut.String())
		}
	}
}

// The version is the program's: answered on a machine with several agents, so
// install.sh can ask the installed program before it replaces it (#3426 review).
func TestTheVersionIsAnsweredOnAMachineWithSeveralAgents(t *testing.T) {
	twoHomes(t)
	var out, errOut bytes.Buffer
	if code := run([]string{"--version"}, &out, &errOut); code != setup.ExitOK || !strings.Contains(out.String(), "uffici") {
		t.Fatalf("exit %d:\n%s%s", code, out.String(), errOut.String())
	}
}

// Going back one release refuses a machine with several agents, before any
// home is chosen: the program they share would go back for all of them.
func TestADowngradeRefusesAMachineWithSeveralAgents(t *testing.T) {
	twoHomes(t)
	var out, errOut bytes.Buffer
	if code := run([]string{"downgrade", "--dry-run", "--agent", "archer"}, &out, &errOut); code != setup.ExitConfig || !strings.Contains(errOut.String(), "runs 2 agents that share one program") {
		t.Fatalf("exit %d:\n%s%s", code, out.String(), errOut.String())
	}
	if refusal := downgradeRefusal([]setup.ListedHome{{Path: "/one"}}); refusal != "" {
		t.Fatalf("one home refused: %s", refusal)
	}
}

// `uffici upgrade --check`'s "an upgrade exists" is its answer on every home,
// never a home that did not finish.
func TestAnUpgradeCheckCountsAnAvailableUpgradeAsItsAnswer(t *testing.T) {
	for _, c := range []struct {
		check                bool
		code                 int
		didNotFinish, exists bool
	}{
		{true, setup.ExitUpgradeAvailable, false, true},
		{true, setup.ExitOK, false, false},
		{true, setup.ExitFailed, true, false},
		{false, setup.ExitUpgradeAvailable, true, false},
		{false, setup.ExitOK, false, false},
	} {
		if didNotFinish, exists := upgradeOutcome(c.check, c.code); didNotFinish != c.didNotFinish || exists != c.exists {
			t.Fatalf("check %v code %d: %v %v", c.check, c.code, didNotFinish, exists)
		}
	}
}

// A check that could not read some homes installed nothing, so its summary
// never says the others moved to the new version.
func TestAnUpgradeCheckSummaryNeverSaysTheOthersMoved(t *testing.T) {
	checked := upgradeSummary(true, 1, 2, []string{"smith"})
	if strings.Contains(checked, "run the new version") || !strings.Contains(checked, "could not be checked") {
		t.Fatalf("check: %q", checked)
	}
	if moved := upgradeSummary(false, 1, 2, []string{"smith"}); !strings.Contains(moved, "the others run the new version") {
		t.Fatalf("upgrade: %q", moved)
	}
}

// An unreadable list of homes is never an empty machine: a sign-in stops
// rather than pass the organization rule over nothing (#3426 review).
func TestASignInStopsWhenTheHomesCannotBeListed(t *testing.T) {
	user, second := twoHomes(t)
	if err := os.WriteFile(filepath.Join(setup.ProfilesRoot(user), setup.ElsewhereFile), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"sign-in", "--home", second, "--print-command"}, &out, &errOut); code != setup.ExitConfig || !strings.Contains(errOut.String(), "cannot list this machine's homes") {
		t.Fatalf("exit %d:\n%s%s", code, out.String(), errOut.String())
	}
}

// Setup's paired answer is judged before its key is written: a previewed code
// takes only its own agent; a typed code goes through the machine's rules, and
// what passed is the agent the home will name.
func TestSetupJudgesThePairedAgentBeforeTheKeyIsWritten(t *testing.T) {
	user, second := twoHomes(t)
	named := &setup.AgentIdentity{}
	previewed := pairedAcceptor(&setup.AgentIdentity{AgentID: cliAgentB}, setup.PairedCheck{}, named)
	if err := previewed(cliAgentA, "smith", cliOrg); err == nil || !strings.Contains(err.Error(), "not the agent this command was for") {
		t.Fatalf("another agent's key: %v", err)
	}
	if err := previewed(cliAgentB, "archer", cliOrg); err != nil {
		t.Fatalf("the previewed agent: %v", err)
	}
	typed := pairedAcceptor(nil, setup.PairedCheck{UserHome: user, GOOS: "linux", UnitHomes: []string{}, Home: second}, named)
	if err := typed(cliAgentA, "smith", cliOrg); err == nil || !strings.Contains(err.Error(), "belongs to agent") {
		t.Fatalf("a key for another home's agent: %v", err)
	}
	if err := typed(cliAgentB, "archer", cliOrg); err != nil || named.AgentID != cliAgentB {
		t.Fatalf("its own home: %v, %+v", err, named)
	}
}
