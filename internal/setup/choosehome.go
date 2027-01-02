package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// PreviewOutcome is what the agents gateway said of a pairing code's preview.
type PreviewOutcome int

const (
	// PreviewOK named the code's agent.
	PreviewOK PreviewOutcome = iota
	// PreviewNotFound is a code the platform does not know: used, replaced or expired.
	PreviewNotFound
	// PreviewUnsupported is a gateway older than the preview (#3426 requirement 6).
	PreviewUnsupported
	// PreviewUnavailable is a gateway that could not answer now.
	PreviewUnavailable
)

// PairingPreview is the agent a pairing code is for, as the gateway previewed it.
type PairingPreview struct {
	AgentID, AgentSlug, OrganizationID string
	InstalledElsewhere                 bool
}

// ChooseHomeOptions is what choosing a pairing code's home decides from.
type ChooseHomeOptions struct {
	UserHome, GOOS string
	// Home is the home the person named (`--home`, `$UFFICI_HOME`); empty lets
	// setup choose by the code's agent.
	Home string
	// Resolved is the home the companion would use with no choice: Home, else
	// the default home.
	Resolved   string
	GatewayURL string
	// Plugin is set when the plugin is its own process (a version 2 manifest);
	// only such a plugin can share a user with another home.
	Plugin string
	// UnitHomes overrides the service units' homes (tests); nil reads them.
	UnitHomes []string
	// Identify names the agent of a home that predates agent.json, by one
	// connect ticket with its key (requirement 11); nil identifies none.
	Identify func(ctx context.Context, home string) (AgentIdentity, bool)
	// Preview asks the gateway which agent the code is for, spending nothing.
	Preview func(ctx context.Context) (PairingPreview, PreviewOutcome, string)
	// TakeOver answers the takeover question yes (`--take-over`); `--yes` never does.
	TakeOver bool
	// Confirm reads a yes or no from the terminal device; answered is false with
	// no terminal.
	Confirm func(question string) (yes, answered bool)
	DryRun  bool
}

// HomeChoice is the home a setup with a pairing code works in.
type HomeChoice struct {
	Home string
	// New is a home created for this agent; a repair is not new.
	New bool
	// Identity is what agent.json will say once the key is installed; nil when
	// no preview named the agent (an older gateway).
	Identity *AgentIdentity
	// RequireConfined holds the new plugin to declaring confinesCommands: the
	// machine has another home, and homes share this user (requirement 16).
	RequireConfined bool
}

// ChooseHome decides, BEFORE the code is spent, which home a pairing code's
// agent gets on this machine (#3426 requirement 12): the home that already
// belongs to that agent, repaired asking nothing; else a new home, created only
// when every rule shared homes live by allows it. Every refusal leaves the code
// unspent and nothing written.
func ChooseHome(ctx context.Context, o ChooseHomeOptions, out io.Writer) (HomeChoice, error) {
	homes, err := ListHomes(HomeSources{UserHome: o.UserHome, UnitHomes: o.UnitHomes, GOOS: o.GOOS})
	if err != nil {
		return HomeChoice{}, err
	}
	for _, home := range homes {
		if home.Refused != "" {
			return HomeChoice{}, fmt.Errorf("%s — nothing was paired", home.Refused)
		}
	}
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }
	for i, home := range homes {
		if home.Identity != nil || !holdsKey(home.Path) {
			continue
		}
		if o.Identify != nil {
			if identity, ok := o.Identify(ctx, home.Path); ok {
				homes[i].Identity = &identity
				if !o.DryRun {
					if err := WriteAgentIdentity(home.Path, identity); err != nil {
						return HomeChoice{}, err
					}
				}
				continue
			}
		}
		say("the home %s holds a key this companion could not identify; it is left as it is (remove it with `uffici uninstall --home %s`)", home.Path, home.Path)
	}
	preview, outcome, instruction := o.Preview(ctx)
	switch outcome {
	case PreviewNotFound:
		return HomeChoice{}, fmt.Errorf("this pairing code is not valid any more — it was used, replaced by a newer command from the portal, or expired. Get a new command from the agent's page in the portal")
	case PreviewUnavailable:
		return HomeChoice{}, fmt.Errorf("the agents gateway could not say which agent this code is for (%s) — nothing was paired; run the command again", NonEmpty(instruction, "it did not answer"))
	case PreviewUnsupported:
		// An older gateway pairs only a machine with no home yet (requirement
		// 6): with any home it cannot say whose key is about to replace whose.
		// A home a first setup left empty — no key, no agent — is still none.
		if len(homes) == 0 || (len(homes) == 1 && homes[0].Identity == nil && !holdsKey(homes[0].Path) && samePath(homes[0].Path, o.Resolved)) {
			return HomeChoice{Home: o.Resolved}, nil
		}
		return HomeChoice{}, fmt.Errorf("the agents gateway %s is older than this companion and cannot say which agent the code is for, and this machine already runs an agent — nothing was paired", o.GatewayURL)
	}
	if !AgentSlug.MatchString(preview.AgentSlug) {
		return HomeChoice{}, fmt.Errorf("the agent's short name %q is not one a home folder can take — nothing was paired", preview.AgentSlug)
	}
	identity := &AgentIdentity{AgentID: preview.AgentID, Slug: preview.AgentSlug, OrganizationID: preview.OrganizationID}

	// A named home: that home, and only for its own agent.
	if o.Home != "" {
		current, err := ReadAgentIdentity(o.Home)
		if errors.Is(err, ErrNoAgentIdentity) {
			// A key from before agent.json: named above, or never replaced.
			named, ok := identityOfHome(homes, o.Home)
			if !ok && holdsKey(o.Home) && o.Identify != nil {
				// A home this machine does not list is named here, by its key.
				named, ok = o.Identify(ctx, o.Home)
			}
			if ok {
				current, err = named, nil
			} else if holdsKey(o.Home) {
				return HomeChoice{}, fmt.Errorf("the home %s holds a key this companion could not identify — nothing was paired; start the companion there once so it records its agent, or remove it with `uffici uninstall --home %s`", o.Home, o.Home)
			}
		}
		if err == nil && current.AgentID != preview.AgentID {
			return HomeChoice{}, fmt.Errorf("the home %s belongs to agent %q (%s), and this code is for agent %q (%s) — nothing was paired", o.Home, current.Slug, current.AgentID, preview.AgentSlug, preview.AgentID)
		}
		others := withoutHome(homes, o.Home)
		if owner, mine := HomeOfAgent(homes, preview.AgentID); mine {
			if !samePath(owner.Path, o.Home) {
				return HomeChoice{}, fmt.Errorf("agent %q (%s) is already set up on this machine in %s — nothing was paired; run setup without --home to repair it there", preview.AgentSlug, preview.AgentID, owner.Path)
			}
			return HomeChoice{Home: o.Home, Identity: identity, RequireConfined: len(others) > 0}, nil
		}
		if err := shareCheck(o, others, preview); err != nil {
			return HomeChoice{}, err
		}
		if err := askTakeOver(o, preview, say); err != nil {
			return HomeChoice{}, err
		}
		return HomeChoice{Home: o.Home, New: true, Identity: identity, RequireConfined: len(others) > 0}, nil
	}

	// By the agent's id, never by a folder's name (requirement 9).
	if home, ok := HomeOfAgent(homes, preview.AgentID); ok {
		say("this agent's home: %s (repairing it)", home.Path)
		// A repair beside other homes is held to confinement too: the plugin it
		// installs may not be the one the home had (requirement 16).
		return HomeChoice{Home: home.Path, Identity: identity, RequireConfined: len(homes) > 1}, nil
	}
	// A home with nothing in it to tell — no key, no agent — is the one a
	// first setup left half done: it is this run's.
	if len(homes) == 1 && homes[0].Identity == nil && !holdsKey(homes[0].Path) && samePath(homes[0].Path, o.Resolved) {
		return HomeChoice{Home: o.Resolved, New: true, Identity: identity}, nil
	}
	if err := shareCheck(o, homes, preview); err != nil {
		return HomeChoice{}, err
	}
	home, err := NewProfileHome(o.UserHome, preview.AgentSlug, homes)
	if err != nil {
		return HomeChoice{}, err
	}
	if err := askTakeOver(o, preview, say); err != nil {
		return HomeChoice{}, err
	}
	if len(homes) > 0 {
		say("a new home for agent %q: %s — nothing of the other agents on this machine changes", preview.AgentSlug, home)
	}
	return HomeChoice{Home: home, New: true, Identity: identity, RequireConfined: len(homes) > 0}, nil
}

// PairedCheck is what a key paired with no preview — a code an admin approved,
// or `uffici pair` — is held to before it is written (#3426 requirement 14):
// the home it goes into, and the rules every home of one user shares.
type PairedCheck struct {
	UserHome, GOOS string
	// Home is the home the key would be written into.
	Home       string
	GatewayURL string
	// Plugin is set when the home's plugin is its own process (a version 2 manifest).
	Plugin string
	// UnitHomes overrides the service units' homes (tests); nil reads them.
	UnitHomes []string
	// Identify names the agent of a home that holds a key but predates
	// agent.json, by one connect ticket with that key; nil identifies none.
	Identify func(home string) (AgentIdentity, bool)
}

// CheckPairedAgent decides, with the key held in memory, whether the paired
// agent may have it written into c.Home: the home's own agent repaired, or a
// home with no agent yet when every rule shared homes live by allows it. A
// refusal says the key was discarded; the identity is what agent.json will say.
func CheckPairedAgent(c PairedCheck, agentID, slug, organizationID string) (AgentIdentity, error) {
	identity := AgentIdentity{AgentID: agentID, Slug: slug, OrganizationID: organizationID}
	const discarded = "the key that arrived was not written; pair the agent again once that is settled"
	homes, err := ListHomes(HomeSources{UserHome: c.UserHome, UnitHomes: c.UnitHomes, GOOS: c.GOOS})
	if err != nil {
		return AgentIdentity{}, err
	}
	for _, home := range homes {
		if home.Refused != "" {
			return AgentIdentity{}, fmt.Errorf("%s — %s", home.Refused, discarded)
		}
	}
	current, err := ReadAgentIdentity(c.Home)
	// A home holding a key from before agent.json: its agent is named first, by
	// that key, so a key for another agent never replaces it unseen.
	if errors.Is(err, ErrNoAgentIdentity) && holdsKey(c.Home) {
		if c.Identify == nil {
			return AgentIdentity{}, fmt.Errorf("the home %s holds a key this companion cannot identify — start the companion there once so it records its agent, or, if that key no longer works (revoked or rotated), remove it with `uffici uninstall --home %s` — %s", c.Home, c.Home, discarded)
		}
		identified, ok := c.Identify(c.Home)
		if !ok {
			return AgentIdentity{}, fmt.Errorf("the home %s holds a key this companion could not identify — start the companion there once so it records its agent, or, if that key no longer works (revoked or rotated), remove it with `uffici uninstall --home %s` — %s", c.Home, c.Home, discarded)
		}
		current, err = identified, nil
	}
	if err == nil && current.AgentID != agentID {
		return AgentIdentity{}, fmt.Errorf("the home %s belongs to agent %q (%s), and the key is for agent %q (%s) — %s", c.Home, current.Slug, current.AgentID, slug, agentID, discarded)
	} else if err == nil {
		return identity, nil
	}
	if owner, ok := HomeOfAgent(homes, agentID); ok && !samePath(owner.Path, c.Home) {
		return AgentIdentity{}, fmt.Errorf("agent %q (%s) is already set up on this machine in %s — %s there", slug, agentID, owner.Path, discarded)
	}
	others := withoutHome(homes, c.Home)
	if err := shareCheck(ChooseHomeOptions{Plugin: c.Plugin, GatewayURL: c.GatewayURL}, others, PairingPreview{OrganizationID: organizationID}); err != nil {
		return AgentIdentity{}, fmt.Errorf("%w; %s", err, discarded)
	}
	return identity, nil
}

// OtherHomes reports whether the machine lists a home besides home: a setup
// there installs only a plugin that confines its commands (requirement 16).
func OtherHomes(src HomeSources, home string) (bool, error) {
	homes, err := ListHomes(src)
	if err != nil {
		return false, err
	}
	return len(withoutHome(homes, home)) > 0, nil
}

// shareCheck holds a new home to the rules every home of one user shares
// (#3426 requirements 16, 16a, 17). others are the machine's homes but this one.
func shareCheck(o ChooseHomeOptions, others []ListedHome, preview PairingPreview) error {
	if len(others) == 0 {
		return nil
	}
	const separate = "use a separate operating-system user for it"
	if o.Plugin == "" {
		return fmt.Errorf("this machine already runs another agent, and this plugin does not confine its commands, so it cannot share an operating-system user with it — %s. Nothing was paired", separate)
	}
	for _, home := range others {
		if home.Record == nil || !home.Record.IsPluginProcess() || home.Record.PluginFacts == nil || !home.Record.ConfinesCommands {
			return fmt.Errorf("the agent in %s runs a plugin that does not confine its commands, so no other agent may share this operating-system user — %s. Nothing was paired", home.Label(), separate)
		}
		if home.Identity == nil || home.Identity.OrganizationID == "" || home.Identity.OrganizationID != preview.OrganizationID {
			id := "an unidentified agent"
			if home.Identity != nil {
				id = "agent " + home.Identity.AgentID
			}
			return fmt.Errorf("this machine's home %s holds %s of another organization (or one it cannot tell); agents of different organizations belong under separate operating-system users — run `uffici uninstall --home %s` there, or set this agent up under another user. Nothing was paired", home.Path, id, home.Path)
		}
		if home.Record.GatewayURL != "" && strings.TrimRight(home.Record.GatewayURL, "/") != strings.TrimRight(o.GatewayURL, "/") {
			return fmt.Errorf("the agent in %s connects to %s and this one to %s; one machine runs one program for one agents gateway — nothing was paired", home.Label(), home.Record.GatewayURL, o.GatewayURL)
		}
	}
	return nil
}

// askTakeOver puts the takeover question (#3426 requirement 13) when the agent
// already answers from another installation. Read from the terminal device;
// `--yes` never answers it.
func askTakeOver(o ChooseHomeOptions, preview PairingPreview, say func(string, ...any)) error {
	if !preview.InstalledElsewhere {
		return nil
	}
	say("Agent %q is already set up on another installation.", preview.AgentSlug)
	say("From now on it will answer from this one, and the other will stop.")
	say("The other installation keeps its sign-in, its history and its folders")
	say("until you run `uffici uninstall --agent %s` there.", preview.AgentID)
	switch {
	case o.TakeOver:
		say("Continue? yes (--take-over)")
		return nil
	case o.DryRun:
		say("would ask: Continue? [y/N]")
		return nil
	}
	yes, answered := false, false
	if o.Confirm != nil {
		yes, answered = o.Confirm("Continue? [y/N] ")
	}
	if !answered {
		return fmt.Errorf("this question needs an answer and this run has no terminal to ask on — run it from a terminal, or add --take-over. Nothing was paired")
	}
	if !yes {
		return fmt.Errorf("not taken over; nothing was paired and the code was not used")
	}
	return nil
}

func withoutHome(homes []ListedHome, home string) []ListedHome {
	var out []ListedHome
	for _, h := range homes {
		if !samePath(h.Path, home) {
			out = append(out, h)
		}
	}
	return out
}

// samePath compares two homes by real path.
func samePath(a, b string) bool {
	ra, errA := realPath(a)
	rb, errB := realPath(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}

// holdsKey reports whether a home holds an agent key.
func holdsKey(home string) bool {
	_, err := os.Stat(filepath.Join(home, "agent-key"))
	return err == nil
}

// identityOfHome is the agent ChooseHome named for the home at path, from its
// agent.json or its key.
func identityOfHome(homes []ListedHome, path string) (AgentIdentity, bool) {
	for _, home := range homes {
		if home.Identity != nil && samePath(home.Path, path) {
			return *home.Identity, true
		}
	}
	return AgentIdentity{}, false
}
