package setup

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const choiceGateway = "https://agents.example"

// confinedHome is a home of agent id running a confined plugin.
func confinedHome(t *testing.T, home, agentID, slug, org string, confines bool) {
	t.Helper()
	writeHome(t, home, "", "")
	mustDo(t, WriteAgentIdentity(home, AgentIdentity{AgentID: agentID, Slug: slug, OrganizationID: org}))
	mustDo(t, WriteRecord(home, Record{
		ManifestVersion: 2, Plugin: "kit", Harness: "example", GatewayURL: choiceGateway, Service: true,
		PluginPath: filepath.Join(home, "plugin"), DataDir: filepath.Join(home, "data"), InstanceHome: filepath.Join(home, "instance"),
		PluginSource: PluginSourceRelease, RunStep: &PluginStep{Command: []string{"node", "main.js"}},
		PluginFacts: &PluginFacts{ConfinesCommands: confines, DenyRoots: []string{}},
	}))
}

type choiceRig struct {
	user     string
	opts     ChooseHomeOptions
	out      *bytes.Buffer
	previews int
	asked    []string
}

func newChoiceRig(t *testing.T, preview PairingPreview) *choiceRig {
	t.Helper()
	r := &choiceRig{user: t.TempDir(), out: &bytes.Buffer{}}
	r.opts = ChooseHomeOptions{
		UserHome: r.user, GOOS: "linux", Resolved: DefaultHome(r.user), GatewayURL: choiceGateway,
		Plugin: "acp", UnitHomes: []string{},
		Preview: func(context.Context) (PairingPreview, PreviewOutcome, string) {
			r.previews++
			return preview, PreviewOK, ""
		},
		Confirm: func(q string) (bool, bool) { r.asked = append(r.asked, q); return false, false },
	}
	return r
}

func (r *choiceRig) choose(t *testing.T) (HomeChoice, error) {
	t.Helper()
	return ChooseHome(context.Background(), r.opts, r.out)
}

var previewB = PairingPreview{AgentID: agentB, AgentSlug: "archer", OrganizationID: orgOne}

func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	mustDo(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		files[path] = string(raw)
		return err
	}))
	return files
}

func TestTheFirstAgentGetsTheDefaultHome(t *testing.T) {
	r := newChoiceRig(t, previewB)
	choice, err := r.choose(t)
	if err != nil || choice.Home != DefaultHome(r.user) || !choice.New || choice.RequireConfined {
		t.Fatalf("%+v, %v", choice, err)
	}
	if choice.Identity == nil || choice.Identity.OrganizationID != orgOne {
		t.Fatalf("identity: %+v", choice.Identity)
	}
}

// 🔴 A line for agent B on a machine whose default home is agent A's creates B
// its own home and leaves A's byte-identical; a second line repairs B's.
func TestASecondAgentGetsItsOwnHomeAndTheFirstIsUntouched(t *testing.T) {
	r := newChoiceRig(t, previewB)
	confinedHome(t, DefaultHome(r.user), agentA, "smith", orgOne, true)
	before := snapshot(t, DefaultHome(r.user))
	choice, err := r.choose(t)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(ProfilesRoot(r.user), "archer")
	if choice.Home != want || !choice.New || !choice.RequireConfined {
		t.Fatalf("%+v", choice)
	}
	// What setup does once paired: the home is B's.
	confinedHome(t, want, agentB, "archer", orgOne, true)
	after := snapshot(t, DefaultHome(r.user))
	if len(before) != len(after) {
		t.Fatalf("agent A's home changed: %v -> %v", before, after)
	}
	for path, text := range before {
		if after[path] != text {
			t.Fatalf("%s changed", path)
		}
	}
	again, err := r.choose(t)
	if err != nil || again.Home != want || again.New {
		t.Fatalf("the repair: %+v, %v", again, err)
	}
	if len(r.asked) != 0 {
		t.Fatalf("a repair asked %v", r.asked)
	}
}

// The lookup is by agent id: a folder named after B that belongs to A is
// never B's home.
func TestAFolderNamedAfterTheAgentButHeldByAnotherIsNotItsHome(t *testing.T) {
	r := newChoiceRig(t, previewB)
	confinedHome(t, DefaultHome(r.user), agentA, "smith", orgOne, true)
	confinedHome(t, filepath.Join(ProfilesRoot(r.user), "archer"), "9d8c7b6a-5f4e-4d3c-8b2a-1f0e9d8c7b6a", "archer", orgOne, true)
	choice, err := r.choose(t)
	if err != nil || choice.Home != filepath.Join(ProfilesRoot(r.user), "archer-2") {
		t.Fatalf("%+v, %v", choice, err)
	}
}

func TestTheTakeoverQuestionIsAskedOnTheTerminalAndYesDoesNotAnswerIt(t *testing.T) {
	elsewhere := previewB
	elsewhere.InstalledElsewhere = true
	// No terminal, no --take-over: refused.
	r := newChoiceRig(t, elsewhere)
	if _, err := r.choose(t); err == nil || !strings.Contains(err.Error(), "--take-over") {
		t.Fatalf("no terminal: %v", err)
	}
	if !strings.Contains(r.out.String(), "uffici uninstall --agent "+agentB) {
		t.Fatalf("the question names no uninstall:\n%s", r.out.String())
	}
	// Answered no.
	r.opts.Confirm = func(string) (bool, bool) { return false, true }
	if _, err := r.choose(t); err == nil {
		t.Fatal("a no went ahead")
	}
	// Answered yes, and --take-over.
	r.opts.Confirm = func(string) (bool, bool) { return true, true }
	if _, err := r.choose(t); err != nil {
		t.Fatalf("a yes: %v", err)
	}
	r.opts.Confirm = nil
	r.opts.TakeOver = true
	if _, err := r.choose(t); err != nil {
		t.Fatalf("--take-over: %v", err)
	}
	// A repair asks nothing.
	confinedHome(t, DefaultHome(r.user), agentB, "archer", orgOne, true)
	r.opts.TakeOver = false
	r.opts.Confirm = func(q string) (bool, bool) { t.Fatalf("a repair asked %q", q); return false, false }
	if _, err := r.choose(t); err != nil {
		t.Fatalf("the repair: %v", err)
	}
}

func TestASecondHomeIsRefusedUnlessEveryRuleAllowsIt(t *testing.T) {
	cases := map[string]func(r *choiceRig){
		"another home's plugin does not confine": func(r *choiceRig) {
			confinedHome(t, DefaultHome(r.user), agentA, "smith", orgOne, false)
		},
		"the new plugin is not its own process": func(r *choiceRig) {
			confinedHome(t, DefaultHome(r.user), agentA, "smith", orgOne, true)
			r.opts.Plugin = ""
		},
		"another organization": func(r *choiceRig) {
			confinedHome(t, DefaultHome(r.user), agentA, "smith", "0b0f7a52-26c4-4f0e-9d0f-5a9f3f6a7c21", true)
		},
		"another gateway": func(r *choiceRig) {
			confinedHome(t, DefaultHome(r.user), agentA, "smith", orgOne, true)
			r.opts.GatewayURL = "https://agents.other.example"
		},
		"a home it cannot identify": func(r *choiceRig) {
			writeHome(t, DefaultHome(r.user), "", "")
		},
		"a home listed only in elsewhere.json, unconfined": func(r *choiceRig) {
			home := filepath.Join(t.TempDir(), "far")
			confinedHome(t, home, agentA, "smith", orgOne, false)
			mustDo(t, RememberElsewhere(r.user, home))
		},
		"a home found only through a unit, unconfined": func(r *choiceRig) {
			home := filepath.Join(t.TempDir(), "unit")
			confinedHome(t, home, agentA, "smith", orgOne, false)
			r.opts.UnitHomes = []string{home}
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			r := newChoiceRig(t, previewB)
			arrange(r)
			if choice, err := r.choose(t); err == nil {
				t.Fatalf("a second home was allowed: %+v", choice)
			}
			if _, err := os.Stat(filepath.Join(ProfilesRoot(r.user), "archer")); err == nil {
				t.Fatal("a refused home was created")
			}
		})
	}
}

// The organization rule never refuses a repair.
func TestARepairIsNotRefusedByTheOrganizationRule(t *testing.T) {
	r := newChoiceRig(t, previewB)
	confinedHome(t, DefaultHome(r.user), agentA, "smith", "0b0f7a52-26c4-4f0e-9d0f-5a9f3f6a7c21", true)
	confinedHome(t, filepath.Join(ProfilesRoot(r.user), "archer"), agentB, "archer", orgOne, true)
	if choice, err := r.choose(t); err != nil || choice.New {
		t.Fatalf("%+v, %v", choice, err)
	}
}

func TestAHomeThatPredatesAgentJSONIsIdentifiedByItsKey(t *testing.T) {
	r := newChoiceRig(t, previewB)
	confinedHome(t, DefaultHome(r.user), agentB, "archer", orgOne, true)
	mustDo(t, os.Remove(filepath.Join(DefaultHome(r.user), AgentFile)))
	r.opts.Identify = func(_ context.Context, home string) (AgentIdentity, bool) {
		return AgentIdentity{AgentID: agentB, Slug: "archer", OrganizationID: orgOne}, home == DefaultHome(r.user)
	}
	choice, err := r.choose(t)
	if err != nil || choice.Home != DefaultHome(r.user) || choice.New {
		t.Fatalf("%+v, %v", choice, err)
	}
	if identity, err := ReadAgentIdentity(DefaultHome(r.user)); err != nil || identity.AgentID != agentB {
		t.Fatalf("not recorded: %+v, %v", identity, err)
	}
}

func TestAnOlderGatewayPairsAsBeforeOnlyOnAMachineWithOneHome(t *testing.T) {
	r := newChoiceRig(t, previewB)
	r.opts.Preview = func(context.Context) (PairingPreview, PreviewOutcome, string) {
		return PairingPreview{}, PreviewUnsupported, ""
	}
	if choice, err := r.choose(t); err != nil || choice.Home != DefaultHome(r.user) || choice.Identity != nil {
		t.Fatalf("no home: %+v, %v", choice, err)
	}
	// 🔴 One home is enough to refuse (requirement 6): the code may be another
	// agent's, and pairing into that home would replace its key.
	confinedHome(t, DefaultHome(r.user), agentA, "smith", orgOne, true)
	before := snapshot(t, DefaultHome(r.user))
	if _, err := r.choose(t); err == nil || !strings.Contains(err.Error(), "older") {
		t.Fatalf("one home: %v", err)
	}
	if after := snapshot(t, DefaultHome(r.user)); !maps.Equal(before, after) {
		t.Fatal("the home changed")
	}
	confinedHome(t, filepath.Join(ProfilesRoot(r.user), "archer"), agentB, "archer", orgOne, true)
	if _, err := r.choose(t); err == nil || !strings.Contains(err.Error(), "older") {
		t.Fatalf("two homes: %v", err)
	}
}

// A home a first setup left empty is still no home to an older gateway.
func TestAnOlderGatewayPairsIntoAnEmptyFirstHome(t *testing.T) {
	r := newChoiceRig(t, previewB)
	r.opts.Preview = func(context.Context) (PairingPreview, PreviewOutcome, string) {
		return PairingPreview{}, PreviewUnsupported, ""
	}
	mustDo(t, os.MkdirAll(DefaultHome(r.user), 0o700))
	if choice, err := r.choose(t); err != nil || choice.Home != DefaultHome(r.user) {
		t.Fatalf("%+v, %v", choice, err)
	}
}

// --home never makes a second home for an agent that already has one here.
func TestANamedHomeForAnAgentSetUpElsewhereIsRefused(t *testing.T) {
	r := newChoiceRig(t, previewB)
	confinedHome(t, DefaultHome(r.user), agentB, "archer", orgOne, true)
	home := filepath.Join(t.TempDir(), "named")
	r.opts.Home, r.opts.Resolved = home, home
	if _, err := r.choose(t); err == nil || !strings.Contains(err.Error(), "already set up on this machine in "+DefaultHome(r.user)) {
		t.Fatalf("%v", err)
	}
	if exists(home) {
		t.Fatal("a second home was made")
	}
}

// A named home holding a key from before agent.json is never paired into unless
// the key names this code's agent: an unidentified key, or another agent's, is kept.
func TestANamedHomeWithAKeyNobodyIdentifiedIsRefused(t *testing.T) {
	for _, identified := range []string{"", agentA, agentB} {
		r := newChoiceRig(t, previewB)
		home := filepath.Join(t.TempDir(), "named")
		mustDo(t, os.MkdirAll(home, 0o700))
		mustDo(t, os.WriteFile(filepath.Join(home, "agent-key"), []byte("uffici_old\n"), 0o600))
		r.opts.Home, r.opts.Resolved = home, home
		if identified != agentB {
			// Listed by its service; its own agent's home is named only by --home.
			r.opts.UnitHomes = []string{home}
		}
		if identified != "" {
			r.opts.Identify = func(context.Context, string) (AgentIdentity, bool) {
				return AgentIdentity{AgentID: identified, Slug: "old", OrganizationID: orgOne}, true
			}
		}
		before := snapshot(t, home)
		choice, err := r.choose(t)
		if identified == agentB {
			if err != nil || choice.Home != home {
				t.Fatalf("its own key: %+v, %v", choice, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "nothing was paired") {
			t.Fatalf("identified %q: %+v, %v", identified, choice, err)
		}
		if identified == "" {
			if after := snapshot(t, home); len(after) != len(before) {
				t.Fatalf("the home changed: %v", after)
			}
		}
	}
}

// A repair beside another home installs only a plugin that confines (requirement 16).
func TestARepairBesideAnotherHomeRequiresConfinement(t *testing.T) {
	r := newChoiceRig(t, previewB)
	confinedHome(t, DefaultHome(r.user), agentA, "smith", orgOne, true)
	confinedHome(t, filepath.Join(ProfilesRoot(r.user), "archer"), agentB, "archer", orgOne, true)
	choice, err := r.choose(t)
	if err != nil || choice.New || !choice.RequireConfined {
		t.Fatalf("%+v, %v", choice, err)
	}
	alone := newChoiceRig(t, previewB)
	confinedHome(t, DefaultHome(alone.user), agentB, "archer", orgOne, true)
	if choice, err := alone.choose(t); err != nil || choice.RequireConfined {
		t.Fatalf("alone: %+v, %v", choice, err)
	}
}

func TestAnUnknownCodeAndAnUnreachableGatewayPairNothing(t *testing.T) {
	for outcome, want := range map[PreviewOutcome]string{PreviewNotFound: "not valid any more", PreviewUnavailable: "could not say"} {
		r := newChoiceRig(t, previewB)
		r.opts.Preview = func(context.Context) (PairingPreview, PreviewOutcome, string) { return PairingPreview{}, outcome, "" }
		if _, err := r.choose(t); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%d: %v", outcome, err)
		}
	}
}

func TestANamedHomeOfAnotherAgentIsRefused(t *testing.T) {
	r := newChoiceRig(t, previewB)
	home := filepath.Join(t.TempDir(), "named")
	confinedHome(t, home, agentA, "smith", orgOne, true)
	r.opts.Home, r.opts.Resolved = home, home
	if _, err := r.choose(t); err == nil || !strings.Contains(err.Error(), "belongs to agent") {
		t.Fatalf("%v", err)
	}
}

func TestASymlinkedProfileIsRefusedBySetup(t *testing.T) {
	r := newChoiceRig(t, previewB)
	target := t.TempDir()
	mustDo(t, os.MkdirAll(ProfilesRoot(r.user), 0o700))
	mustDo(t, os.Symlink(target, filepath.Join(ProfilesRoot(r.user), "linked")))
	if _, err := r.choose(t); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("%v", err)
	}
	if r.previews != 0 {
		t.Fatal("a refused machine was previewed")
	}
}

// 🔴 Once its key is in, the home names its agent, and a home outside the
// default and the profiles is listed for every later command (#3426).
func TestSetupNamesTheHomesAgentAndListsAHomeElsewhere(t *testing.T) {
	r := newRig(t, goodManifest(), false)
	r.opts.NoService = true
	r.opts.CompanionHome = filepath.Join(t.TempDir(), "far")
	r.opts.Agent = &AgentIdentity{AgentID: agentB, Slug: "archer", OrganizationID: orgOne}
	if code := Run(context.Background(), r.opts, r.out); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	if identity, err := ReadAgentIdentity(r.opts.CompanionHome); err != nil || identity.AgentID != agentB {
		t.Fatalf("agent.json: %+v, %v", identity, err)
	}
	listed, err := ReadElsewhere(r.opts.UserHome)
	if err != nil || len(listed) != 1 {
		t.Fatalf("elsewhere.json: %v, %v", listed, err)
	}
	// A refused pairing writes neither.
	r2 := newRig(t, goodManifest(), false)
	r2.opts.NoService = true
	r2.opts.Agent = &AgentIdentity{AgentID: agentB, Slug: "archer", OrganizationID: orgOne}
	r2.opts.Pair = func(context.Context) int { return ExitFailed }
	if code := Run(context.Background(), r2.opts, r2.out); code == ExitOK {
		t.Fatal("a failed pairing went on")
	}
	if _, err := ReadAgentIdentity(r2.opts.CompanionHome); err == nil {
		t.Fatal("a home whose pairing failed was named")
	}
}

// A plugin that runs inside its harness confines nothing: beside another home it is
// refused through Run, before anything is paired (a repair included).
func TestAPluginInsideItsHarnessIsRefusedBesideAnotherHome(t *testing.T) {
	for _, beside := range []bool{false, true} {
		r := newRig(t, goodManifest(), false)
		r.opts.NoService = true
		r.opts.RequireConfined = beside
		code := Run(context.Background(), r.opts, r.out)
		if beside != (r.paired == 0) || beside != (code == ExitConfig) {
			t.Fatalf("beside %v: exit %d, paired %d:\n%s", beside, code, r.paired, r.out)
		}
		if beside && !strings.Contains(r.out.String(), "Nothing was paired") {
			t.Fatalf("the refusal does not say nothing was paired:\n%s", r.out)
		}
	}
}

// A new plugin that does not confine its commands is refused before any code
// is spent when another home shares this user.
func TestAnUnconfinedPluginIsRefusedBesideAnotherHome(t *testing.T) {
	for _, confines := range []bool{false, true} {
		r := newPluginRig(t)
		r.manifest["confinesCommands"] = confines
		r.writeSource()
		r.opts.RequireConfined = true
		r.opts.NoService = true
		code := Run(context.Background(), r.opts, r.out)
		paired := slices.Contains(r.events, "pair")
		if confines != paired {
			t.Fatalf("confines %v: exit %d, paired %v:\n%s", confines, code, paired, r.out)
		}
	}
}

// 🔴 A second agent's setup that stopped before pairing (a declined notice, a
// failed preflight or pairing) leaves a folder holding only its caches. The
// next run for the same agent is not refused, takes the same folder again, and
// no command counts the folder as an agent.
func TestASetupThatStoppedBeforePairingDoesNotBlockTheNextOne(t *testing.T) {
	r := newChoiceRig(t, previewB)
	confinedHome(t, DefaultHome(r.user), agentA, "smith", orgOne, true)
	left := filepath.Join(ProfilesRoot(r.user), "archer")
	mustDo(t, os.MkdirAll(filepath.Join(left, "sigstore"), 0o700))
	mustDo(t, os.WriteFile(filepath.Join(left, "instance-id"), []byte("i\n"), 0o600))
	homes, err := ListHomes(HomeSources{UserHome: r.user, GOOS: "linux", UnitHomes: []string{}})
	if err != nil || len(homes) != 1 || homes[0].Path != DefaultHome(r.user) {
		t.Fatalf("the stopped setup's folder counts as a home: %+v, %v", homes, err)
	}
	choice, err := r.choose(t)
	if err != nil || choice.Home != left || !choice.New || !choice.RequireConfined {
		t.Fatalf("%+v, %v\n%s", choice, err, r.out)
	}
	// A folder that holds a home is never taken again: the next name is.
	mustDo(t, os.WriteFile(filepath.Join(left, "agent-key"), []byte("k\n"), 0o600))
	next, err := NewProfileHome(r.user, "archer", nil)
	if err != nil || next != filepath.Join(ProfilesRoot(r.user), "archer-2") {
		t.Fatalf("%s, %v", next, err)
	}
}
