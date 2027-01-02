package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const otherOrg = "0b0f7a52-26c4-4f0e-9d0f-5a9f3f6a7c21"

// A key paired with no preview (#3426 requirement 14) is held to the home it
// goes into and to the rules homes share, before it is written.
func TestAPairedKeyIsHeldToItsHomeAndTheMachinesRules(t *testing.T) {
	cases := map[string]struct {
		arrange func(t *testing.T, user string) PairedCheck
		want    string
	}{
		"the home belongs to another agent": {
			arrange: func(t *testing.T, user string) PairedCheck {
				confinedHome(t, DefaultHome(user), agentA, "smith", orgOne, true)
				return PairedCheck{Home: DefaultHome(user)}
			},
			want: "belongs to agent",
		},
		"the agent lives in another home": {
			arrange: func(t *testing.T, user string) PairedCheck {
				confinedHome(t, filepath.Join(ProfilesRoot(user), "archer"), agentB, "archer", orgOne, true)
				return PairedCheck{Home: filepath.Join(t.TempDir(), "x"), Plugin: "kit"}
			},
			want: "already set up on this machine",
		},
		"a new home beside an unconfined one": {
			arrange: func(t *testing.T, user string) PairedCheck {
				confinedHome(t, DefaultHome(user), agentA, "smith", orgOne, false)
				return PairedCheck{Home: filepath.Join(t.TempDir(), "x"), Plugin: "kit"}
			},
			want: "does not confine",
		},
		"a new home whose plugin is not its own process": {
			arrange: func(t *testing.T, user string) PairedCheck {
				confinedHome(t, DefaultHome(user), agentA, "smith", orgOne, true)
				return PairedCheck{Home: filepath.Join(t.TempDir(), "x")}
			},
			want: "does not confine",
		},
		"the home's key is from before agent.json and names another agent": {
			arrange: func(t *testing.T, user string) PairedCheck {
				legacy := DefaultHome(user)
				mustDo(t, os.MkdirAll(legacy, 0o700))
				mustDo(t, os.WriteFile(filepath.Join(legacy, "agent-key"), []byte("k\n"), 0o600))
				return PairedCheck{Home: legacy, Identify: func(string) (AgentIdentity, bool) {
					return AgentIdentity{AgentID: agentA, Slug: "smith", OrganizationID: orgOne}, true
				}}
			},
			want: "belongs to agent",
		},
		"the home's key is from before agent.json and cannot be identified": {
			arrange: func(t *testing.T, user string) PairedCheck {
				legacy := DefaultHome(user)
				mustDo(t, os.MkdirAll(legacy, 0o700))
				mustDo(t, os.WriteFile(filepath.Join(legacy, "agent-key"), []byte("k\n"), 0o600))
				return PairedCheck{Home: legacy, Identify: func(string) (AgentIdentity, bool) { return AgentIdentity{}, false }}
			},
			want: "could not identify",
		},
		"the home's key is from before agent.json, with nothing to identify it": {
			arrange: func(t *testing.T, user string) PairedCheck {
				legacy := DefaultHome(user)
				mustDo(t, os.MkdirAll(legacy, 0o700))
				mustDo(t, os.WriteFile(filepath.Join(legacy, "agent-key"), []byte("k\n"), 0o600))
				return PairedCheck{Home: legacy}
			},
			want: "cannot identify",
		},
		"a new home beside another organization's": {
			arrange: func(t *testing.T, user string) PairedCheck {
				confinedHome(t, DefaultHome(user), agentA, "smith", otherOrg, true)
				return PairedCheck{Home: filepath.Join(t.TempDir(), "x"), Plugin: "kit"}
			},
			want: "another organization",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			user := t.TempDir()
			check := c.arrange(t, user)
			check.UserHome, check.GOOS, check.GatewayURL, check.UnitHomes = user, "linux", choiceGateway, []string{}
			_, err := CheckPairedAgent(check, agentB, "archer", orgOne)
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "was not written") {
				t.Fatalf("%v", err)
			}
		})
	}
}

func TestAPairedKeyForItsOwnHomeOrAFirstHomeIsAccepted(t *testing.T) {
	user := t.TempDir()
	check := PairedCheck{UserHome: user, GOOS: "linux", GatewayURL: choiceGateway, UnitHomes: []string{}, Home: DefaultHome(user)}
	identity, err := CheckPairedAgent(check, agentB, "archer", orgOne)
	if err != nil || identity.AgentID != agentB || identity.OrganizationID != orgOne {
		t.Fatalf("first home: %+v, %v", identity, err)
	}
	confinedHome(t, DefaultHome(user), agentB, "archer", otherOrg, false)
	if _, err := CheckPairedAgent(check, agentB, "archer", orgOne); err != nil {
		t.Fatalf("its own home: %v", err)
	}
	second := check
	second.Home, second.Plugin = filepath.Join(ProfilesRoot(user), "smith"), "kit"
	confinedHome(t, DefaultHome(user), agentB, "archer", orgOne, true)
	if _, err := CheckPairedAgent(second, agentA, "smith", orgOne); err != nil {
		t.Fatalf("a second home every rule allows: %v", err)
	}
	// A key from before agent.json that is this agent's own is a repair.
	legacy := PairedCheck{UserHome: t.TempDir(), GOOS: "linux", GatewayURL: choiceGateway, UnitHomes: []string{}}
	legacy.Home = DefaultHome(legacy.UserHome)
	mustDo(t, os.MkdirAll(legacy.Home, 0o700))
	mustDo(t, os.WriteFile(filepath.Join(legacy.Home, "agent-key"), []byte("k\n"), 0o600))
	legacy.Identify = func(string) (AgentIdentity, bool) {
		return AgentIdentity{AgentID: agentB, Slug: "archer", OrganizationID: orgOne}, true
	}
	if _, err := CheckPairedAgent(legacy, agentB, "archer", orgOne); err != nil {
		t.Fatalf("its own key from before agent.json: %v", err)
	}
}

func TestOtherHomesSeesEveryHomeButThisOne(t *testing.T) {
	user := t.TempDir()
	src := HomeSources{UserHome: user, GOOS: "linux", UnitHomes: []string{}}
	confinedHome(t, DefaultHome(user), agentA, "smith", orgOne, true)
	if others, err := OtherHomes(src, DefaultHome(user)); err != nil || others {
		t.Fatalf("alone: %v, %v", others, err)
	}
	if others, err := OtherHomes(src, filepath.Join(ProfilesRoot(user), "archer")); err != nil || !others {
		t.Fatalf("beside: %v, %v", others, err)
	}
}

// A machine whose homes cannot be listed, or lists one refused, writes no key.
func TestAPairedKeyOnAMachineItCannotReadIsDiscarded(t *testing.T) {
	user := t.TempDir()
	check := PairedCheck{UserHome: user, GOOS: "linux", GatewayURL: choiceGateway, UnitHomes: []string{}, Home: DefaultHome(user)}
	mustDo(t, os.MkdirAll(ProfilesRoot(user), 0o700))
	mustDo(t, os.Symlink(t.TempDir(), filepath.Join(ProfilesRoot(user), "linked")))
	if _, err := CheckPairedAgent(check, agentB, "archer", orgOne); err == nil || !strings.Contains(err.Error(), "was not written") {
		t.Fatalf("a refused home: %v", err)
	}
	mustDo(t, os.Remove(filepath.Join(ProfilesRoot(user), "linked")))
	mustDo(t, os.WriteFile(filepath.Join(ProfilesRoot(user), ElsewhereFile), []byte("not json"), 0o600))
	if _, err := CheckPairedAgent(check, agentB, "archer", orgOne); err == nil {
		t.Fatal("an unreadable list was read as an empty machine")
	}
	if _, err := OtherHomes(HomeSources{UserHome: user, GOOS: "linux", UnitHomes: []string{}}, DefaultHome(user)); err == nil {
		t.Fatal("an unreadable list was read as an empty machine")
	}
}
