package setup

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// #3426 requirement 22: with one home whose manifest declared two folders, the
// list holds the home, both fixed roots, the program's folder, the unit
// directory, ~/.ssh and the declared folders — the last absent on disk and
// still listed.
func TestMachineDenyRootsHoldsWhatAHarnessMustNeverReach(t *testing.T) {
	user := t.TempDir()
	home := DefaultHome(user)
	must(t, WriteRecord(home, Record{
		ManifestVersion: 2, Plugin: "kit", Harness: "example", GatewayURL: "https://agents.example", Service: true,
		PluginPath: filepath.Join(home, "plugin"), DataDir: filepath.Join(home, "data"), InstanceHome: filepath.Join(home, "instance"),
		PluginSource: PluginSourceRelease, RunStep: &PluginStep{Command: []string{"node", "main.js"}},
		PluginFacts: &PluginFacts{ConfinesCommands: true, DenyRoots: []string{"~/.kit", "~/.example/keys"}},
	}))
	bin := filepath.Join(user, ".local", "bin")
	must(t, os.MkdirAll(bin, 0o755))
	for _, goos := range []string{"linux", "darwin"} {
		got, err := MachineDenyRoots(DenyRootSources{UserHome: user, Home: home, Workspace: filepath.Join(home, "workspace"),
			Executable: filepath.Join(bin, "uffici"), GOOS: goos, UnitHomes: []string{}})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{home, ProfilesRoot(user), bin, UnitDir(goos, user, ""), filepath.Join(user, ".ssh"),
			filepath.Join(user, ".kit"), filepath.Join(user, ".example", "keys")}
		for _, path := range want {
			if !slices.Contains(got, realOrUnder(path)) {
				t.Fatalf("%s: %s is not in %v", goos, path, got)
			}
		}
		// The workspace inside the home needs no entry of its own.
		if slices.Contains(got, realOrUnder(filepath.Join(home, "workspace"))) {
			t.Fatalf("a workspace inside its home was listed: %v", got)
		}
	}
	if got := UnitDir("linux", user, "/xdg"); got != "/xdg/systemd/user" {
		t.Fatalf("XDG_CONFIG_HOME was not read: %s", got)
	}
}

// Every other listed home is named, with its workspace and instance home when
// they sit outside it; a program outside the person's home is not.
func TestMachineDenyRootsNamesEveryOtherHome(t *testing.T) {
	user := t.TempDir()
	home := DefaultHome(user)
	must(t, WriteRecord(home, Record{GatewayURL: "https://agents.example"}))
	other := filepath.Join(ProfilesRoot(user), "other")
	outside := t.TempDir()
	must(t, WriteRecord(other, Record{GatewayURL: "https://agents.example", Workspace: filepath.Join(outside, "work"), InstanceHome: filepath.Join(outside, "instance")}))
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	must(t, WriteRecord(elsewhere, Record{GatewayURL: "https://agents.example"}))
	must(t, RememberElsewhere(user, elsewhere))
	got, err := MachineDenyRoots(DenyRootSources{UserHome: user, Home: home, Workspace: filepath.Join(home, "workspace"),
		Executable: "/usr/bin/uffici", GOOS: "linux", UnitHomes: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{other, elsewhere, filepath.Join(outside, "work"), filepath.Join(outside, "instance")} {
		if !slices.Contains(got, realOrUnder(path)) {
			t.Fatalf("%s is not in %v", path, got)
		}
	}
	if slices.Contains(got, "/usr/bin") {
		t.Fatalf("a system folder was listed: %v", got)
	}
	seen := map[string]bool{}
	for _, path := range got {
		if seen[path] {
			t.Fatalf("%s listed twice: %v", path, got)
		}
		seen[path] = true
	}
}

// Over 64 paths, or one over 1,024 bytes, is a refusal — never a shortened list.
func TestMachineDenyRootsRefusesWhatAPluginCannotBeTold(t *testing.T) {
	user := t.TempDir()
	home := DefaultHome(user)
	must(t, WriteRecord(home, Record{GatewayURL: "https://agents.example"}))
	build := func() ([]string, error) {
		return MachineDenyRoots(DenyRootSources{UserHome: user, Home: home, GOOS: "linux", UnitHomes: []string{}})
	}
	base, err := build()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; len(base)+i < MaxDenyRoots; i++ {
		dir := filepath.Join(ProfilesRoot(user), fmt.Sprintf("agent-%02d", i))
		must(t, os.MkdirAll(dir, 0o700))
		must(t, os.WriteFile(filepath.Join(dir, "agent-key"), []byte("k\n"), 0o600))
	}
	if got, err := build(); err != nil || len(got) != MaxDenyRoots {
		t.Fatalf("at %d paths: %d, %v", MaxDenyRoots, len(got), err)
	}
	must(t, os.MkdirAll(filepath.Join(ProfilesRoot(user), "one-too-many"), 0o700))
	must(t, os.WriteFile(filepath.Join(ProfilesRoot(user), "one-too-many", "agent-key"), []byte("k\n"), 0o600))
	if _, err := build(); err == nil || !strings.Contains(err.Error(), "uffici uninstall --agent") {
		t.Fatalf("65 paths were not refused: %v", err)
	}

	user = t.TempDir()
	home = DefaultHome(user)
	long := filepath.Join(user, strings.Repeat("a", MaxDenyRootBytes))
	_, err = MachineDenyRoots(DenyRootSources{UserHome: user, Home: home, Workspace: long, GOOS: "linux", UnitHomes: []string{}})
	if err == nil || !strings.Contains(err.Error(), "1024 bytes") {
		t.Fatalf("a path over 1024 bytes was not refused: %v", err)
	}
}
