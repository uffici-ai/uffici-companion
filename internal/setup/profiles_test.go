package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ServiceLabel is the default home's service name, as the older tests spell it.
var ServiceLabel = ServiceName(filepath.Join("/home/u", DefaultHomeDir))

const (
	agentA = "e2a7f46c-aa42-48ec-ae37-a63815f4a700"
	agentB = "5b0c7a9e-1f2d-4e3c-9a8b-7c6d5e4f3a2b"
	orgOne = "44ba097b-4e0a-4165-9dc3-aba24790df65"
)

func writeHome(t *testing.T, home, agentID, slug string) {
	t.Helper()
	mustDo(t, os.MkdirAll(home, 0o700))
	mustDo(t, os.WriteFile(filepath.Join(home, "agent-key"), []byte("k"), 0o600))
	if agentID != "" {
		mustDo(t, WriteAgentIdentity(home, AgentIdentity{AgentID: agentID, Slug: slug, OrganizationID: orgOne}))
	}
}

func TestServiceNameKeepsTheDefaultAndNamesAProfileByFolder(t *testing.T) {
	if got := ServiceName("/home/u/.uffici"); got != "ai.uffici.companion" {
		t.Fatalf("default home: %s", got)
	}
	if got := ServiceName("/home/u/.uffici-profiles/archer-2/"); got != "ai.uffici.companion.archer-2" {
		t.Fatalf("profile home: %s", got)
	}
	if got := ServiceName("/srv/elsewhere"); got != "ai.uffici.companion" {
		t.Fatalf("a home elsewhere: %s", got)
	}
}

// The planned units for two homes differ in name and UFFICI_HOME only.
func TestTwoHomesUnitsDifferInNameAndHomeOnly(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		a, err := planService(goos, "/home/u", "/b/uffici", "https://agents.example", "/home/u/.uffici", "1000", LogSettings{})
		mustDo(t, err)
		b, err := planService(goos, "/home/u", "/b/uffici", "https://agents.example", "/home/u/.uffici-profiles/archer", "1000", LogSettings{})
		mustDo(t, err)
		if a.path == b.path {
			t.Fatalf("%s: one unit path for two homes", goos)
		}
		normal := func(text string, home, label string) string {
			return strings.ReplaceAll(strings.ReplaceAll(text, home, "HOME"), label, "LABEL")
		}
		if normal(a.content, "/home/u/.uffici", "ai.uffici.companion") != normal(b.content, "/home/u/.uffici-profiles/archer", "ai.uffici.companion.archer") {
			t.Fatalf("%s: the units differ beyond name and home:\n%s\n---\n%s", goos, a.content, b.content)
		}
	}
}

func TestAgentIdentityIsPrivateAndKeepsItsFirstDate(t *testing.T) {
	home := t.TempDir()
	mustDo(t, WriteAgentIdentity(home, AgentIdentity{AgentID: agentA, Slug: "smith", OrganizationID: orgOne}))
	info, err := os.Stat(filepath.Join(home, AgentFile))
	mustDo(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode().Perm())
	}
	first, err := ReadAgentIdentity(home)
	mustDo(t, err)
	// A connect ticket's rename refreshes the slug; the date stays.
	mustDo(t, RefreshAgentIdentity(home, agentA, "smithy", ""))
	second, err := ReadAgentIdentity(home)
	mustDo(t, err)
	if second.Slug != "smithy" || second.OrganizationID != orgOne || !second.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("refreshed: %+v (first %+v)", second, first)
	}
	if err := RefreshAgentIdentity(home, agentB, "other", ""); err == nil {
		t.Fatal("a ticket for another agent rewrote the home")
	}
}

// Every listed home is found: the default, the profiles, elsewhere.json and a
// unit's UFFICI_HOME — each once, a symbolic link refused.
func TestListHomesFindsEveryHomeOnceAndRefusesALink(t *testing.T) {
	user := t.TempDir()
	writeHome(t, DefaultHome(user), agentA, "smith")
	writeHome(t, filepath.Join(ProfilesRoot(user), "archer"), agentB, "archer")
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	writeHome(t, elsewhere, "", "")
	mustDo(t, RememberElsewhere(user, elsewhere))
	mustDo(t, RememberElsewhere(user, elsewhere))
	byUnit := filepath.Join(t.TempDir(), "by-unit")
	writeHome(t, byUnit, "", "")
	unitDir := filepath.Join(user, ".config", "systemd", "user")
	mustDo(t, os.MkdirAll(unitDir, 0o700))
	mustDo(t, os.WriteFile(filepath.Join(unitDir, "ai.uffici.companion.x.service"), []byte(SystemdUnit("/b", "https://a", byUnit, LogSettings{})), 0o600))
	mustDo(t, os.Symlink(byUnit, filepath.Join(ProfilesRoot(user), "linked")))

	homes, err := ListHomes(HomeSources{UserHome: user, GOOS: "linux"})
	mustDo(t, err)
	var paths []string
	refused := 0
	for _, home := range homes {
		paths = append(paths, home.Path)
		if home.Refused != "" {
			refused++
		}
	}
	if len(homes) != 5 || refused != 1 {
		t.Fatalf("listed %v (%d refused)", paths, refused)
	}
	if paths[0] != DefaultHome(user) {
		t.Fatalf("the default home is not first: %v", paths)
	}
	found := strings.Join(paths, "\n")
	for _, want := range []string{elsewhere, byUnit, "archer", "linked"} {
		if !strings.Contains(found, want) {
			t.Fatalf("%s was not listed: %v", want, paths)
		}
	}
	if raw, _ := ReadElsewhere(user); len(raw) != 1 {
		t.Fatalf("elsewhere.json holds %v", raw)
	}
	mustDo(t, ForgetElsewhere(user, elsewhere))
	if raw, _ := ReadElsewhere(user); len(raw) != 0 {
		t.Fatalf("elsewhere.json kept %v", raw)
	}
}

func TestAnEmptyMachineListsNoHome(t *testing.T) {
	homes, err := ListHomes(HomeSources{UserHome: t.TempDir(), GOOS: "linux"})
	if err != nil || len(homes) != 0 {
		t.Fatalf("%v, %v", homes, err)
	}
}

func TestSelectHomeByIdOrSlugAndRefusesAnAmbiguousSlug(t *testing.T) {
	homes := []ListedHome{
		{Path: "/a", Identity: &AgentIdentity{AgentID: agentA, Slug: "smith"}},
		{Path: "/b", Identity: &AgentIdentity{AgentID: agentB, Slug: "archer"}},
	}
	if home, err := SelectHome(homes, "archer"); err != nil || home.Path != "/b" {
		t.Fatalf("by slug: %+v, %v", home, err)
	}
	if home, err := SelectHome(homes, strings.ToUpper(agentA)); err != nil || home.Path != "/a" {
		t.Fatalf("by id: %+v, %v", home, err)
	}
	if _, err := SelectHome(homes, "nobody"); err == nil {
		t.Fatal("an unknown slug selected a home")
	}
	homes[1].Identity.Slug = "smith"
	if _, err := SelectHome(homes, "smith"); err == nil || !strings.Contains(err.Error(), agentB) {
		t.Fatalf("an ambiguous slug: %v", err)
	}
}

func TestNewProfileHomeTakesTheDefaultFirstThenTheNextFreeFolder(t *testing.T) {
	user := t.TempDir()
	if home, err := NewProfileHome(user, "smith", nil); err != nil || home != DefaultHome(user) {
		t.Fatalf("first home: %s, %v", home, err)
	}
	writeHome(t, DefaultHome(user), agentA, "smith")
	homes := []ListedHome{{Path: DefaultHome(user)}}
	// A folder named after the slug held by ANOTHER agent: the next one.
	writeHome(t, filepath.Join(ProfilesRoot(user), "archer"), agentA, "smith")
	if home, err := NewProfileHome(user, "archer", homes); err != nil || home != filepath.Join(ProfilesRoot(user), "archer-2") {
		t.Fatalf("taken folder: %s, %v", home, err)
	}
	if _, err := NewProfileHome(user, "Not A Slug", homes); err == nil {
		t.Fatal("a slug outside the pattern made a folder name")
	}
}
