package setup

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ExitUpgradeAvailable is `uffici upgrade --check`'s answer when an upgrade
// exists, so a cron or an operator can ask cheaply (#2250).
const ExitUpgradeAvailable = 10

// CompanionRepo is the companion's own release repository.
const CompanionRepo = "uffici-companion"

// DefaultRestartTimeout bounds the harness restart: a service manager's restart
// returns in seconds, and one that does not is not left to hang the upgrade.
const DefaultRestartTimeout = 3 * time.Minute

// UpgradeOptions is everything `uffici upgrade` decides from, every machine fact
// and side effect injected, like setup's.
type UpgradeOptions struct {
	// Check only reports installed versus latest and changes nothing.
	Check bool
	// Homes is every home on this machine (#3426): the program's version is
	// decided over all of them. AllHomes hands over with --all-homes, so the
	// new program finishes every home and not only this one.
	Homes    []ListedHome
	AllHomes bool
	// DryRun announces every step and performs none.
	DryRun bool
	// Version pins the companion release; PluginVersion the plugin's. Empty is
	// the latest STABLE release (#3527): a prerelease only by name, and a name
	// only forward — except on the handover (FromVersion), which installs exactly
	// what the previous binary chose.
	Version, PluginVersion string
	// GatewayURL is the --gateway-url flag; empty resolves it from the
	// environment, the setup record, then DefaultGatewayURL (ResolveGateway).
	GatewayURL string
	// Gateway asks an agents gateway which release its machines run; nil asks
	// through the companion's Release (Release.GatewayVersion).
	Gateway func(ctx context.Context, gatewayURL string) (GatewayRelease, error)
	// Current is this binary's version.
	Current string
	// FromVersion is the version the previous binary had, when this run is the
	// new binary taking over after the replace; empty otherwise.
	FromVersion string

	GOOS, GOARCH, UserHome, CompanionHome, Binary, UID string
	Env                                                func(string) string
	LookPath                                           func(string) (string, error)

	Runner Runner
	// Release names one repository's release, at a version (empty: the latest).
	Release func(repo, version string) Release
	// Exec replaces this process with the new binary; it returns only on failure.
	Exec   func(binary string, args []string) error
	Doctor func(ctx context.Context) int
	// ExpectRunning tells the doctor which version the restarted service must
	// report, when that is not this binary's (a downgrade's); nil leaves it.
	ExpectRunning func(version string)
	// RunningVersion is the version the companion serving this home reports,
	// and whether one answered. Nil answers nothing.
	RunningVersion func(ctx context.Context) (string, bool)
	// RestartTimeout bounds the harness restart; zero is DefaultRestartTimeout.
	RestartTimeout time.Duration
	// PendingWait bounds the wait for a new version 2 plugin's hello or its
	// rollback; zero is DefaultPendingWait.
	PendingWait time.Duration
	// RestartHarness is the person's say on restarting the harness (#2278);
	// Confirm asks when that is RestartAsk. Nil Confirm is a run with no
	// terminal: the harness is not restarted.
	RestartHarness RestartChoice
	Confirm        func(question string) (yes, answered bool)
	// Pause waits at the terminal while the person restarts a harness the
	// companion cannot restart itself (#2688); false when nobody answered.
	Pause func(lead []string, prompt string) bool
}

// Upgrade moves the companion and the attached harness's plugin to their latest
// releases, re-applies the plugin's harness settings, restarts both and says
// what changed (#2250). It needs no flags: the setup record names the harness,
// its home and the agents host. It keeps the agent key and never pairs.
//
// 🔴 It runs in TWO processes. The binary it replaces is the one running, and
// that binary does not know the manifest fields a newer plugin release may
// carry — a manifest refuses what it does not know. So the old binary only
// replaces itself and hands over (Exec) to the new one, which installs the
// plugin, restarts and reports: the same handover install.sh makes to setup.
func Upgrade(ctx context.Context, opts UpgradeOptions, out io.Writer) int {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }
	fail := func(format string, args ...any) int {
		say("uffici upgrade: "+format, args...)
		return ExitFailed
	}

	record, err := ReadRecord(opts.CompanionHome)
	if errors.Is(err, ErrNoRecord) {
		say("uffici upgrade: this machine has no setup record (%s), so there is nothing to read the harness and the agents host from.", filepath.Join(opts.CompanionHome, RecordFile))
		say("Run the setup line once — it keeps the agent key and pairs nothing — and upgrade from then on:")
		say("  uffici setup --no-pair --harness <the kind your portal's install line names> --gateway-url <your agents host>")
		return ExitConfig
	}
	if err != nil {
		return fail("%v", err)
	}

	// ── Which gateway, and what it runs (information only, #3527) ───────────
	gateway, from := ResolveGateway(opts.GatewayURL, opts.Env, record.GatewayURL)
	gatewayChanged := gateway != record.GatewayURL
	say("agents gateway: %s (%s)", gateway, from)
	// The gateway's version no longer chooses: no version named is the latest
	// stable release, whatever the gateway runs, so one executable behaves the
	// same against every cell. Asked once, for this line; a handover asks nothing.
	if opts.FromVersion == "" {
		ask := opts.Gateway
		if ask == nil {
			ask = opts.Release(CompanionRepo, "").GatewayVersion
		}
		say("%s", askGateway(ctx, ask, gateway).Line())
	}

	// ── What is installed, and what is released ─────────────────────────────
	companionPin := pinOf(opts.Version, opts.FromVersion)
	companionTarget, err := targetVersion(ctx, opts, CompanionRepo, opts.Version)
	if errors.Is(err, ErrNoStableRelease) {
		say("uffici upgrade: %v", err)
		return ExitConfig
	}
	if err != nil {
		return fail("%v", err)
	}
	companionMove, note, err := decide("the companion", opts.Current, companionTarget, companionPin)
	if err != nil {
		say("uffici upgrade: %v", err)
		return ExitConfig
	}
	if note != "" {
		say("%s", note)
	}

	var plugin pluginState
	switch {
	case record.IsPluginProcess() && record.PluginSource == PluginSourceDir:
		// A plugin set up from a local folder is a development build's: no
		// release to move it to (#3254 requirement 4).
		say("plugin     set up from the local folder %s — upgrade leaves it alone", record.PluginPath)
	case record.Harness != "":
		plugin.repo = PluginRepoPrefix + record.Harness
		plugin.installed = installedPluginVersion(record)
		if record.IsPluginProcess() {
			plugin.repo = PluginRepoPrefix + record.Plugin
			plugin.installed = record.PluginVersion
		}
		// One train: a pinned companion pins the plugin too, unless the plugin
		// was pinned on its own — the same rule setup follows.
		pluginPin := NonEmpty(opts.PluginVersion, opts.Version)
		plugin.target, err = targetVersion(ctx, opts, plugin.repo, pluginPin)
		if errors.Is(err, ErrNoStableRelease) {
			say("uffici upgrade: %v", err)
			return ExitConfig
		}
		if err != nil {
			return fail("%v", err)
		}
		var note string
		plugin.move, note, err = decide("the plugin", plugin.installed, plugin.target, pinOf(pluginPin, opts.FromVersion))
		if err != nil {
			say("uffici upgrade: %v", err)
			return ExitConfig
		}
		if note != "" {
			say("%s", note)
		}
		// A version this machine rolled back is not tried again until the target
		// changes (#3254 requirement 19), whoever named it.
		if plugin.move && record.IsPluginProcess() && record.RolledBackPluginVersion != "" &&
			strings.TrimPrefix(plugin.target, "v") == record.RolledBackPluginVersion {
			say("plugin %s was rolled back on this machine after it failed to start; upgrade skips it until another version is named", plugin.target)
			plugin.move = false
		}
	}
	// 🔴 A machine running a plugin that is its own process never moves its
	// companion below the first release that knows one (#3254 requirement 21).
	if record.IsPluginProcess() && companionMove && !knowsPluginProcess(companionTarget) {
		say("uffici upgrade: this machine runs a plugin that is its own process, which uffici %s cannot run (it needs %s or newer) — nothing was changed", companionTarget, PluginProcessSince)
		return ExitConfig
	}
	// The program is every home's (#3426 requirement 18).
	if companionMove {
		if refusal := MachineRefusal(companionTarget, opts.Homes); refusal != "" {
			say("uffici upgrade: %s", refusal)
			return ExitConfig
		}
	}

	// 🔴 The new binary was started with --version pinned to what it should
	// be. If it is not that version the release is mis-stamped, and replacing
	// and handing over again would loop forever.
	if opts.FromVersion != "" && companionMove {
		return fail("the new companion reports %s, not %s — the release is mis-stamped; nothing further was changed", opts.Current, companionTarget)
	}
	// A daemon still running an older binary than the one on disk: a handover
	// that failed, or a run that stopped before the restart. Restarting it is
	// what finishes that upgrade.
	stale := ""
	if record.Service && !companionMove && opts.RunningVersion != nil {
		if running, ok := opts.RunningVersion(ctx); ok && running != opts.Current {
			stale = NonEmpty(running, "an unreported version")
		}
	}

	say("companion  %s", describeMove(opts.Current, companionTarget, companionMove))
	if stale != "" {
		say("           the service still runs %s — it will be restarted", stale)
	}
	if plugin.repo != "" {
		say("plugin     %s", describeMove(NonEmpty(plugin.installed, "not installed"), plugin.target, plugin.move))
	}
	if opts.Check {
		if companionMove || plugin.move || stale != "" {
			return ExitUpgradeAvailable
		}
		return ExitOK
	}
	if !companionMove && !plugin.move && opts.FromVersion == "" && stale == "" && !gatewayChanged {
		say("Everything is current; nothing to do.")
		return ExitOK
	}

	// 🔴 What the plugin step will need is checked BEFORE anything changes
	// (#3542): a harness tool missing from this shell's PATH used to fail in the
	// NEW binary, after the companion was swapped and restarted, leaving a new
	// companion beside the old plugin. Downgrade already orders it this way.
	// Only when the companion moves: without a swap, the plugin step's own
	// checks already run before it changes anything.
	if companionMove && plugin.move {
		if err := pluginPreflight(record, "", opts.Env, opts.UserHome, opts.LookPath); err != nil {
			say("uffici upgrade: %v — the companion stays %s; nothing was downloaded or changed", err, opts.Current)
			return ExitConfig
		}
	}

	do := func(what string, act func() error) error {
		if opts.DryRun {
			say("would %s", what)
			return nil
		}
		say("step: %s", what)
		if err := act(); err != nil {
			return err
		}
		say("done: %s", what)
		return nil
	}

	// The resolved gateway is remembered BEFORE any handover, so the new binary
	// — which gets no --gateway-url — resolves the same one.
	if gatewayChanged {
		if err := do(fmt.Sprintf("remember the agents gateway %s in %s", gateway, filepath.Join(opts.CompanionHome, RecordFile)), func() error {
			changed := record
			changed.GatewayURL = gateway
			return WriteRecord(opts.CompanionHome, changed)
		}); err != nil {
			return fail("remembering the setup: %v", err)
		}
		record.GatewayURL = gateway
	}

	// ── The companion: replace the binary, then hand over ───────────────────
	if companionMove {
		if err := replaceBinary(ctx, opts, companionTarget, do); err != nil {
			return fail("%v", err)
		}
		// 🔴 A dry run stops here: the plugin's manifest is the NEW binary's to
		// read, and the old one may refuse a field it does not know.
		if opts.DryRun {
			say("would hand over to the new companion, which would restart the companion's service, install the plugin, restart the harness and run the doctor")
			return ExitOK
		}
		args := []string{"upgrade", "--home", opts.CompanionHome, "--version", companionTarget, "--from-version", opts.Current}
		if opts.AllHomes {
			args = []string{"upgrade", "--all-homes", "--version", companionTarget, "--from-version", opts.Current}
		}
		if plugin.repo != "" {
			args = append(args, "--plugin-version", plugin.target)
		}
		// The person's say travels with the handover; the new binary asks on the
		// same terminal when there is none (#2278). 🔴 Only to a binary that knows
		// the flags: a pinned downgrade hands over to an older release, whose flag
		// parser would refuse them AFTER the swap — and refuse every re-run too.
		switch {
		case knowsRestartFlags(companionTarget):
			args = append(args, opts.RestartHarness.Flags()...)
		case opts.RestartHarness != RestartAsk:
			say("uffici %s does not know %s: it restarts the harness as that release does", companionTarget, opts.RestartHarness.Flags()[0])
		}
		say("handing over to the new companion: uffici %s", strings.Join(args, " "))
		err := opts.Exec(opts.Binary, args)
		return fail("the new companion is installed but did not take over (%v) — run `uffici upgrade` again to finish: it restarts the service and installs the plugin", err)
	}

	// ── The plugin, its settings, and the restarts ──────────────────────────
	companionChanged := opts.FromVersion != "" || stale != ""
	if record.IsPluginProcess() {
		return upgradePluginProcess(ctx, opts, record, plugin, upgradeChanges{
			companion: companionChanged, gateway: gatewayChanged, gatewayURL: gateway,
		}, do, out)
	}
	setupOpts := Options{
		Harness: record.Harness, HarnessHome: record.HarnessHome, GatewayURL: gateway,
		PluginVersion: plugin.target, DryRun: opts.DryRun, PluginOptions: record.PluginOptions,
		// 🔴 The machine's log settings as the last setup wrote them: an upgrade
		// rewrites the unit, and must not quietly turn shipping back on.
		Logs: LogSettings{Shipping: record.LogShipping, HarnessLevel: record.HarnessLogLevel},
		GOOS: opts.GOOS, UserHome: opts.UserHome, CompanionHome: opts.CompanionHome, Binary: opts.Binary, UID: opts.UID,
		Env: opts.Env, LookPath: opts.LookPath, Runner: opts.Runner,
		Release: func(repo string) Release { return opts.Release(repo, plugin.target) },
	}
	// A new binary only runs once the service restarts; the service unit is
	// rewritten too, so it names this binary and this agents host — and a new
	// agents host alone rewrites it. FIRST, so a plugin step that fails cannot
	// leave the old daemon running.
	switch {
	case (companionChanged || gatewayChanged) && record.Service:
		if err := installService(ctx, setupOpts, do, out); err != nil {
			return fail("%v", err)
		}
	case companionChanged:
		say("The companion was not installed as a service here: restart it yourself to run the new version.")
	}

	var installed installedPlugin
	if plugin.move {
		installed, err = installPlugin(ctx, setupOpts, out, do)
		if err != nil {
			return fail("%v", err)
		}
		if !opts.DryRun {
			record.HarnessHome, record.PluginDir = installed.home, installed.manifest.PluginDir
			if err := WriteRecord(opts.CompanionHome, record); err != nil {
				return fail("remembering the setup: %v", err)
			}
		}
	}

	harnessLine := "unchanged"
	if plugin.move {
		harnessLine = restartHarness(ctx, harnessRestart{
			GOOS: opts.GOOS, UserHome: opts.UserHome, UID: opts.UID, Env: opts.Env, Runner: opts.Runner,
			Timeout: opts.RestartTimeout, Choice: opts.RestartHarness, Confirm: opts.Confirm, Pause: opts.Pause,
			Previous: plugin.installed, DryRun: opts.DryRun,
		}, installed, do, say)
	}

	if opts.DryRun {
		say("would run uffici doctor — a dry run changes nothing on this machine")
		return ExitOK
	}
	say("step: run uffici doctor")
	code := doctorAfterUpgrade(ctx, opts, say)

	say("")
	say("companion  %s", describeDone(NonEmpty(opts.FromVersion, opts.Current), opts.Current))
	if record.Harness != "" {
		say("plugin     %s", describeDone(NonEmpty(plugin.installed, "not installed"), plugin.target))
		say("%-10s %s", record.Harness, harnessLine)
	}
	return code
}

// pluginState is the plugin's side of the plan.
type pluginState struct {
	repo, installed, target string
	move                    bool
}

// pin is how a target was chosen, which decides how it may move (#3527).
type pin int

const (
	// pinLatest is no version named: the latest stable release, forward only.
	pinLatest pin = iota
	// pinNamed is a version a person named: forward only.
	pinNamed
	// pinHandover is the version the previous binary chose and handed over:
	// installed exactly, so a downgrade's or a finished upgrade's handover is
	// never second-guessed by the binary it lands on.
	pinHandover
)

func pinOf(named, fromVersion string) pin {
	switch {
	case named == "":
		return pinLatest
	case fromVersion != "":
		return pinHandover
	}
	return pinNamed
}

// targetVersion is the named version, else the repository's latest STABLE
// release (#3527) — never what an agents gateway names, never a prerelease.
func targetVersion(ctx context.Context, opts UpgradeOptions, repo, pinned string) (string, error) {
	if pinned != "" {
		if _, ok := parseVersion(pinned); !ok {
			return "", fmt.Errorf("%q is not a release version (like 1.2.3)", pinned)
		}
		return strings.TrimPrefix(pinned, "v"), nil
	}
	return opts.Release(repo, "").LatestVersion(ctx)
}

// decide reports whether what moves from installed to target, and a line to
// say when it stays for a reason worth naming. Upgrade only moves FORWARD
// (#3527): a named version older than the installed one is refused, the way
// back being `uffici downgrade`; a latest stable release older than what is
// installed (a dev train ahead of it) leaves it where it is.
func decide(what, installed, target string, how pin) (bool, string, error) {
	installed = strings.TrimPrefix(installed, "v")
	if installed == "" {
		return true, "", nil
	}
	if how == pinHandover {
		// By name, not by order: the previous binary already decided.
		return installed != target, "", nil
	}
	order, ok := CompareReleaseVersions(installed, target)
	if !ok {
		if how == pinNamed {
			// A development build is replaced by naming a release.
			return true, "", nil
		}
		return false, "", fmt.Errorf("%s is %s, a development build rather than a release; pass the version to install (like --version %s) to replace it", what, installed, target)
	}
	switch {
	case order == 0:
		return false, "", nil
	case order < 0:
		return true, "", nil
	case how == pinNamed:
		return false, "", fmt.Errorf("%s is not newer than the installed %s — upgrade only moves forward; to go back one release, run: uffici downgrade", target, installed)
	}
	return false, fmt.Sprintf("%s is %s, newer than the latest stable release %s — upgrade only moves forward; to go back one release, run: uffici downgrade", what, installed, target), nil
}

func describeMove(installed, target string, move bool) string {
	if !move {
		return installed + " (current)"
	}
	return installed + " → " + target + " available"
}

func describeDone(before, after string) string {
	if before == after {
		return after + " (unchanged)"
	}
	return before + " → " + after
}

// installedPluginVersion reads the version the installed plugin's own manifest
// carries; empty when none is installed or it says nothing.
func installedPluginVersion(record Record) string {
	manifest, ok := installedManifest(record)
	if !ok {
		return ""
	}
	return manifest.Version
}

// companionAsset is the release archive for this machine, as install.sh names it.
func companionAsset(goos, goarch string) string {
	return fmt.Sprintf("uffici_%s_%s.tar.gz", goos, goarch)
}

// replaceBinary fetches the release for this machine, verifies it against the
// release's checksums exactly as install.sh does, and swaps it in ATOMICALLY:
// written beside the running binary, then renamed over it. A failed download
// or check leaves the installed binary untouched.
func replaceBinary(ctx context.Context, opts UpgradeOptions, version string, do func(string, func() error) error) error {
	release := opts.Release(CompanionRepo, version)
	asset := companionAsset(opts.GOOS, opts.GOARCH)
	if opts.DryRun {
		return do(fmt.Sprintf("fetch %s from %s, verify it and replace %s", asset, release.Describe(), opts.Binary), nil)
	}
	binary, err := fetchCompanion(ctx, opts, version)
	if err != nil {
		return err
	}
	return do(fmt.Sprintf("replace %s with uffici %s", opts.Binary, version), func() error {
		return swapBinary(opts.Binary, binary)
	})
}

// fetchCompanion fetches the companion release's archive for this machine,
// verifies it and answers the binary it carries — nothing on disk changes.
func fetchCompanion(ctx context.Context, opts UpgradeOptions, version string) ([]byte, error) {
	asset := companionAsset(opts.GOOS, opts.GOARCH)
	data, err := opts.Release(CompanionRepo, version).FetchVerified(ctx, asset)
	if err != nil {
		return nil, err
	}
	binary, err := binaryFromArchive(data)
	if err != nil {
		return nil, fmt.Errorf("unpacking %s: %w", asset, err)
	}
	return binary, nil
}

// swapBinary writes binary beside path and renames it over path: atomic, so a
// failure leaves the installed binary as it was.
func swapBinary(path string, binary []byte) error {
	staged := path + ".new"
	if err := os.WriteFile(staged, binary, 0o755); err != nil {
		return err
	}
	// WriteFile keeps a leftover file's mode; the binary must be executable.
	if err := os.Chmod(staged, 0o755); err != nil {
		_ = os.Remove(staged)
		return err
	}
	if err := os.Rename(staged, path); err != nil {
		_ = os.Remove(staged)
		return err
	}
	return nil
}

// binaryFromArchive reads the one `uffici` file a companion release archive
// carries at its top level.
func binaryFromArchive(data []byte) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("not a gzip archive: %w", err)
	}
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the archive holds no uffici binary")
		}
		if err != nil {
			return nil, fmt.Errorf("not a tar archive: %w", err)
		}
		if strings.TrimPrefix(filepath.ToSlash(header.Name), "./") != "uffici" || header.Typeflag != tar.TypeReg {
			continue
		}
		body, err := io.ReadAll(io.LimitReader(reader, MaxAssetBytes+1))
		if err != nil {
			return nil, err
		}
		if len(body) > MaxAssetBytes || len(body) == 0 {
			return nil, errors.New("the archive's uffici binary is empty or too large")
		}
		return body, nil
	}
}

// RestartChoice is the person's say on restarting the harness after its plugin
// is installed (#2278).
type RestartChoice int

const (
	// RestartAsk asks at a terminal, and without one leaves the harness alone.
	RestartAsk RestartChoice = iota
	// RestartYes restarts without asking (`--restart-harness`, `--yes`).
	RestartYes
	// RestartNo never restarts (`--no-restart-harness`).
	RestartNo
)

// Flags are the command-line flags that carry this choice to another run.
func (c RestartChoice) Flags() []string {
	switch c {
	case RestartYes:
		return []string{"--restart-harness"}
	case RestartNo:
		return []string{"--no-restart-harness"}
	}
	return nil
}

// RestartFlagsSince is the first release whose binary knows --restart-harness
// and --no-restart-harness (#2278).
const RestartFlagsSince = "0.6.0"

// knowsPluginProcess reports whether a release's binary runs a version 2
// plugin (#3254 requirement 21). A prerelease of that release counts: the
// train's development and candidate builds carry the same code.
func knowsPluginProcess(version string) bool {
	v, ok := parseVersion(version)
	since, _ := parseVersion(PluginProcessSince)
	since[3] = 0
	return ok && compareVersions(v, since) >= 0
}

// knowsRestartFlags reports whether a release's binary parses the restart flags.
// knowsProfiles reports whether a release's binary knows several homes on one
// machine (#3426 requirement 18); a prerelease of that release counts.
func knowsProfiles(version string) bool {
	v, ok := parseVersion(version)
	since, _ := parseVersion(ProfilesSince)
	since[3] = 0
	return ok && compareVersions(v, since) >= 0
}

// MachineRefusal is why the program may not move to target, decided once over
// EVERY home on this machine (#3426 requirement 18): a home running a plugin
// that is its own process needs PluginProcessSince, more than one home needs
// ProfilesSince. Empty allows it.
func MachineRefusal(target string, homes []ListedHome) string {
	if len(homes) > 1 && !knowsProfiles(target) {
		return fmt.Sprintf("this machine runs %d agents, which uffici %s cannot tell apart (it needs %s or newer) — nothing was changed", len(homes), target, ProfilesSince)
	}
	for _, home := range homes {
		if home.Record != nil && home.Record.IsPluginProcess() && !knowsPluginProcess(target) {
			return fmt.Sprintf("the agent in %s runs a plugin that is its own process, which uffici %s cannot run (it needs %s or newer) — nothing was changed", home.Label(), target, PluginProcessSince)
		}
	}
	return ""
}

func knowsRestartFlags(version string) bool {
	v, ok := parseVersion(version)
	since, _ := parseVersion(RestartFlagsSince)
	return ok && compareVersions(v, since) >= 0
}

// ParseRestartChoice is the choice the two flags make; both at once is an error.
func ParseRestartChoice(restart, noRestart bool) (RestartChoice, error) {
	switch {
	case restart && noRestart:
		return RestartAsk, errors.New("--restart-harness and --no-restart-harness contradict each other; pass one")
	case restart:
		return RestartYes, nil
	case noRestart:
		return RestartNo, nil
	}
	return RestartAsk, nil
}

// AskRestart asks the restart question and reads the answer from in: an empty
// line, y or yes is a yes (the question's default), n or no a no, and anything
// else asks again. answered is false when in ends before an answer.
// Not pairing's `confirm` (internal/app/pair.go), deliberately: that one mints a
// key and defaults to no, and it cannot say that nobody answered.
func AskRestart(in io.Reader, out io.Writer, question string) (yes, answered bool) {
	return AskYesNo(in, out, question, true)
}

// AskYesNo asks question on in until it reads y, yes, n or no; an empty line
// is defaultYes — a restart's question is [Y/n], a downgrade's [y/N] (#3537).
// No answer at all (in ends first) is (false, false).
func AskYesNo(in io.Reader, out io.Writer, question string, defaultYes bool) (yes, answered bool) {
	reader := bufio.NewReader(in)
	for {
		_, _ = fmt.Fprint(out, question)
		line, err := reader.ReadString('\n')
		if err != nil && line == "" {
			return false, false
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "":
			return defaultYes, true
		case "y", "yes":
			return true, true
		case "n", "no":
			return false, true
		}
		if err != nil {
			return false, false
		}
	}
}

// WaitForEnter prints the lead lines and prompt, then waits for one line from
// in; false when in ends first, which is nobody there to say the harness
// restarted (#2688).
func WaitForEnter(in io.Reader, out io.Writer, lead []string, prompt string) bool {
	for _, line := range lead {
		_, _ = fmt.Fprintln(out, line)
	}
	_, _ = fmt.Fprint(out, prompt)
	_, err := bufio.NewReader(in).ReadString('\n')
	return err == nil
}

// harnessRestart is what restarting the harness decides from, for setup and
// upgrade alike.
type harnessRestart struct {
	GOOS, UserHome, UID string
	Env                 func(string) string
	Runner              Runner
	Timeout             time.Duration
	Choice              RestartChoice
	Confirm             func(question string) (yes, answered bool)
	Pause               func(lead []string, prompt string) bool
	// Previous is the plugin version the harness runs until it restarts; empty
	// when it ran none.
	Previous string
	DryRun   bool
}

// restartHarness restarts the harness when the person says so, and otherwise
// says what stays pending until it restarts. It returns the summary line.
//
// 🔴 Said so means a flag, `--yes`, or a yes at the terminal (#2278): a
// person's harness is never restarted without their say, so a run with none of
// the three — a scheduled upgrade, a pipe with no terminal — leaves it alone.
// With no flag the question is ALWAYS asked, defaulting to yes (#2688).
//
// 🔴 The companion RUNS the manifest's restart command only where that is safe:
// the manifest declares both the command and the service it restarts, that
// service is installed AND running for this user, and the plugin went into the
// harness's DEFAULT home. A harness run by hand has no service to restart, and
// its restart command may then start it in the foreground (#2278) —
// which would hang this run; a non-default home is served by a differently
// named service the manifest cannot know. There, a yes prints what to run and
// waits for the person to say it is done.
func restartHarness(ctx context.Context, r harnessRestart, installed installedPlugin, do func(string, func() error) error, say func(string, ...any)) string {
	manifest := installed.manifest
	pending := func(line string) string {
		// A dry run wrote nothing, so it claims nothing pending either.
		if r.DryRun {
			say("would leave %s running as it is: %s", manifest.Harness, manifest.Restart)
			return "would not restart"
		}
		say("%s", restartPending(manifest.Harness, r.Previous, manifest.Version))
		say("%s", manifest.Restart)
		say("Run `uffici doctor` once %s has restarted to confirm it loaded the plugin.", manifest.Harness)
		return line
	}
	safe := len(manifest.RestartCommand) > 0 && manifest.RestartService != nil &&
		harnessServiceRunning(ctx, r, *manifest.RestartService) &&
		installed.home == expandHome(manifest.DefaultHome, r.UserHome)
	noCommand := len(manifest.RestartCommand) == 0 || manifest.RestartService == nil
	notService := "not run as a service here — restart it yourself to load the new plugin"
	why := fmt.Sprintf("%s cannot be restarted from here: it does not run as its own service, or not from its default home.", manifest.Harness)
	if noCommand {
		notService = "restart it yourself to load the new plugin"
		why = fmt.Sprintf("%s cannot be restarted from here: its plugin names no command to restart it.", manifest.Harness)
	}
	// guide is a yes where the companion cannot restart the harness: never the
	// restart command — it would start a second harness in the foreground — but
	// the sentence to restart it by, and a wait for the person to say it is done.
	guide := func() string {
		say("%s", why)
		// The lead is printed only where a terminal will wait, so a run with
		// none never reads "now" with no prompt after it, nor the sentence twice.
		lead := []string{"Restart it yourself now, where it runs:", manifest.Restart}
		if r.Pause == nil || !r.Pause(lead, fmt.Sprintf("Press Enter once %s has restarted… ", manifest.Harness)) {
			return pending("not restarted — restart it yourself to load the new plugin")
		}
		return "restarted by you"
	}

	switch r.Choice {
	case RestartNo:
		return pending("not restarted — you said no; restart it yourself to load the new plugin")
	case RestartYes:
		switch {
		case !safe && r.DryRun:
			say("%s", why)
			return pending(notService)
		case !safe && r.Pause != nil:
			// The flag's yes gets the help a typed yes gets (#2688 review); with no
			// terminal to wait on, the pending paragraph says what holds.
			return guide()
		case !safe:
			say("%s", why)
			return pending(notService)
		}
	case RestartAsk:
		if r.DryRun {
			say("would ask whether to restart %s now to load the plugin", manifest.Harness)
			return "would ask before restarting"
		}
		yes, answered := false, false
		if r.Confirm != nil {
			yes, answered = r.Confirm(fmt.Sprintf("Restart %s now to load the plugin? [Y/n] ", manifest.Harness))
		}
		switch {
		case !answered && safe:
			return pending("not restarted — no terminal to ask (--restart-harness restarts it); restart it yourself to load the new plugin")
		case !answered:
			return pending(notService)
		case !yes:
			return pending("not restarted — you said no; restart it yourself to load the new plugin")
		case !safe:
			return guide()
		}
	}
	timeout := r.Timeout
	if timeout == 0 {
		timeout = DefaultRestartTimeout
	}
	argv := manifest.RestartCommand
	if err := do("run "+strings.Join(argv, " "), func() error {
		restartCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		_, err := r.Runner.Run(restartCtx, argv[0], argv[1:]...)
		return err
	}); err != nil {
		say("The harness restart failed (%v).", err)
		return pending("restart failed — restart it yourself to load the new plugin")
	}
	if r.DryRun {
		return "would restart"
	}
	return "restarted"
}

// restartPending says what holds until the harness restarts (#2688). Generic:
// a harness loads its plugin and reads its settings when it starts, and
// nothing more is assumed about any one harness.
func restartPending(harness, previous, target string) string {
	switch {
	case previous == "":
		return fmt.Sprintf("Until %s restarts it has not loaded the plugin, so nothing from Uffici reaches the agent through it.", harness)
	case strings.TrimPrefix(previous, "v") == strings.TrimPrefix(target, "v"):
		return fmt.Sprintf("Until %s restarts it keeps the plugin as it loaded it, without the settings this run wrote.", harness)
	}
	if target == "" {
		return fmt.Sprintf("Until %s restarts it keeps running plugin %s, not the new one: what the new one changes is not in effect yet, nor are the settings this run wrote.", harness, previous)
	}
	return fmt.Sprintf("Until %s restarts it keeps running plugin %s, not %s: what %s changes is not in effect yet, nor are the settings this run wrote.", harness, previous, target, target)
}

// harnessServiceRunning reports whether the harness runs as its own user
// service right now: the definition exists AND the manager says it is running.
// 🔴 Installed is not enough: a person who once installed the service and now
// runs the gateway by hand has a stopped unit, and restarting it would start a
// second gateway beside theirs.
func harnessServiceRunning(ctx context.Context, r harnessRestart, service RestartService) bool {
	if !harnessServiceInstalled(service, r.GOOS, r.UserHome, r.Env) {
		return false
	}
	var argv []string
	switch r.GOOS {
	case "linux":
		argv = []string{"systemctl", "--user", "is-active", "--quiet", service.Systemd}
	case "darwin":
		argv = []string{"launchctl", "print", "gui/" + r.UID + "/" + service.Launchd}
	}
	_, err := r.Runner.Run(ctx, argv[0], argv[1:]...)
	return err == nil
}

// harnessServiceInstalled reports whether the harness's own user service
// definition exists: a systemd user unit on Linux, a launch agent on macOS.
func harnessServiceInstalled(service RestartService, goos, userHome string, env func(string) string) bool {
	var path string
	switch {
	case goos == "linux" && service.Systemd != "":
		config := env("XDG_CONFIG_HOME")
		if config == "" {
			config = filepath.Join(userHome, ".config")
		}
		path = filepath.Join(config, "systemd", "user", service.Systemd+".service")
	case goos == "darwin" && service.Launchd != "":
		path = filepath.Join(userHome, "Library", "LaunchAgents", service.Launchd+".plist")
	default:
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// parseVersion reads MAJOR.MINOR.PATCH with an optional -prerelease; ok is
// false for anything else, the development build included.
func parseVersion(v string) ([4]int, bool) {
	core, pre, hasPre := strings.Cut(strings.TrimPrefix(v, "v"), "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 || (hasPre && (pre == "" || pre == "dev")) {
		return [4]int{}, false
	}
	var out [4]int
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return [4]int{}, false
		}
		out[i] = n
	}
	// A prerelease sorts before its release.
	if !hasPre {
		out[3] = 1
	}
	return out, true
}

// IsReleaseVersion reports whether v is a release version (`1.2.3`,
// `1.2.3-rc.1`), as every comparison here reads one.
func IsReleaseVersion(v string) bool {
	_, ok := parseVersion(v)
	return ok
}

func compareVersions(a, b [4]int) int {
	for i := range a {
		switch {
		case a[i] > b[i]:
			return 1
		case a[i] < b[i]:
			return -1
		}
	}
	return 0
}
