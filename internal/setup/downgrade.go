package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DowngradeOptions is everything `uffici downgrade` decides from: the
// upgrade's machine facts and side effects, and the person's say.
type DowngradeOptions struct {
	UpgradeOptions
	// Yes is --yes: go ahead without asking. Without it a run asks through
	// ConfirmGoBack, whose empty answer is NO (#3537 review) — never the
	// restart question's Confirm, whose empty answer is yes — and a run with no
	// terminal (nil, or no answer) changes nothing and says to pass --yes.
	Yes           bool
	ConfirmGoBack func(question string) (yes, answered bool)
}

// Downgrade moves the companion and its plugin ONE released version back
// (#3527): to the newest release older than the installed one — from a stable
// release a stable one, from a prerelease (a development train) the build
// before it. It takes no version: going back further is a second run.
//
// 🔴 It runs in ONE process, the newer binary, which reads both plugins'
// manifests (an older binary may refuse a newer field). The plugin step is
// decided and done BEFORE the companion is swapped, so a refusal leaves both
// as they were. A version 2 plugin goes back to the folder the machine kept,
// once that folder's install steps pass against the current homes, and the
// version it leaves becomes the new kept one; a version 1 plugin is installed
// from its release.
func Downgrade(ctx context.Context, opts DowngradeOptions, out io.Writer) int {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }
	refuse := func(format string, args ...any) int {
		say("uffici downgrade: "+format, args...)
		return ExitConfig
	}
	fail := func(format string, args ...any) int {
		say("uffici downgrade: "+format, args...)
		return ExitFailed
	}

	record, err := ReadRecord(opts.CompanionHome)
	if errors.Is(err, ErrNoRecord) {
		return refuse("this machine has no setup record (%s); there is nothing to go back from", filepath.Join(opts.CompanionHome, RecordFile))
	}
	if err != nil {
		return fail("%v", err)
	}
	if record.IsPluginProcess() && record.PluginSource == PluginSourceDir {
		return refuse("the plugin was set up from the local folder %s; downgrade leaves a development setup alone", record.PluginPath)
	}
	// 🔴 A plugin upgrade still waiting for its first hello is the supervisor's
	// to finish or roll back; a downgrade writing the same record would race it
	// (#3537 review).
	if record.PendingUpgrade {
		return refuse("an upgrade is still finishing — run uffici doctor, then try again")
	}

	// ── Where one release back is ───────────────────────────────────────────
	target, err := opts.Release(CompanionRepo, "").PreviousRelease(ctx, opts.Current)
	switch {
	case errors.Is(err, ErrNoEarlierRelease):
		return refuse("%v", err)
	case err != nil && !IsReleaseVersion(opts.Current):
		return refuse("%v", err)
	case err != nil:
		return fail("%v", err)
	}
	if record.IsPluginProcess() && !knowsPluginProcess(target) {
		return refuse("this machine runs a plugin that is its own process, which uffici %s cannot run (it needs %s or newer) — nothing was changed", target, PluginProcessSince)
	}
	if refusal := MachineRefusal(target, opts.Homes); refusal != "" {
		return refuse("%s", refusal)
	}
	// One train: the plugin goes back to the same release.
	plugin := pluginState{target: target}
	if record.Harness != "" {
		plugin.repo = PluginRepoPrefix + record.Harness
		plugin.installed = installedPluginVersion(record)
		if record.IsPluginProcess() {
			plugin.repo = PluginRepoPrefix + record.Plugin
			plugin.installed = record.PluginVersion
		}
		plugin.move = plugin.installed != target
	}
	kept := record.IsPluginProcess() && plugin.move && record.PreviousPluginVersion == target && record.PreviousPluginPath != ""

	preview := fmt.Sprintf("companion %s → %s", opts.Current, target)
	if plugin.repo != "" {
		preview += fmt.Sprintf(", plugin %s %s → %s", strings.TrimPrefix(plugin.repo, PluginRepoPrefix), NonEmpty(plugin.installed, "not installed"), target)
	}
	say("%s (the release before %s)", preview, opts.Current)
	if kept {
		say("the plugin goes back to the folder this machine kept: %s", record.PreviousPluginPath)
	}
	if opts.DryRun {
		say("would fetch uffici %s and verify it, install plugin %s, replace %s, restart the companion's service and run uffici doctor — a dry run changes nothing on this machine", target, target, opts.Binary)
		return ExitOK
	}
	if !opts.Yes {
		noTerminal := func() int { return refuse("no terminal to ask on — run it again with --yes to go ahead") }
		if opts.ConfirmGoBack == nil {
			return noTerminal()
		}
		yes, answered := opts.ConfirmGoBack("Go back one release? [y/N] ")
		if !answered {
			return noTerminal()
		}
		if !yes {
			say("Nothing was changed.")
			return ExitOK
		}
	}

	do := func(what string, act func() error) error {
		say("step: %s", what)
		if err := act(); err != nil {
			return err
		}
		say("done: %s", what)
		return nil
	}

	// ── 1. The older companion, fetched and verified — not yet installed ────
	say("step: fetch uffici %s and verify it", target)
	binary, err := fetchCompanion(ctx, opts.UpgradeOptions, target)
	if err != nil {
		return fail("%v — nothing was changed", err)
	}

	// ── 2. The plugin, before the companion moves ───────────────────────────
	var installed installedPlugin
	switch {
	case !plugin.move:
	case kept:
		next, err := keptPluginStep(ctx, opts.UpgradeOptions, record, out)
		if err != nil {
			return fail("%v — nothing was changed: the companion and plugin %s stay as they were", err, plugin.installed)
		}
		record = next
	case record.IsPluginProcess():
		next, skipped, err := upgradePluginStep(ctx, opts.UpgradeOptions, record, target, out)
		switch {
		case err != nil:
			return fail("%v — nothing was changed: the companion and plugin %s stay as they were", err, plugin.installed)
		case skipped:
			say("no plugin for %s at %s; the installed one stays", record.Harness, target)
			plugin.move = false
		default:
			record = next
		}
	default:
		installed, err = installPlugin(ctx, Options{
			Harness: record.Harness, HarnessHome: record.HarnessHome, PluginVersion: target,
			PluginOptions: record.PluginOptions,
			GOOS:          opts.GOOS, UserHome: opts.UserHome, CompanionHome: opts.CompanionHome, Binary: opts.Binary, UID: opts.UID,
			Env: opts.Env, LookPath: opts.LookPath, Runner: opts.Runner,
			Release: func(repo string) Release { return opts.Release(repo, target) },
		}, out, do)
		if err != nil {
			return fail("%v — the companion stays %s; run uffici doctor to see the plugin", err, opts.Current)
		}
		record.HarnessHome, record.PluginDir = installed.home, installed.manifest.PluginDir
		if err := WriteRecord(opts.CompanionHome, record); err != nil {
			return fail("remembering the setup: %v", err)
		}
	}

	// ── 3. The companion, then one restart ──────────────────────────────────
	if err := do(fmt.Sprintf("replace %s with uffici %s", opts.Binary, target), func() error {
		return swapBinary(opts.Binary, binary)
	}); err != nil {
		// 🔴 The plugin has already moved (#3537 review): say so, never "nothing
		// changed" — the newer companion starts the older plugin at its next
		// restart, and an upgrade brings both forward again.
		if plugin.move {
			return fail("%v — the companion stays %s, but plugin %s is now %s; run uffici upgrade to bring it forward", err, opts.Current, strings.TrimPrefix(plugin.repo, PluginRepoPrefix), target)
		}
		return fail("%v — the companion stays %s", err, opts.Current)
	}
	if !record.Service {
		say("The companion was not installed as a service here: restart it yourself to run %s.", target)
		return ExitOK
	}
	restartedAt := time.Now()
	if err := installService(ctx, Options{
		GatewayURL: record.GatewayURL,
		Logs:       LogSettings{Shipping: record.LogShipping, HarnessLevel: record.HarnessLogLevel},
		GOOS:       opts.GOOS, UserHome: opts.UserHome, CompanionHome: opts.CompanionHome, Binary: opts.Binary, UID: opts.UID,
		Env: opts.Env, Runner: opts.Runner,
	}, do, out); err != nil {
		return fail("%v", err)
	}
	if record.IsPluginProcess() && plugin.move {
		helloAt, code := waitForPluginStart(ctx, opts.UpgradeOptions, "uffici downgrade", target, say)
		if code != ExitOK {
			return code
		}
		// 🔴 The older companion may predate the hello's time in the record
		// (#3531): never count a status the outgoing plugin wrote.
		if helloAt.Before(restartedAt) {
			helloAt = restartedAt
		}
		if !waitForPluginReady(ctx, opts.UpgradeOptions, target, helloAt, say) {
			return ExitOK
		}
	}
	harnessLine := "unchanged"
	if !record.IsPluginProcess() && plugin.move {
		harnessLine = restartHarness(ctx, harnessRestart{
			GOOS: opts.GOOS, UserHome: opts.UserHome, UID: opts.UID, Env: opts.Env, Runner: opts.Runner,
			Timeout: opts.RestartTimeout, Choice: opts.RestartHarness, Confirm: opts.Confirm, Pause: opts.Pause,
			Previous: plugin.installed,
		}, installed, do, say)
	}
	say("step: run uffici doctor")
	if opts.ExpectRunning != nil {
		opts.ExpectRunning(target)
	}
	if code := opts.Doctor(ctx); code != ExitOK {
		say("The downgrade itself is done. uffici doctor found a problem on this machine (its exit %d): its lines above say what.", code)
	}
	say("")
	say("companion  %s", describeDone(opts.Current, target))
	if plugin.repo != "" {
		now := plugin.installed
		if plugin.move {
			now = target
		}
		say("plugin     %s", describeDone(NonEmpty(plugin.installed, "not installed"), now))
		if !record.IsPluginProcess() {
			say("%-10s %s", record.Harness, harnessLine)
		}
	}
	return ExitOK
}

// keptPluginStep puts the plugin back to the folder the machine kept (#3527):
// its install steps run first, against the current data directory and instance
// home — a step that fails changes nothing — and only then the record names
// it, pending its first hello, keeping the version it leaves as the new
// previous one, so the supervisor's rollback goes forward again.
func keptPluginStep(ctx context.Context, opts UpgradeOptions, record Record, out io.Writer) (Record, error) {
	if _, err := os.Stat(record.PreviousPluginPath); err != nil {
		return record, fmt.Errorf("the kept plugin folder %s is gone", record.PreviousPluginPath)
	}
	m, err := InstalledManifest(Record{PluginPath: record.PreviousPluginPath})
	if err != nil {
		return record, err
	}
	if m.Version != record.PreviousPluginVersion {
		return record, fmt.Errorf("the kept plugin folder %s holds %s, not %s", record.PreviousPluginPath, m.Version, record.PreviousPluginVersion)
	}
	facts := probeFacts{PassEnv: m.Run.PassEnv, Env: opts.Env, GOOS: opts.GOOS}
	tools, err := checkRecordedTools(ctx, record.Requires, m.Requires, facts)
	if err != nil {
		return record, err
	}
	homes := PluginHomes{
		Root: filepath.Dir(record.PluginPath), DataDir: record.DataDir, InstanceHome: record.InstanceHome,
		Workspace: workspaceOf(opts.CompanionHome, opts.Env),
	}
	if err := checkRefusedHomes(m.RefuseHomeUnder.For(opts.GOOS), homes.paths(opts.CompanionHome)); err != nil {
		return record, err
	}
	vars := map[string]string{
		phPluginDir: record.PreviousPluginPath, phDataDir: homes.DataDir,
		phInstanceHome: homes.InstanceHome, phWorkspace: homes.Workspace,
	}
	if err := runInstallSteps(ctx, m, vars, record.PreviousPluginPath, tools, homes, opts.Env, opts.GOOS, record.PluginOptions, out); err != nil {
		return record, err
	}
	next := renderedFor(record, m, vars, opts.GOOS)
	next.PluginPath, next.PluginVersion = record.PreviousPluginPath, record.PreviousPluginVersion
	next.PreviousPluginPath, next.PreviousPluginVersion = record.PluginPath, record.PluginVersion
	next.PendingUpgrade, next.RolledBackPluginVersion = true, ""
	next.Requires = tools
	if err := WriteRecord(opts.CompanionHome, next); err != nil {
		return record, fmt.Errorf("remembering the setup: %w", err)
	}
	_, _ = fmt.Fprintf(out, "done: plugin %s back in %s; %s stays kept in %s; the companion starts it at its restart\n",
		next.PluginVersion, next.PluginPath, next.PreviousPluginVersion, next.PreviousPluginPath)
	return next, nil
}
