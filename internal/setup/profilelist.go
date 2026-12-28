package setup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ProfileLines is `uffici profiles`' list (#3426 requirement 27): per home its
// agent, organization, folder, plugin and kind, whether the plugin confines its
// commands, the service's state and the key's. No secret and no address.
func ProfileLines(homes []ListedHome, runner Runner, goos string) []string {
	if len(homes) == 0 {
		return []string{"no agent is set up on this machine for this user"}
	}
	var lines []string
	for _, home := range homes {
		if home.Refused != "" {
			lines = append(lines, fmt.Sprintf("! %s", home.Refused))
			continue
		}
		name, id, org := "(no agent named yet)", "-", "-"
		if home.Identity != nil {
			name, id, org = home.Identity.Slug, home.Identity.AgentID, NonEmpty(home.Identity.OrganizationID, "-")
		}
		plugin, confines := "-", "no"
		if home.Record != nil {
			plugin = NonEmpty(strings.Trim(home.Record.Plugin+" / "+home.Record.Harness, " /"), "-")
			if home.Record.PluginFacts != nil && home.Record.ConfinesCommands {
				confines = "yes"
			}
		}
		lines = append(lines,
			name,
			"  agent id:          "+id,
			"  organization id:   "+org,
			"  folder:            "+home.Path,
			"  plugin / kind:     "+plugin,
			"  confines commands: "+confines,
			"  service:           "+serviceState(home.Path, runner, goos),
			"  key:               "+keyState(home.Path),
		)
	}
	return lines
}

func keyState(home string) string {
	info, err := os.Stat(filepath.Join(home, "agent-key"))
	switch {
	case err != nil:
		return "none"
	case info.Mode().Perm()&0o077 != 0:
		return "present, readable by other users (fix with chmod 600)"
	}
	return "present"
}

func serviceState(home string, runner Runner, goos string) string {
	if runner == nil {
		return "unknown"
	}
	label := ServiceName(home)
	var argv []string
	switch goos {
	case "linux":
		argv = []string{"systemctl", "--user", "is-active", "--quiet", label + ".service"}
	case "darwin":
		argv = []string{"launchctl", "print", "gui/" + strconv.Itoa(os.Getuid()) + "/" + label}
	default:
		return "unknown"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := runner.Run(ctx, argv[0], argv[1:]...); err != nil {
		return label + " (not running)"
	}
	return label + " (running)"
}

// InstallRefusal is the installer's question before it replaces the program
// (#3426 requirement 28): may this machine's homes move to version on gateway?
// Empty allows it.
func InstallRefusal(homes []ListedHome, gateway, version string) string {
	if version != "" {
		if refusal := MachineRefusal(version, homes); refusal != "" {
			return refusal
		}
	}
	if gateway == "" {
		return ""
	}
	for _, home := range homes {
		if home.Record != nil && home.Record.GatewayURL != "" && strings.TrimRight(home.Record.GatewayURL, "/") != strings.TrimRight(gateway, "/") {
			return fmt.Sprintf("the agent in %s connects to %s and this install is for %s; one machine runs one program for one agents gateway — nothing was changed", home.Label(), home.Record.GatewayURL, gateway)
		}
	}
	return ""
}
