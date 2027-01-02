package setup

import (
	"fmt"
	"slices"
)

// Selection is how a command names the home it works on (#3426 requirement 24).
type Selection struct {
	// Home is `--home`; Agent is `--agent <slug or id>`; EnvHome is
	// `$UFFICI_HOME`, which is how a service unit names its home.
	Home, Agent, EnvHome string
	// CoverAll lets a command with no selection work on every home (doctor,
	// profiles, upgrade); without it, several homes need a selection.
	CoverAll bool
	// Command names the command in a refusal.
	Command string
}

// SelectHomes answers the homes a command works on: one named home, or — with
// no selection on a machine with several — every home for a command that
// covers all, else a refusal naming `--agent`. A machine with no home answers
// the default home, as before.
func SelectHomes(src HomeSources, s Selection) ([]string, error) {
	if s.Agent != "" && s.Home != "" {
		return nil, fmt.Errorf("%s takes --agent or --home, not both", s.Command)
	}
	if s.Home != "" {
		return []string{s.Home}, nil
	}
	if s.Agent == "" && s.EnvHome != "" {
		return []string{s.EnvHome}, nil
	}
	homes, err := ListHomes(src)
	if err != nil {
		return nil, err
	}
	if s.Agent != "" {
		home, err := SelectHome(homes, s.Agent)
		if err != nil {
			return nil, err
		}
		return []string{home.Path}, nil
	}
	homes = slices.DeleteFunc(homes, func(h ListedHome) bool { return h.Refused != "" })
	switch {
	case len(homes) == 0:
		return []string{DefaultHome(src.UserHome)}, nil
	case len(homes) == 1:
		return []string{homes[0].Path}, nil
	case s.CoverAll:
		paths := make([]string, 0, len(homes))
		for _, h := range homes {
			paths = append(paths, h.Path)
		}
		return paths, nil
	}
	return nil, fmt.Errorf("this machine runs %d agents; name one with `%s --agent <short name or id>` (`uffici profiles` lists them)", len(homes), s.Command)
}

// MachineNotice is what every report of several homes says (#3426 requirement
// 27): how the homes are kept apart, and — flagged — homes of another
// organization than the first one's.
func MachineNotice(homes []ListedHome) []string {
	if len(homes) < 2 {
		return nil
	}
	lines := []string{
		fmt.Sprintf("This machine runs %d agents under one operating-system user. They are separate agents kept apart by each plugin's confinement of its commands, not by the operating system: a setting that widens an agent from its page (extra folders, network, approvals that let a person approve an unconfined command) widens what it can reach on this machine. Agents of different organizations belong under separate operating-system users.", len(homes)),
	}
	org := ""
	for _, home := range homes {
		if home.Identity == nil {
			lines = append(lines, fmt.Sprintf("! %s names no agent yet: its organization cannot be told", home.Path))
			continue
		}
		if org == "" {
			org = home.Identity.OrganizationID
			continue
		}
		if home.Identity.OrganizationID != org {
			lines = append(lines, fmt.Sprintf("! agent %s (%s) is of another organization than the other agents here — set it up under a separate operating-system user (`uffici uninstall --agent %s` removes it here)", home.Identity.Slug, home.Identity.AgentID, home.Identity.AgentID))
		}
	}
	return lines
}

// OrgConflict is why this home may not start or sign in (#3426 requirement
// 16a): another listed home holds an agent of another organization — an agent
// transferred since both were set up. Empty allows it.
func OrgConflict(homes []ListedHome, home string) string {
	var own *AgentIdentity
	for _, h := range homes {
		if samePath(h.Path, home) {
			own = h.Identity
		}
	}
	if own == nil || own.OrganizationID == "" {
		return ""
	}
	for _, h := range homes {
		if samePath(h.Path, home) || h.Identity == nil || h.Identity.OrganizationID == "" || h.Identity.OrganizationID == own.OrganizationID {
			continue
		}
		return fmt.Sprintf("agent %s on this machine is of another organization than this one; agents of different organizations belong under separate operating-system users — remove it here with `uffici uninstall --agent %s`, or set this agent up under another operating-system user", h.Identity.AgentID, h.Identity.AgentID)
	}
	return ""
}
