package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Several agents on one machine (#3426): every agent has its own home. The
// first is the default home, `~/.uffici`; every other home setup creates sits
// directly under `~/.uffici-profiles/`, named after the agent's short name.
const (
	// DefaultHomeDir is the default home's directory under the user's home.
	DefaultHomeDir = ".uffici"
	// ProfilesDir holds every other home setup creates, and the machine's two
	// shared files: ElsewhereFile and LockFile.
	ProfilesDir = ".uffici-profiles"
	// AgentFile names a home's agent: `{agentId, slug, organizationId, createdAt}`.
	AgentFile = "agent.json"
	// ElsewhereFile lists the homes set up outside the default home and the
	// profiles directory (`--home`, `$UFFICI_HOME`), by real path.
	ElsewhereFile = "elsewhere.json"
	// LockFile is the one lock a setup and an upgrade hold over every home.
	LockFile = "upgrade.lock"
	// maxProfileSuffix bounds `<slug>-2` … `-99`.
	maxProfileSuffix = 99
)

// AgentSlug is an agent's short name as the platform admits it — and so the
// only shape a home folder takes.
var AgentSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,48}[a-z0-9]$`)

// agentIDShape is a UUID, which selects a home by agent id rather than slug.
var agentIDShape = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ErrNoAgentIdentity is a home with no agent.json yet (one set up before #3426).
var ErrNoAgentIdentity = errors.New("this home names no agent yet")

// AgentIdentity is a home's agent.json: ids and a short name, nothing secret.
type AgentIdentity struct {
	AgentID        string    `json:"agentId"`
	Slug           string    `json:"slug"`
	OrganizationID string    `json:"organizationId,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
}

// ReadAgentIdentity reads a home's agent.json.
func ReadAgentIdentity(home string) (AgentIdentity, error) {
	raw, err := os.ReadFile(filepath.Join(home, AgentFile))
	if errors.Is(err, os.ErrNotExist) {
		return AgentIdentity{}, ErrNoAgentIdentity
	}
	if err != nil {
		return AgentIdentity{}, err
	}
	var identity AgentIdentity
	if err := json.Unmarshal(raw, &identity); err != nil || !agentIDShape.MatchString(identity.AgentID) {
		return AgentIdentity{}, fmt.Errorf("%s in %s is not readable — run `uffici uninstall --home %s` to remove that home", AgentFile, home, home)
	}
	return identity, nil
}

// WriteAgentIdentity writes a home's agent.json by temporary file and rename,
// mode 600. A rewrite keeps the first CreatedAt.
func WriteAgentIdentity(home string, identity AgentIdentity) error {
	if prior, err := ReadAgentIdentity(home); err == nil && prior.AgentID == identity.AgentID && !prior.CreatedAt.IsZero() {
		identity.CreatedAt = prior.CreatedAt
	}
	if identity.CreatedAt.IsZero() {
		identity.CreatedAt = time.Now().UTC().Truncate(time.Second)
	}
	raw, err := json.MarshalIndent(identity, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(home, AgentFile), append(raw, '\n'))
}

// RefreshAgentIdentity records what a connect ticket said of the agent (#3426
// requirement 10): its current short name and organization. A home's folder is
// never renamed. Unchanged facts write nothing; a ticket for another agent
// changes nothing and is reported.
func RefreshAgentIdentity(home, agentID, slug, organizationID string) error {
	if agentID == "" {
		return nil
	}
	prior, err := ReadAgentIdentity(home)
	switch {
	case errors.Is(err, ErrNoAgentIdentity):
		prior = AgentIdentity{AgentID: agentID}
	case err != nil:
		return err
	case prior.AgentID != agentID:
		return fmt.Errorf("this home's %s names agent %s, but its key is agent %s's", AgentFile, prior.AgentID, agentID)
	}
	next := prior
	if slug != "" {
		next.Slug = slug
	}
	if organizationID != "" {
		next.OrganizationID = organizationID
	}
	if next == prior && err == nil {
		return nil
	}
	return WriteAgentIdentity(home, next)
}

// writePrivate writes a 0600 file by temporary file and rename, so a reader
// never sees half of it.
func writePrivate(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// DefaultHome is the default home for a user home directory.
func DefaultHome(userHome string) string { return filepath.Join(userHome, DefaultHomeDir) }

// ProfilesRoot is the directory every other home sits under.
func ProfilesRoot(userHome string) string { return filepath.Join(userHome, ProfilesDir) }

// IsProfileHome reports whether home sits directly under a profiles directory.
func IsProfileHome(home string) bool {
	return filepath.Base(filepath.Dir(filepath.Clean(home))) == ProfilesDir
}

// ServiceName is the launchd label and the systemd unit name of the service
// that runs home (#3426 requirement 25): `ai.uffici.companion` for every home
// but a profile home, which is `ai.uffici.companion.<folder>`. The one place the
// name is spelled.
func ServiceName(home string) string {
	const label = "ai.uffici.companion"
	if IsProfileHome(home) {
		return label + "." + filepath.Base(filepath.Clean(home))
	}
	return label
}

// ListedHome is one home the machine knows of (#3426 requirement 11).
type ListedHome struct {
	// Path is the home as listed, absolute.
	Path string
	// Identity is its agent.json; nil when it has none or it cannot be read.
	Identity *AgentIdentity
	// Record is its setup.json; nil when it has none.
	Record *Record
	// Refused is a sentence when the home must not be used: a symbolic link
	// among the listed homes, or an agent.json that cannot be read.
	Refused string
}

// Label names a home for a person: its agent's short name and id, or its path.
func (h ListedHome) Label() string {
	if h.Identity != nil {
		return fmt.Sprintf("%q (%s)", h.Identity.Slug, h.Identity.AgentID)
	}
	return h.Path
}

// HomeSources are where the listed homes are found, injected for tests.
type HomeSources struct {
	UserHome string
	// UnitHomes are the UFFICI_HOME of every service this user has installed for
	// the companion; nil reads them from the service directory of GOOS.
	UnitHomes []string
	GOOS      string
}

// ListHomes lists every home on this machine (#3426 requirement 11): the
// default home, each directory directly under the profiles directory, every
// path in elsewhere.json, and every service unit's UFFICI_HOME — each once,
// by real path. A home is listed when it exists; a symbolic link among them is
// listed refused and never followed.
func ListHomes(src HomeSources) ([]ListedHome, error) {
	var candidates []string
	candidates = append(candidates, DefaultHome(src.UserHome))
	root := ProfilesRoot(src.UserHome)
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			candidates = append(candidates, filepath.Join(root, entry.Name()))
		}
	}
	elsewhere, err := ReadElsewhere(src.UserHome)
	if err != nil {
		return nil, err
	}
	candidates = append(candidates, elsewhere...)
	units := src.UnitHomes
	if units == nil {
		units = ServiceUnitHomes(src.GOOS, src.UserHome)
	}
	candidates = append(candidates, units...)

	var out []ListedHome
	seen := map[string]bool{}
	for _, candidate := range candidates {
		info, err := os.Lstat(candidate)
		if err != nil {
			continue
		}
		// A link is keyed by itself: never resolved, so it never hides the home
		// it points at.
		key := candidate
		if info.Mode()&os.ModeSymlink == 0 {
			if resolved, err := realPath(candidate); err == nil {
				key = resolved
			}
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		home := ListedHome{Path: candidate}
		if info.Mode()&os.ModeSymlink != 0 {
			home.Refused = fmt.Sprintf("%s is a symbolic link; Uffici never follows one to a home — remove the link and set the home up where it is", candidate)
			out = append(out, home)
			continue
		}
		if !info.IsDir() {
			continue
		}
		// A home with no key, no agent and no setup record is not a home: nothing
		// was ever set up in it, or a setup stopped before pairing (a declined
		// notice, a failed preflight or pairing) and left only its cache behind.
		if !holdsAnything(candidate) {
			continue
		}
		if identity, err := ReadAgentIdentity(candidate); err == nil {
			home.Identity = &identity
		} else if !errors.Is(err, ErrNoAgentIdentity) {
			home.Refused = err.Error()
		}
		if record, err := ReadRecord(candidate); err == nil {
			home.Record = &record
		}
		out = append(out, home)
	}
	return out, nil
}

// holdsAnything reports whether a home holds a key, an agent or a setup record.
func holdsAnything(home string) bool {
	for _, name := range []string{"agent-key", RecordFile, AgentFile} {
		if _, err := os.Stat(filepath.Join(home, name)); err == nil {
			return true
		}
	}
	return false
}

// ReadElsewhere reads elsewhere.json: the real paths of homes set up outside
// the default home and the profiles directory. Absent is none.
func ReadElsewhere(userHome string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(ProfilesRoot(userHome), ElsewhereFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var paths []string
	if err := json.Unmarshal(raw, &paths); err != nil {
		return nil, fmt.Errorf("%s is not readable: %w", filepath.Join(ProfilesRoot(userHome), ElsewhereFile), err)
	}
	return paths, nil
}

// RememberElsewhere adds home to elsewhere.json when it is neither the default
// home nor a profile home; a home already listed is not added twice.
func RememberElsewhere(userHome, home string) error {
	if IsProfileHome(home) || filepath.Clean(home) == DefaultHome(userHome) {
		return nil
	}
	resolved, err := realPath(home)
	if err != nil {
		return err
	}
	paths, err := ReadElsewhere(userHome)
	if err != nil {
		return err
	}
	if slices.Contains(paths, resolved) {
		return nil
	}
	return writeElsewhere(userHome, append(paths, resolved))
}

// ForgetElsewhere drops home from elsewhere.json, for an uninstall.
func ForgetElsewhere(userHome, home string) error {
	paths, err := ReadElsewhere(userHome)
	if err != nil || len(paths) == 0 {
		return err
	}
	resolved, err := realPath(home)
	if err != nil {
		return err
	}
	kept := slices.DeleteFunc(slices.Clone(paths), func(p string) bool { return p == resolved || p == home })
	if len(kept) == len(paths) {
		return nil
	}
	return writeElsewhere(userHome, kept)
}

func writeElsewhere(userHome string, paths []string) error {
	if paths == nil {
		paths = []string{}
	}
	raw, err := json.MarshalIndent(paths, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(ProfilesRoot(userHome), ElsewhereFile), append(raw, '\n'))
}

// ServiceUnitHomes reads the UFFICI_HOME of every service this user installed
// for the companion — `ai.uffici.companion*` units on Linux, launch agents on
// macOS. A file that cannot be read is skipped.
func ServiceUnitHomes(goos, userHome string) []string {
	var dir, suffix string
	switch goos {
	case "linux":
		dir, suffix = filepath.Join(userHome, ".config", "systemd", "user"), ".service"
	case "darwin":
		dir, suffix = filepath.Join(userHome, "Library", "LaunchAgents"), ".plist"
	default:
		return []string{}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{}
	}
	homes := []string{}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ServiceName("")) || !strings.HasSuffix(name, suffix) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		if home := unitHome(string(raw), suffix == ".plist"); home != "" {
			homes = append(homes, home)
		}
	}
	return homes
}

var (
	systemdHome = regexp.MustCompile(`(?m)^Environment="UFFICI_HOME=((?:[^"\\]|\\.)*)"$`)
	launchdHome = regexp.MustCompile(`<key>UFFICI_HOME</key><string>([^<]*)</string>`)
)

// unitHome is the UFFICI_HOME a rendered unit carries, unescaped.
func unitHome(text string, plist bool) string {
	if plist {
		if m := launchdHome.FindStringSubmatch(text); m != nil {
			return html.UnescapeString(m[1])
		}
		return ""
	}
	if m := systemdHome.FindStringSubmatch(text); m != nil {
		return strings.NewReplacer("%%", "%", `\\`, `\`, `\"`, `"`).Replace(m[1])
	}
	return ""
}

// HomeOfAgent is the listed home whose agent.json names agentID — by id, never
// by folder (#3426 requirement 9).
func HomeOfAgent(homes []ListedHome, agentID string) (ListedHome, bool) {
	for _, home := range homes {
		if home.Identity != nil && home.Identity.AgentID == agentID {
			return home, true
		}
	}
	return ListedHome{}, false
}

// SelectHome picks the home `--agent` names (#3426 requirement 24): a UUID by
// agent id, anything else by current short name. A short name two homes share
// is refused, listing the ids.
func SelectHome(homes []ListedHome, selection string) (ListedHome, error) {
	if agentIDShape.MatchString(selection) {
		if home, ok := HomeOfAgent(homes, strings.ToLower(selection)); ok {
			return home, nil
		}
		return ListedHome{}, fmt.Errorf("no home on this machine is agent %s — `uffici profiles` lists them", selection)
	}
	var matches []ListedHome
	for _, home := range homes {
		if home.Identity != nil && home.Identity.Slug == selection {
			matches = append(matches, home)
		}
	}
	switch len(matches) {
	case 0:
		return ListedHome{}, fmt.Errorf("no home on this machine is agent %q — `uffici profiles` lists them", selection)
	case 1:
		return matches[0], nil
	}
	var ids []string
	for _, home := range matches {
		ids = append(ids, home.Identity.AgentID)
	}
	return ListedHome{}, fmt.Errorf("two homes on this machine are called %q — choose one by id: --agent %s", selection, strings.Join(ids, " or --agent "))
}

// NewProfileHome is where a new home for slug goes (#3426 requirement 7): the
// default home when the machine has none, else `~/.uffici-profiles/<slug>`,
// then `<slug>-2` … `-99` while a folder by that name holds a home. A folder a
// setup left before pairing (no key, agent or record) is taken again.
func NewProfileHome(userHome, slug string, homes []ListedHome) (string, error) {
	if !AgentSlug.MatchString(slug) {
		return "", fmt.Errorf("the agent's short name %q is not one a home folder can take", slug)
	}
	if len(homes) == 0 {
		if _, err := os.Lstat(DefaultHome(userHome)); err != nil || !holdsAnything(DefaultHome(userHome)) {
			return DefaultHome(userHome), nil
		}
	}
	root := ProfilesRoot(userHome)
	for n := 1; n <= maxProfileSuffix; n++ {
		name := slug
		if n > 1 {
			name = fmt.Sprintf("%s-%d", slug, n)
		}
		candidate := filepath.Join(root, name)
		info, err := os.Lstat(candidate)
		if errors.Is(err, os.ErrNotExist) || (err == nil && info.IsDir() && !holdsAnything(candidate)) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("every folder from %s to %s-%d is taken — remove a home with `uffici uninstall --agent`", slug, slug, maxProfileSuffix)
}
