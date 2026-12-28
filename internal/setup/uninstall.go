package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/uffici-ai/uffici-companion/internal/created"
)

// HomeOwnFiles are the companion's own entries in its home (#3427 requirement
// 6): removed by name by `uffici uninstall`, never by reading them. Anything
// else in the home is removed only when it is a directory marked for the home.
var HomeOwnFiles = []string{
	"agent-key", "wire-token", "wire.sock", "instance-id", AgentFile, RecordFile, PolicyFile, "state", "sigstore", created.Marker,
}

// homeOwnPattern matches a key file a write left behind half done.
var homeOwnPattern = regexp.MustCompile(`^\.agent-key-[0-9]+$|^\.uffici-created\..+$`)

// WorkspaceOwnEntries are the names the companion itself puts in a workspace.
var WorkspaceOwnEntries = []string{"conversations", "files", ".uffici", created.Marker}

// canonicalID is a conversation's folder name: a lower-case UUID.
var canonicalID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// FolderOwnEntry reports whether name is what the companion puts in
// `conversations/` or `files/`: a conversation's folder, or the marker.
func FolderOwnEntry(name string) bool { return name == created.Marker || canonicalID.MatchString(name) }

// WorkspaceOwnEntry reports whether name is one the companion puts in a workspace.
func WorkspaceOwnEntry(name string) bool { return slices.Contains(WorkspaceOwnEntries, name) }

// UninstallOptions is `uffici uninstall`'s world, every side effect injected.
type UninstallOptions struct {
	// Home is the home being removed, as every subcommand resolves it.
	Home string
	// UserHome is the person's home directory: where the service unit, the
	// default home and the other homes are.
	UserHome string
	// Workspace is the workspace the daemon would use, and WorkspaceNamed
	// whether a person named it (UFFICI_WORKSPACE).
	Workspace      string
	WorkspaceNamed bool
	// Executable is the running program's path; InstallPrefix the installer's
	// `UFFICI_INSTALL_PREFIX`, empty for its default.
	Executable    string
	InstallPrefix string
	GOOS, UID     string
	Yes           bool
	// Confirm asks for the typed confirmation; nil is no terminal.
	Confirm func(prompt string) (string, bool)
	Out     io.Writer
	Runner  Runner
	// PluginStep runs the plugin's uninstall step; ErrNoUninstallStep is none.
	PluginStep func(ctx context.Context) error
	// StopPlugin stops a plugin process the companion left running.
	StopPlugin func()
	// DaemonRunning reports whether a companion still serves this home.
	DaemonRunning func() bool
}

// UninstallConfirmWord is what a person types to go ahead.
const UninstallConfirmWord = "uninstall"

// uninstallPlan is what an uninstall removes, and what it leaves with why.
type uninstallPlan struct {
	unit     string
	unitCmds [][]string
	// unitActive asks the service manager, changing nothing, whether the unit
	// runs now: exit status 0 is yes.
	unitActive []string
	removeDirs []string
	removeOwn  []string
	removeHome bool
	program    string
	leave      []leftEntry
}

type leftEntry struct{ path, why string }

// ErrUninstallRefused is an uninstall that removed nothing.
var ErrUninstallRefused = errors.New("nothing was removed")

// Uninstall removes one home from the machine (#3427 requirement 6): its
// service, the plugin's own clean-up, every directory marked for it and the
// companion's own files, the home when then empty, and the program when it is
// the installer's and no other home remains. It says what it will remove and
// what it leaves before it removes anything, and asks.
func Uninstall(ctx context.Context, o UninstallOptions) error {
	plan, err := planUninstall(o)
	if err != nil {
		return err
	}
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(o.Out, format+"\n", args...) }
	say("uffici uninstall removes the companion's home %s from this machine.", o.Home)
	say("It will remove:")
	if plan.unit != "" {
		say("  the service %s (%s)", ServiceName(o.Home), plan.unit)
	}
	for _, path := range append(append([]string{}, plan.removeDirs...), plan.removeOwn...) {
		say("  %s", path)
	}
	if plan.removeHome {
		say("  %s, once it is empty", o.Home)
	}
	if plan.program != "" {
		say("  the program %s", plan.program)
	}
	if len(plan.leave) > 0 {
		say("It will leave:")
		for _, left := range plan.leave {
			say("  %s — %s", left.path, left.why)
		}
	}
	if !o.Yes {
		if o.Confirm == nil {
			say("There is no terminal to confirm on: run `uffici uninstall --yes` to go ahead.")
			return ErrUninstallRefused
		}
		answer, ok := o.Confirm(fmt.Sprintf("Type %q to remove it: ", UninstallConfirmWord))
		if !ok || strings.TrimSpace(answer) != UninstallConfirmWord {
			say("Nothing was removed.")
			return ErrUninstallRefused
		}
	}
	// 🔴 A companion started by hand is found BEFORE anything changes: refused,
	// with nothing removed. One that answers while this home's service is active
	// is that service's own — a home's socket holds one companion.
	if o.DaemonRunning != nil && o.DaemonRunning() && !unitActive(ctx, o, plan) {
		say("A companion started by hand still serves %s: stop it, then run uffici uninstall again. Nothing was removed.", o.Home)
		return ErrUninstallRefused
	}
	// 🔴 Nothing left running: the service first, then any plugin it ran.
	if plan.unit != "" {
		for _, argv := range plan.unitCmds {
			_, _ = o.Runner.Run(ctx, argv[0], argv[1:]...)
		}
		if err := os.Remove(plan.unit); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("removing the service %s: %w", plan.unit, err)
		}
		say("removed the service %s", ServiceName(o.Home))
	}
	if o.StopPlugin != nil {
		o.StopPlugin()
	}
	if o.DaemonRunning != nil && o.DaemonRunning() {
		removedService := ""
		if plan.unit != "" {
			removedService = fmt.Sprintf(" The service %s was stopped and removed;", ServiceName(o.Home))
		}
		say("A companion still serves %s after its service stopped:%s stop it, then run uffici uninstall again. No folder was removed.", o.Home, removedService)
		return ErrUninstallRefused
	}
	if o.PluginStep != nil {
		switch err := o.PluginStep(ctx); {
		case err == nil:
			say("the plugin's own clean-up ran")
		case errors.Is(err, ErrNoUninstallStep), errors.Is(err, ErrNoRecord):
		default:
			// A closed reason: the step's own error can carry a harness's output.
			say("the plugin's own clean-up did not complete (%s); going on", uninstallStepReason(err))
		}
	}
	var failed []string
	for _, path := range append(append([]string{}, plan.removeDirs...), plan.removeOwn...) {
		if err := os.RemoveAll(path); err != nil {
			failed = append(failed, path)
		}
	}
	if plan.removeHome {
		if err := os.Remove(o.Home); err != nil && !errors.Is(err, fs.ErrNotExist) {
			say("%s was left: it is not empty", o.Home)
			for _, name := range entryNames(o.Home) {
				say("  %s", filepath.Join(o.Home, name))
			}
		}
	}
	if plan.program != "" {
		if err := os.Remove(plan.program); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failed = append(failed, plan.program)
		}
	}
	// The home leaves the machine's list once it is gone (#3426 requirement 29).
	if _, err := os.Stat(o.Home); errors.Is(err, fs.ErrNotExist) && o.UserHome != "" {
		if err := ForgetElsewhere(o.UserHome, o.Home); err != nil {
			say("could not drop %s from %s", o.Home, filepath.Join(ProfilesRoot(o.UserHome), ElsewhereFile))
		}
	}
	for _, path := range failed {
		say("could not remove %s", path)
	}
	say("Done. The agent's key is still valid on Uffici until you rotate it or delete the agent in the portal.")
	say("Only what the companion created was removed: anything an approved command or an extra write folder changed on this machine stays.")
	if len(failed) > 0 {
		return fmt.Errorf("%d path(s) could not be removed", len(failed))
	}
	return nil
}

// unitActive asks the service manager whether the home's unit runs now; no
// unit, or no answer, is no.
func unitActive(ctx context.Context, o UninstallOptions, plan uninstallPlan) bool {
	if plan.unit == "" || len(plan.unitActive) == 0 || o.Runner == nil {
		return false
	}
	_, err := o.Runner.Run(ctx, plan.unitActive[0], plan.unitActive[1:]...)
	return err == nil
}

// uninstallStepReason is a closed word for a step that did not complete.
func uninstallStepReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, context.Canceled):
		return "interrupted"
	default:
		return "it failed"
	}
}

// planUninstall decides, reading only names, markers and the service unit.
func planUninstall(o UninstallOptions) (uninstallPlan, error) {
	var plan uninstallPlan
	home := filepath.Clean(o.Home)
	info, err := os.Lstat(home)
	if err != nil || !info.IsDir() {
		return plan, fmt.Errorf("%s is not a companion home on this machine", home)
	}
	plan.unit, plan.unitCmds, plan.unitActive = serviceUnitFor(o, home)

	removing := map[string]bool{}
	workspace := filepath.Clean(o.Workspace)
	insideHome := o.Workspace != "" && created.Within(workspace, home)
	if o.Workspace != "" {
		switch {
		// 🔴 Never a workspace a person named, marked or not: it is theirs, and
		// only the companion's own folders in it go.
		case !o.WorkspaceNamed && created.Names(workspace, home):
			plan.removeDirs = append(plan.removeDirs, workspace)
			removing[workspace] = true
		default:
			for _, name := range []string{"conversations", "files"} {
				dir := filepath.Join(workspace, name)
				if created.Names(dir, home) {
					plan.removeDirs = append(plan.removeDirs, dir)
				} else if _, err := os.Lstat(dir); err == nil {
					// Not the companion's: only the folders it made inside, a
					// conversation's own among them, go — the rule an
					// organization change keeps too.
					for _, entry := range entryNames(dir) {
						if sub := filepath.Join(dir, entry); created.Names(sub, home) {
							plan.removeDirs = append(plan.removeDirs, sub)
						}
					}
					plan.leave = append(plan.leave, leftEntry{dir, "not created by the companion; only its own folders in it are removed"})
				}
			}
			if owner := filepath.Join(workspace, ".uffici", "owner"); ownerNames(owner, home) {
				plan.removeOwn = append(plan.removeOwn, owner)
			}
			if _, err := os.Lstat(workspace); err == nil {
				why := "a folder the companion did not create; only its own folders in it are removed"
				if o.WorkspaceNamed {
					why = "the workspace you named; only the companion's own folders in it are removed"
				}
				plan.leave = append(plan.leave, leftEntry{workspace, why})
			}
		}
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		return plan, err
	}
	leftInHome := false
	for _, entry := range entries {
		path := filepath.Join(home, entry.Name())
		switch {
		case removing[path]:
		case insideHome && path == workspace:
			leftInHome = true
		case slices.Contains(HomeOwnFiles, entry.Name()) || homeOwnPattern.MatchString(entry.Name()):
			plan.removeOwn = append(plan.removeOwn, path)
		case entry.IsDir() && created.Names(path, home):
			plan.removeDirs = append(plan.removeDirs, path)
		default:
			leftInHome = true
			why := "not the companion's: it was not created and marked by it"
			if entry.Type()&fs.ModeSymlink != 0 {
				why = "a link: never followed or removed"
			}
			plan.leave = append(plan.leave, leftEntry{path, why})
		}
	}
	plan.removeHome = !leftInHome
	if !plan.removeHome {
		plan.leave = append(plan.leave, leftEntry{home, "it still holds what is left above"})
	}
	program, why := programFor(o, home)
	if program != "" {
		plan.program = program
	} else if why.path != "" {
		plan.leave = append(plan.leave, why)
	}
	sort.Strings(plan.removeDirs)
	sort.Strings(plan.removeOwn)
	return plan, nil
}

// serviceUnitFor is the service unit and the commands that stop and unload it,
// when the unit on this machine is this home's — it names the home it runs.
func serviceUnitFor(o UninstallOptions, home string) (string, [][]string, []string) {
	var path, names string
	var cmds [][]string
	var active []string
	label := ServiceName(home)
	switch o.GOOS {
	case "linux":
		path = filepath.Join(o.UserHome, ".config", "systemd", "user", label+".service")
		names = `Environment="UFFICI_HOME=` + unitEscape(home) + `"`
		cmds = [][]string{
			{"systemctl", "--user", "disable", "--now", label + ".service"},
			{"systemctl", "--user", "daemon-reload"},
		}
		active = []string{"systemctl", "--user", "is-active", "--quiet", label + ".service"}
	case "darwin":
		path = filepath.Join(o.UserHome, "Library", "LaunchAgents", label+".plist")
		names = `<key>UFFICI_HOME</key><string>` + xmlEscape(home) + `</string>`
		cmds = [][]string{{"launchctl", "bootout", "gui/" + o.UID + "/" + label}}
		active = []string{"launchctl", "print", "gui/" + o.UID + "/" + label}
	default:
		return "", nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), names) {
		return "", nil, nil
	}
	return path, cmds, active
}

// programFor is the program to remove: the one the installer put in place, when
// no other home remains. Otherwise it answers why the program stays.
func programFor(o UninstallOptions, home string) (string, leftEntry) {
	if o.Executable == "" {
		return "", leftEntry{}
	}
	prefix := o.InstallPrefix
	if prefix == "" {
		prefix = filepath.Join(o.UserHome, ".local")
	}
	installed := filepath.Join(prefix, "bin", "uffici")
	running := resolvedOrClean(o.Executable)
	if running != resolvedOrClean(installed) {
		return "", leftEntry{running, "not the program the installer put in " + installed}
	}
	others := otherHomes(o.UserHome, home)
	if len(others) > 0 {
		return "", leftEntry{running, fmt.Sprintf("%d other companion home(s) on this machine still use it", len(others))}
	}
	return running, leftEntry{}
}

// otherHomes are the homes other than home: `~/.uffici` and every real
// directory directly under `~/.uffici-profiles/`.
func otherHomes(userHome, home string) []string {
	self := resolvedOrClean(home)
	var others []string
	candidates := []string{filepath.Join(userHome, ".uffici")}
	if entries, err := os.ReadDir(filepath.Join(userHome, ".uffici-profiles")); err == nil {
		for _, entry := range entries {
			if entry.IsDir() && entry.Type()&fs.ModeSymlink == 0 {
				candidates = append(candidates, filepath.Join(userHome, ".uffici-profiles", entry.Name()))
			}
		}
	}
	// Every home the machine's list names (#3426 requirement 11): a home set up
	// elsewhere, or found through a service unit, keeps the program too.
	if listed, err := ListHomes(HomeSources{UserHome: userHome, GOOS: runtime.GOOS}); err == nil {
		for _, h := range listed {
			candidates = append(candidates, h.Path)
		}
	}
	seen := map[string]bool{}
	for _, candidate := range candidates {
		if seen[resolvedOrClean(candidate)] {
			continue
		}
		seen[resolvedOrClean(candidate)] = true
		info, err := os.Lstat(candidate)
		if err != nil || !info.IsDir() || resolvedOrClean(candidate) == self {
			continue
		}
		others = append(others, candidate)
	}
	return others
}

// ownerNames reports whether a workspace's owner file names home (#3426).
func ownerNames(path, home string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	text := strings.TrimSpace(string(raw))
	return text == created.HomeID(home) || text == filepath.Clean(home)
}

func entryNames(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func resolvedOrClean(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// RecordedPluginDirs are the directories `uffici setup` made for the plugin the
// record names, inside the companion's home: the plugins' and their data's
// folders, and the instance home with each folder above it up to the home. A
// companion from before the `.uffici-created` marker back-fills them at start,
// because the record is the proof that setup created them. A path outside the
// home is never named.
func RecordedPluginDirs(home string, record Record) []string {
	if !record.IsPluginProcess() {
		return nil
	}
	home = filepath.Clean(home)
	dirs := []string{filepath.Join(home, PluginsDir), filepath.Join(home, PluginDataDir)}
	for dir := filepath.Clean(record.InstanceHome); created.Within(dir, home) && dir != home; dir = filepath.Dir(dir) {
		dirs = append(dirs, dir)
	}
	return dirs
}
