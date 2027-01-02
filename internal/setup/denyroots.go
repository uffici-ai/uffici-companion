package setup

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// The hello's `machine.denyRoots` bounds (#3426 requirement 22): over either the
// companion refuses to start its plugin, never sending a shortened list.
const (
	MaxDenyRoots     = 64
	MaxDenyRootBytes = 1024
)

// DenyRootSources are what MachineDenyRoots reads, injected for tests.
type DenyRootSources struct {
	// UserHome is the person's home directory.
	UserHome string
	// Home is this companion's $UFFICI_HOME.
	Home string
	// Workspace is this home's workspace as the daemon resolved it.
	Workspace string
	// Executable is the running program's path; empty leaves its folder out.
	Executable string
	// GOOS picks the service unit directory.
	GOOS string
	// XDGConfigHome is $XDG_CONFIG_HOME, read on Linux only.
	XDGConfigHome string
	// UnitHomes is HomeSources.UnitHomes: nil reads the service directory.
	UnitHomes []string
}

// MachineDenyRoots is the hello's `machine.denyRoots` (#3426 requirement 22):
// the folders a plugin never lets its harness read or write, each once, by
// real path where it exists and else as the absolute path under the real path
// of its existing parent. They are every agent's home on this machine and the
// two fixed roots that hold them, each home's workspace and instance home that
// sits outside it, the companion's program when it lies in the person's home,
// the service unit directory, `~/.ssh`, and every folder a listed home's plugin
// manifest declared. The companion names no harness's folder of its own.
//
// 🔴 Never logged, shipped or sent to the platform: it names folders.
func MachineDenyRoots(src DenyRootSources) ([]string, error) {
	if src.UserHome == "" {
		return nil, errors.New("cannot find your home directory")
	}
	homes, err := ListHomes(HomeSources{UserHome: src.UserHome, UnitHomes: src.UnitHomes, GOOS: src.GOOS})
	if err != nil {
		return nil, err
	}
	var out []string
	seen := map[string]bool{}
	add := func(path string) {
		if path == "" || !filepath.IsAbs(path) {
			return
		}
		resolved := realOrUnder(path)
		if !seen[resolved] {
			seen[resolved] = true
			out = append(out, resolved)
		}
	}
	userHome := realOrUnder(src.UserHome)

	add(src.Home)
	add(DefaultHome(src.UserHome))
	add(ProfilesRoot(src.UserHome))
	for _, home := range homes {
		add(home.Path)
	}
	addOutside := func(home, path string) {
		if path != "" && !samePath(path, home) && !within(realOrUnder(path), realOrUnder(home)) {
			add(path)
		}
	}
	addOutside(src.Home, src.Workspace)
	for _, home := range homes {
		record := home.Record
		if record == nil {
			continue
		}
		workspace := record.Workspace
		if workspace == "" {
			workspace = filepath.Join(home.Path, "workspace")
		}
		addOutside(home.Path, workspace)
		addOutside(home.Path, record.InstanceHome)
	}
	if src.Executable != "" {
		program := realOrUnder(src.Executable)
		// A system folder needs no entry (the person cannot write it), and one
		// like /opt/homebrew/bin must stay readable (#3673).
		if dir := filepath.Dir(program); within(dir, userHome) {
			add(dir)
		}
	}
	add(UnitDir(src.GOOS, src.UserHome, src.XDGConfigHome))
	add(filepath.Join(src.UserHome, ".ssh"))
	for _, home := range homes {
		if home.Record == nil || home.Record.PluginFacts == nil {
			continue
		}
		for _, entry := range home.Record.DenyRoots {
			if rest, ok := strings.CutPrefix(entry, "~/"); ok && rest != "" {
				add(filepath.Join(src.UserHome, filepath.FromSlash(rest)))
			}
		}
	}

	if len(out) > MaxDenyRoots {
		return nil, fmt.Errorf("this machine names %d folders an agent's harness must never reach, more than the %d a plugin can be told; remove an agent you no longer use with `uffici uninstall --agent <id>`", len(out), MaxDenyRoots)
	}
	for _, path := range out {
		if len(path) > MaxDenyRootBytes {
			return nil, fmt.Errorf("a folder an agent's harness must never reach has a path longer than %d bytes, which a plugin cannot be told; move that agent's folder to a shorter path", MaxDenyRootBytes)
		}
	}
	return out, nil
}

// UnitDir is the operating-system user's service unit directory.
func UnitDir(goos, userHome, xdgConfigHome string) string {
	switch goos {
	case "linux":
		if xdgConfigHome != "" && filepath.IsAbs(xdgConfigHome) {
			return filepath.Join(xdgConfigHome, "systemd", "user")
		}
		return filepath.Join(userHome, ".config", "systemd", "user")
	case "darwin":
		return filepath.Join(userHome, "Library", "LaunchAgents")
	default:
		return ""
	}
}

// realOrUnder is path's real path when it exists, else the path under the real
// path of its nearest existing parent (realPath); path itself when neither reads.
func realOrUnder(path string) string {
	if resolved, err := realPath(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// within reports whether path is strictly inside dir, lexically.
func within(path, dir string) bool {
	return !samePath(path, dir) && under(path, dir)
}
