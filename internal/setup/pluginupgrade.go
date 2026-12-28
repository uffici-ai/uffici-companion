package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/surface"
	"github.com/uffici-ai/uffici-companion/internal/waits"
)

// DefaultPendingWait bounds how long `uffici upgrade` waits, after the restart,
// for the new plugin's hello or its rollback (#3254 requirement 18).
const DefaultPendingWait = 75 * time.Second

// upgradeChanges is what moved besides the plugin.
type upgradeChanges struct {
	companion, gateway bool
	gatewayURL         string
}

// upgradePluginProcess is the rest of `uffici upgrade` for a version 2 plugin
// (#3254 requirement 18): the plugin step — fetch, unpack to its own version
// directory, re-check the recorded tools, the refused homes, the preflight and
// the install steps — then the record, and only THEN one restart of the
// service. A failed plugin step removes the new directory and leaves the
// record and the running plugin as they are.
func upgradePluginProcess(ctx context.Context, opts UpgradeOptions, record Record, plugin pluginState, changed upgradeChanges, do func(string, func() error) error, out io.Writer) int {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }
	fail := func(format string, args ...any) int {
		say("uffici upgrade: "+format, args...)
		return ExitFailed
	}
	pluginMoved := false
	if plugin.move {
		next, skipped, err := upgradePluginStep(ctx, opts, record, plugin.target, out)
		switch {
		case err != nil && changed.companion:
			// #3516: the binary was swapped before this step, and a process cannot
			// put its predecessor back — so the output says plainly what moved.
			return fail("%v — the plugin %s stays installed and running; the companion on disk is already %s (it was %s), and its service runs the previous one until it restarts",
				err, record.PluginVersion, opts.Current, NonEmpty(opts.FromVersion, "an earlier version"))
		case err != nil:
			return fail("%v — the plugin %s stays installed and running", err, record.PluginVersion)
		case skipped:
			say("no plugin for %s at %s; the installed one stays", record.Harness, plugin.target)
		case opts.DryRun:
		default:
			record, pluginMoved = next, true
		}
	}
	if !changed.companion && !changed.gateway && !pluginMoved {
		say("Nothing changed that the companion needs to restart for.")
		return ExitOK
	}
	if !record.Service {
		if pluginMoved || changed.companion {
			say("The companion was not installed as a service here: restart it yourself to run the new version.")
		}
		return ExitOK
	}
	setupOpts := Options{
		GatewayURL: changed.gatewayURL,
		Logs:       LogSettings{Shipping: record.LogShipping, HarnessLevel: record.HarnessLogLevel},
		GOOS:       opts.GOOS, UserHome: opts.UserHome, CompanionHome: opts.CompanionHome, Binary: opts.Binary, UID: opts.UID,
		Env: opts.Env, Runner: opts.Runner,
	}
	// One restart, after the record names the new plugin.
	if err := installService(ctx, setupOpts, do, out); err != nil {
		return fail("%v", err)
	}
	if opts.DryRun {
		say("would run uffici doctor — a dry run changes nothing on this machine")
		return ExitOK
	}
	if pluginMoved {
		helloAt, code := waitForPluginStart(ctx, opts, "uffici upgrade", plugin.target, say)
		if code != ExitOK {
			return code
		}
		// The doctor's "attached" is the plugin's `ready` (#3523): a plugin that
		// said hello may still be starting its harness, and a doctor run then
		// reports a fault the plugin does not have.
		if !waitForPluginReady(ctx, opts, plugin.target, helloAt, say) {
			return ExitOK
		}
	}
	say("step: run uffici doctor")
	return doctorAfterUpgrade(ctx, opts, say)
}

// doctorAfterUpgrade runs the doctor after an upgrade that did what it set out
// to do (#3516): the exit code is the upgrade's, and the doctor's verdict is
// its own line beside it.
func doctorAfterUpgrade(ctx context.Context, opts UpgradeOptions, say func(string, ...any)) int {
	if code := opts.Doctor(ctx); code != ExitOK {
		say("The upgrade itself is done. uffici doctor found a problem on this machine (its exit %d): its lines above say what.", code)
	}
	return ExitOK
}

// waitForPluginStart waits for the record's pendingUpgrade to clear: the new
// plugin said hello, or the companion rolled it back. It answers the instant
// the hello was accepted, which the ready wait counts from.
func waitForPluginStart(ctx context.Context, opts UpgradeOptions, command, target string, say func(string, ...any)) (time.Time, int) {
	bound := opts.PendingWait
	if bound == 0 {
		bound = DefaultPendingWait
	}
	say("step: wait for plugin %s to start (at most %s)", target, bound)
	deadline := time.Now().Add(bound)
	for {
		current, err := ReadRecord(opts.CompanionHome)
		if err == nil && !current.PendingUpgrade {
			if current.RolledBackPluginVersion == target {
				say(command+": plugin %s did not start, and the companion went back to %s", target, current.PluginVersion)
				return time.Time{}, ExitFailed
			}
			say("done: plugin %s started", target)
			if current.PreviousPluginVersion != "" {
				say("%s", previousKeptSentence(current.PreviousPluginVersion, current.PreviousPluginPath))
			}
			return current.PluginHelloAt, ExitOK
		}
		if time.Now().After(deadline) {
			say(command+": plugin %s has not said hello after %s — see uffici doctor", target, bound)
			return time.Time{}, ExitFailed
		}
		if err := waits.Sleep(ctx, 250*time.Millisecond); err != nil {
			return time.Time{}, ExitFailed
		}
	}
}

// previousKeptSentence tells the person why the previous plugin's folder is
// still on disk (#3525): it is kept for a rollback, and the next upgrade
// removes it. The doctor says the same.
func previousKeptSentence(version, path string) string {
	return fmt.Sprintf("The previous plugin %s stays in %s so the companion can go back to it if this one fails to start; the next upgrade removes it.", version, path)
}

// waitForPluginReady waits, after the new plugin's hello, for its status: the
// `ready` frame or its own not-ready report, made since the restart (#3523),
// bounded like the hello wait. It answers whether the doctor should run; past
// the bound it says the plugin is still starting, never a fault.
//
// `since` is the new plugin's hello (#3531 review): a status the OUTGOING
// plugin wrote while it stopped is older and never counts.
func waitForPluginReady(ctx context.Context, opts UpgradeOptions, target string, since time.Time, say func(string, ...any)) bool {
	bound := opts.PendingWait
	if bound == 0 {
		bound = DefaultPendingWait
	}
	say("step: wait for plugin %s to be ready (at most %s)", target, bound)
	stateDir := filepath.Join(opts.CompanionHome, surface.StateDir)
	deadline := time.Now().Add(bound)
	for {
		status, err := surface.ReadPluginStatus(stateDir)
		if err == nil && status.Reported && !status.Since.Before(since) {
			if status.Ready {
				say("done: plugin %s is ready", target)
			}
			return true
		}
		if time.Now().After(deadline) {
			say("Plugin %s is still starting after %s. Run uffici doctor in a minute to see it ready.", target, bound)
			return false
		}
		if err := waits.Sleep(ctx, 250*time.Millisecond); err != nil {
			return false
		}
	}
}

// upgradePluginStep installs the target version beside the current one and
// returns the record naming it, pending its first hello. skipped is a release
// with no asset for this kind (#3254 requirement 40).
func upgradePluginStep(ctx context.Context, opts UpgradeOptions, record Record, target string, out io.Writer) (Record, bool, error) {
	release := opts.Release(PluginRepoPrefix+record.Plugin, target)
	asset := pluginAsset(record.Plugin, record.Harness)
	if opts.DryRun {
		return record, false, nil
	}
	// The target is the folder this machine kept (#3527): a downgrade left the
	// newer version there, and going forward again takes it back the same way.
	if record.PreviousPluginPath != "" && record.PreviousPluginVersion == strings.TrimPrefix(target, "v") {
		next, err := keptPluginStep(ctx, opts, record, out)
		return next, false, err
	}
	_, _ = fmt.Fprintf(out, "fetching %s from %s\n", asset, release.Describe())
	data, signedVersion, err := release.FetchSigned(ctx, asset)
	if errors.Is(err, errAssetNotListed) {
		return record, true, nil
	}
	if err != nil {
		return record, false, err
	}
	stage, err := os.MkdirTemp("", "uffici-plugin-")
	if err != nil {
		return record, false, err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	top, err := extractTar(data, stage, strings.TrimSuffix(asset, ".tar.gz"))
	if err != nil {
		return record, false, fmt.Errorf("unpacking %s: %w", asset, err)
	}
	staged := &stagedPlugin{dir: top, cleanup: func() {}, source: PluginSourceRelease, version: signedVersion}
	setupLike := Options{Harness: record.Harness, CompanionHome: opts.CompanionHome, Env: opts.Env, GOOS: opts.GOOS}
	if err := staged.check(setupLike, PluginRepoPrefix+record.Plugin, asset, signedVersion); err != nil {
		return record, false, err
	}
	// The data directory and the instance home are the recorded ones: an
	// upgrade never replaces them.
	staged.homes.Root = filepath.Dir(record.PluginPath)
	staged.homes.DataDir, staged.homes.InstanceHome = record.DataDir, record.InstanceHome
	if err := checkRefusedHomes(staged.manifest.RefuseHomeUnder.For(opts.GOOS), staged.homes.paths(opts.CompanionHome)); err != nil {
		return record, false, err
	}
	m := staged.manifest
	facts := probeFacts{PassEnv: m.Run.PassEnv, Env: opts.Env, GOOS: opts.GOOS}
	if staged.tools, err = checkRecordedTools(ctx, record.Requires, m.Requires, facts); err != nil {
		return record, false, err
	}
	attended := opts.Confirm != nil
	if noticeDigest(staged.notice) != record.NoticeConfirmed {
		if attended {
			_, _ = fmt.Fprintln(out, "The plugin's notice changed:")
			_, _ = fmt.Fprintln(out, strings.TrimRight(staged.notice, "\n"))
		} else {
			slog.New(slog.NewTextHandler(out, nil)).Warn("the plugin's notice changed; uffici doctor shows the new one",
				slog.String("event", "upgrade.plugin_notice_changed"), slog.String("version", signedVersion))
		}
	}
	if m.Preflight != nil {
		var stepOut io.Writer
		if attended {
			stepOut = out
		}
		if err := runPreflight(ctx, staged, opts.Env, opts.GOOS, stepOut, staged.tools); err != nil {
			return record, false, err
		}
	}
	versionDir := staged.homes.Version(signedVersion)
	if _, err := os.Stat(versionDir); err == nil && versionDir != record.PreviousPluginPath {
		// A directory left by an earlier attempt is not one a plugin runs from:
		// the current and the previous ones are never touched.
		if versionDir == record.PluginPath {
			return record, false, fmt.Errorf("plugin %s is the one installed", signedVersion)
		}
		if err := os.RemoveAll(versionDir); err != nil {
			return record, false, err
		}
	}
	if versionDir == record.PreviousPluginPath {
		return record, false, fmt.Errorf("plugin %s is the previous one this machine keeps to roll back to; pin another version", signedVersion)
	}
	if err := installPluginVersion(ctx, staged, Options{Env: opts.Env, GOOS: opts.GOOS, PluginOptions: record.PluginOptions}, out); err != nil {
		return record, false, err
	}
	vars := staged.vars(versionDir)
	next := record
	next.PreviousPluginPath, next.PreviousPluginVersion = record.PluginPath, record.PluginVersion
	next.PluginPath, next.PluginVersion, next.PendingUpgrade = versionDir, m.Version, true
	next.Requires = staged.tools
	next.RunStep = &PluginStep{Command: renderAll(m.Run.Command, vars), Env: renderEnvMap(m.Run.Env, vars)}
	next.SignInStep, next.DoctorStep = renderStep(m.SignIn, vars), renderStep(m.Doctor, vars)
	next.UninstallStep = renderStep(m.Uninstall, vars)
	next.SignInCommandHint = nil
	if len(m.SignInCommandHint) > 0 {
		next.SignInCommandHint = renderAll(m.SignInCommandHint, vars)
	}
	next.RefuseHomeUnder = m.RefuseHomeUnder.For(opts.GOOS)
	next.PluginFacts = &PluginFacts{ConfinesCommands: m.ConfinesCommands, DenyRoots: append([]string{}, m.DenyRoots...)}
	if err := WriteRecord(opts.CompanionHome, next); err != nil {
		_ = os.RemoveAll(versionDir)
		return record, false, fmt.Errorf("remembering the setup: %w", err)
	}
	_, _ = fmt.Fprintf(out, "done: plugin %s installed in %s; the companion starts it at its restart\n", m.Version, versionDir)
	return next, false, nil
}
