package setup

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// 🔴 On a machine with several homes the program moves once and the new one
// finishes every home: the handover names --all-homes and no home (#3426
// requirement 26).
func TestUpgradeOfSeveralHomesHandsOverWithAllHomes(t *testing.T) {
	r := newUpgradeRig(t, "0.28.0", "0.28.0")
	r.publishBoth(t, "0.29.0", true)
	r.opts.AllHomes = true
	r.opts.Homes = []ListedHome{{Path: r.opts.CompanionHome}, {Path: filepath.Join(t.TempDir(), "other")}}
	if code := Upgrade(context.Background(), r.opts, r.out); code != ExitFailed || len(r.execs) != 1 {
		t.Fatalf("exit %d, %d execs:\n%s", code, len(r.execs), r.out)
	}
	want := []string{r.opts.Binary, "upgrade", "--all-homes", "--version", "0.29.0", "--from-version", "0.28.0", "--plugin-version", "0.29.0"}
	if strings.Join(r.execs[0], " ") != strings.Join(want, " ") {
		t.Fatalf("handed over with %v, want %v", r.execs[0], want)
	}
}

// The program never moves below what every home needs (requirement 18).
func TestTheProgramsVersionIsDecidedOverEveryHome(t *testing.T) {
	r := newUpgradeRig(t, "0.27.0", "0.27.0")
	r.publishBoth(t, "0.27.5", true)
	r.opts.Homes = []ListedHome{{Path: r.opts.CompanionHome}, {Path: filepath.Join(t.TempDir(), "other")}}
	if code := Upgrade(context.Background(), r.opts, r.out); code != ExitConfig || len(r.execs) != 0 {
		t.Fatalf("exit %d, %d execs:\n%s", code, len(r.execs), r.out)
	}
	if !strings.Contains(r.out.String(), ProfilesSince) || r.binary(t) != "old binary" {
		t.Fatalf("the refusal:\n%s", r.out)
	}
	plugin := ListedHome{Path: "/x", Record: &Record{ManifestVersion: 2}}
	cases := map[string]struct {
		target string
		homes  []ListedHome
		refuse bool
	}{
		"one home, an old target":                   {"0.20.0", []ListedHome{{Path: "/a"}}, false},
		"two homes, below ProfilesSince":            {"0.27.9", []ListedHome{{Path: "/a"}, {Path: "/b"}}, true},
		"two homes, a prerelease of it":             {"0.28.0-dev.5", []ListedHome{{Path: "/a"}, {Path: "/b"}}, false},
		"another home's plugin process, too old":    {"0.24.0", []ListedHome{plugin}, true},
		"another home's plugin process, new enough": {"0.25.0", []ListedHome{plugin}, false},
	}
	for name, c := range cases {
		if got := MachineRefusal(c.target, c.homes) != ""; got != c.refuse {
			t.Errorf("%s: refused %v", name, got)
		}
	}
}

func TestTheInstallerAsksTheInstalledProgramFirst(t *testing.T) {
	homes := []ListedHome{
		{Path: "/a", Record: &Record{GatewayURL: "https://agents.example"}},
		{Path: "/b", Record: &Record{GatewayURL: "https://agents.example/"}},
	}
	if refusal := InstallRefusal(homes, "https://agents.example", "0.28.0"); refusal != "" {
		t.Fatalf("a matching install was refused: %s", refusal)
	}
	if refusal := InstallRefusal(homes, "https://agents.other.example", "0.28.0"); !strings.Contains(refusal, "one agents gateway") {
		t.Fatalf("another gateway: %q", refusal)
	}
	if refusal := InstallRefusal(homes, "https://agents.example", "0.27.0"); refusal == "" {
		t.Fatal("an old program was allowed over two homes")
	}
}

func TestProfilesListsEveryHomeByItsAgentAndNoSecret(t *testing.T) {
	user := t.TempDir()
	writeHome(t, DefaultHome(user), agentA, "smith")
	writeHome(t, filepath.Join(ProfilesRoot(user), "archer"), agentB, "archer")
	homes, err := ListHomes(HomeSources{UserHome: user, GOOS: "linux", UnitHomes: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(ProfileLines(homes, nil, "linux"), "\n")
	for _, want := range []string{"smith", agentA, "archer", agentB, orgOne, "key:               present"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the list lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "\nk\n") || strings.Contains(text, ": k") {
		t.Fatalf("a key's content reached the list:\n%s", text)
	}
	notice := strings.Join(MachineNotice(homes), "\n")
	if !strings.Contains(notice, "separate operating-system users") || strings.Contains(notice, "! agent") {
		t.Fatalf("one organization's notice:\n%s", notice)
	}
	writeHome(t, filepath.Join(ProfilesRoot(user), "far"), "9d8c7b6a-5f4e-4d3c-8b2a-1f0e9d8c7b6a", "far")
	must(t, WriteAgentIdentity(filepath.Join(ProfilesRoot(user), "far"), AgentIdentity{AgentID: "9d8c7b6a-5f4e-4d3c-8b2a-1f0e9d8c7b6a", Slug: "far", OrganizationID: "0b0f7a52-26c4-4f0e-9d0f-5a9f3f6a7c21"}))
	homes, _ = ListHomes(HomeSources{UserHome: user, GOOS: "linux", UnitHomes: []string{}})
	if notice := strings.Join(MachineNotice(homes), "\n"); !strings.Contains(notice, "agent far") {
		t.Fatalf("another organization was not flagged:\n%s", notice)
	}
}
