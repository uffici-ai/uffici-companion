package setup

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestACommandSelectsItsHome(t *testing.T) {
	user := t.TempDir()
	src := HomeSources{UserHome: user, GOOS: "linux", UnitHomes: []string{}}
	// No home: the default, as before.
	if got, err := SelectHomes(src, Selection{Command: "uffici doctor"}); err != nil || len(got) != 1 || got[0] != DefaultHome(user) {
		t.Fatalf("no home: %v, %v", got, err)
	}
	writeHome(t, DefaultHome(user), agentA, "smith")
	// One home: no flag needed, and --agent naming it is accepted.
	for _, agent := range []string{"", "smith", agentA} {
		if got, err := SelectHomes(src, Selection{Agent: agent, Command: "uffici pair"}); err != nil || got[0] != DefaultHome(user) {
			t.Fatalf("one home, --agent %q: %v, %v", agent, got, err)
		}
	}
	second := filepath.Join(ProfilesRoot(user), "archer")
	writeHome(t, second, agentB, "archer")
	// Several: a command that covers all gets all; another refuses.
	if got, err := SelectHomes(src, Selection{CoverAll: true, Command: "uffici doctor"}); err != nil || len(got) != 2 {
		t.Fatalf("cover all: %v, %v", got, err)
	}
	if _, err := SelectHomes(src, Selection{Command: "uffici sign-in"}); err == nil || !strings.Contains(err.Error(), "uffici sign-in --agent") {
		t.Fatalf("no selection: %v", err)
	}
	if got, err := SelectHomes(src, Selection{Agent: "archer", Command: "uffici sign-in"}); err != nil || got[0] != second {
		t.Fatalf("by slug: %v, %v", got, err)
	}
	if _, err := SelectHomes(src, Selection{Agent: "nobody", Command: "uffici sign-in"}); err == nil {
		t.Fatal("an unknown agent was selected")
	}
	if _, err := SelectHomes(src, Selection{Agent: "archer", Home: second, Command: "uffici pair"}); err == nil {
		t.Fatal("--agent with --home was taken")
	}
	// A unit names its home through UFFICI_HOME alone.
	if got, err := SelectHomes(src, Selection{EnvHome: second, Command: "uffici"}); err != nil || got[0] != second {
		t.Fatalf("the unit's home: %v, %v", got, err)
	}
}
