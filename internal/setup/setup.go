package setup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Exit codes, the companion's: 0 done, 1 something failed, 2 the request
// itself was wrong.
const (
	ExitOK     = 0
	ExitFailed = 1
	ExitConfig = 2
)

// Options is everything `uffici setup` decides from, with every machine fact
// and every side effect injected so the whole run is testable in a temporary
// directory against a loopback release server.
type Options struct {
	// Harness is the kind whose plugin to install, as the portal's install line
	// names it; empty installs none.
	Harness string
	// Plugin is a plugin that is its own process (#3254): its release is
	// PluginRepoPrefix and Plugin, its asset that name and `-<Harness>`. Empty keeps
	// the version 1 path, exactly as before.
	Plugin string
	// PluginDir is an unpacked plugin directory, set up with no fetch and no
	// signature — a development build's only (DevBuild).
	PluginDir string
	// DevBuild is whether this binary is an unstamped development build.
	DevBuild bool
	// SignInTerminal is the person's terminal a sign-in step is attached to;
	// nil is a run with none, which prints `uffici sign-in` for later.
	SignInTerminal *Terminal
	// DefaultHome is the companion's home when none is named, for the commands
	// setup tells the person to run later.
	DefaultHome string
	// HarnessVersion is what pairing declares to the admin.
	HarnessVersion string
	// HarnessHome overrides the manifest's `homeEnv` / `defaultHome`.
	HarnessHome string
	// GatewayURL is the agents host; required unless both the service and the
	// pairing are skipped. The caller resolves it (ResolveGateway) and says in
	// GatewayFrom where it came from, for the line that names it (#2382).
	GatewayURL, GatewayFrom string
	// PluginVersion pins the plugin release. Version is the release the
	// installer chose for the whole train (`--version`), which the plugin
	// follows when it is not pinned itself. With neither, the latest stable
	// release (#3527).
	PluginVersion, Version string
	// Gateway asks the agents gateway which release its machines run, for the
	// line that tells it (#3527); nil asks through the plugin's Release.
	Gateway func(ctx context.Context, gatewayURL string) (GatewayRelease, error)
	// PairingCode is the code in the command the portal gave (#2209). With it,
	// pairing runs even when a key is already in place: running a fresh command
	// is how a machine is re-paired. Secret-class — never printed here.
	PairingCode string
	// Logs are this machine's log-shipping switch and harness floor, written
	// into the service. The caller resolves them: a flag, else what the last
	// setup recorded, else on and warn.
	Logs LogSettings
	// PluginOptions are the plugin options this machine's plugin steps receive,
	// normalized. The caller resolves them: a flag, else what the last setup
	// recorded.
	PluginOptions string
	// Agent is what this home's agent.json will say once the key is installed
	// (#3426); nil writes none (no preview named the agent).
	Agent *AgentIdentity
	// RequireConfined refuses a plugin that does not declare confinesCommands,
	// before the code is spent: another home shares this user (#3426).
	RequireConfined bool

	NoPair, NoService, AssumeYes, DryRun bool
	// Verbose prints how long every step took when it ends (#3507); without
	// it, a step running past ProgressInterval gets a `still running` line.
	Verbose bool
	// ProgressInterval is how often a long step is spoken of; zero is
	// ProgressInterval.
	ProgressInterval time.Duration

	// RestartHarness is the person's say on restarting the harness once its
	// plugin is installed (#2278); AssumeYes counts as a yes. Confirm asks when
	// neither decided; nil Confirm is a run with no terminal, which leaves the
	// harness alone.
	RestartHarness RestartChoice
	Confirm        func(question string) (yes, answered bool)
	// Ask reads one line at the terminal for the local policy (#3687); false,
	// or a nil Ask, is nobody to answer.
	Ask func(prompt string) (line string, answered bool)
	// Pause waits at the terminal while the person restarts a harness the
	// companion cannot restart itself (#2688); false when nobody answered.
	Pause func(lead []string, prompt string) bool

	// Facts about the machine.
	GOOS, UserHome, CompanionHome, Binary, UID string
	Env                                        func(string) string
	LookPath                                   func(string) (string, error)

	// Side effects.
	Runner  Runner
	Release func(repo string) Release
	Pair    func(ctx context.Context) int
	Doctor  func(ctx context.Context) int
}

// Run performs the setup and returns the exit code. Every line written to out
// is for the person: what was done, or on a dry run what would be.
func Run(ctx context.Context, opts Options, out io.Writer) int {
	if opts.Env == nil {
		opts.Env = func(string) string { return "" }
	}
	// Every line from here is timed by its step (#3507): a silent terminal
	// during a long download or install reads as a hang.
	clock := newStepClock(out, opts.Verbose, opts.ProgressInterval, time.Now)
	defer clock.Close()
	out = clock
	opts = clock.hold(opts)
	if opts.Harness == "" && opts.NoPair && opts.NoService {
		_, _ = fmt.Fprintln(out, "uffici setup: nothing to do — no harness, no pairing, no service")
		return ExitConfig
	}
	if opts.GatewayURL == "" && (!opts.NoService || !opts.NoPair) {
		_, _ = fmt.Fprintln(out, "uffici setup: --gateway-url (or UFFICI_GATEWAY_URL) is required: the service and the pairing both need the agents host's address")
		return ExitConfig
	}
	// Which gateway, and from where, BEFORE anything pairs or downloads (#2382).
	if opts.GatewayURL != "" {
		_, _ = fmt.Fprintf(out, "agents gateway: %s (%s)\n", opts.GatewayURL, NonEmpty(opts.GatewayFrom, "from --gateway-url"))
	}
	// The plugin's version: a pin, else the train's, else the latest STABLE
	// release (#3527) — what the agents gateway runs is told, never installed.
	if opts.Harness != "" && opts.PluginDir == "" {
		opts.PluginVersion = NonEmpty(opts.PluginVersion, opts.Version)
		if opts.PluginVersion == "" && opts.GatewayURL != "" {
			ask := opts.Gateway
			if ask == nil {
				ask = opts.Release(pluginRepo(opts)).GatewayVersion
			}
			_, _ = fmt.Fprintln(out, askGateway(ctx, ask, opts.GatewayURL).Line())
		}
		// 🔴 No version yet means the latest STABLE release, and a repository
		// with none refuses by the one sentence, as upgrade does (#3537 review) —
		// never the download's generic not-found.
		if opts.PluginVersion == "" && !opts.DryRun && opts.Release != nil {
			if _, err := opts.Release(pluginRepo(opts)).LatestVersion(ctx); errors.Is(err, ErrNoStableRelease) {
				_, _ = fmt.Fprintf(out, "uffici setup: %v\n", err)
				return ExitConfig
			}
		}
	}
	// A plugin that is its own process takes its own order (#3254).
	if opts.Plugin != "" || opts.PluginDir != "" {
		if opts.Plugin == "" {
			_, _ = fmt.Fprintln(out, "uffici setup: --plugin-dir needs --plugin, the plugin's name")
			return ExitConfig
		}
		return runPluginSetup(ctx, opts, out)
	}
	// Every step is announced BEFORE it runs — the person reads what is about to
	// happen, and a step that hangs is named — and confirmed after.
	do := func(what string, act func() error) error {
		if opts.DryRun {
			_, _ = fmt.Fprintf(out, "would %s\n", what)
			return nil
		}
		_, _ = fmt.Fprintf(out, "step: %s\n", what)
		if err := act(); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "done: %s\n", what)
		return nil
	}

	// 🔴 Homes of one user are kept apart by each plugin's confinement (#3426
	// requirement 16). A plugin that runs inside its harness declares none, so it
	// never shares an operating-system user with another agent — a repair or a
	// re-run included — refused before any code is spent.
	if opts.RequireConfined && opts.Harness != "" {
		_, _ = fmt.Fprintf(out, "uffici setup: this machine already runs another agent, and the plugin for %s runs inside it without confining its commands, so it cannot share an operating-system user with it — use a separate operating-system user for it. Nothing was paired\n", opts.Harness)
		return ExitConfig
	}

	// 🔴 A re-run on a machine that has this harness's plugin checks what the
	// plugin step will need BEFORE it pairs or restarts the service (#3542), from
	// the installed plugin's manifest: a harness tool missing from this shell's
	// PATH otherwise fails after a re-pair and a restart. The plugin step still
	// checks the release it installs.
	if opts.Harness != "" {
		if prior, err := ReadRecord(opts.CompanionHome); err == nil && prior.Harness == opts.Harness && !prior.IsPluginProcess() {
			if err := pluginPreflight(prior, opts.HarnessHome, opts.Env, opts.UserHome, opts.LookPath); err != nil {
				_, _ = fmt.Fprintf(out, "uffici setup: %v — nothing was paired or changed\n", err)
				return ExitConfig
			}
		}
	}

	// Pairing FIRST, then the service: a service started before a key exists
	// crash-loops on "no agent key" until pairing lands, and can trip systemd's
	// start limit on the way.
	if code := pairStep(ctx, opts, out); code != ExitOK {
		return code
	}
	if err := recordAgent(opts, out); err != nil {
		_, _ = fmt.Fprintf(out, "uffici setup: %v\n", err)
		return ExitFailed
	}

	if !opts.NoService {
		if err := installService(ctx, opts, do, out); err != nil {
			_, _ = fmt.Fprintf(out, "uffici setup: %v\n", err)
			return ExitFailed
		}
	}

	record := Record{
		Harness: opts.Harness, GatewayURL: opts.GatewayURL, Service: !opts.NoService,
		LogShipping: opts.Logs.shipping(), HarnessLogLevel: opts.Logs.harnessLevel(),
		PluginOptions: opts.PluginOptions,
	}
	if opts.Harness != "" {
		// The plugin the harness runs until it restarts, read BEFORE the install
		// replaces it, for what the person is told is pending (#2688).
		previous, previousHome := "", ""
		if prior, err := ReadRecord(opts.CompanionHome); err == nil && prior.Harness == opts.Harness {
			previous, previousHome = installedPluginVersion(prior), prior.HarnessHome
		}
		installed, err := installPlugin(ctx, opts, out, do)
		if err != nil {
			_, _ = fmt.Fprintf(out, "uffici setup: %v\n", err)
			return ExitFailed
		}
		// A plugin in another harness home is not the one this harness keeps.
		if previousHome != installed.home {
			previous = ""
		}
		// AFTER the companion's service: the plugin the restarted harness loads
		// says hello to the companion that will serve it.
		choice := opts.RestartHarness
		if choice == RestartAsk && opts.AssumeYes {
			choice = RestartYes
		}
		line := restartHarness(ctx, harnessRestart{
			GOOS: opts.GOOS, UserHome: opts.UserHome, UID: opts.UID, Env: opts.Env, Runner: opts.Runner,
			Choice: choice, Confirm: opts.Confirm, Pause: opts.Pause, Previous: previous, DryRun: opts.DryRun,
		}, installed, do, func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) })
		_, _ = fmt.Fprintf(out, "%s: %s\n", opts.Harness, line)
		record.HarnessHome, record.PluginDir = installed.home, installed.manifest.PluginDir
		// The workspace is the PLUGIN's to name (#2673): the companion carries no
		// harness's directory of its own.
		if installed.manifest.Workspace != "" {
			record.Workspace = filepath.Join(installed.home, filepath.FromSlash(installed.manifest.Workspace))
			_, _ = fmt.Fprintf(out, "workspace: %s\n", record.Workspace)
		}
	}

	// What `uffici upgrade` reads, so it needs no flags (#2250). Written after
	// every step it describes has succeeded, and never on a dry run.
	if err := do(fmt.Sprintf("remember this setup in %s", filepath.Join(opts.CompanionHome, RecordFile)), func() error {
		return WriteRecord(opts.CompanionHome, record)
	}); err != nil {
		_, _ = fmt.Fprintf(out, "uffici setup: remembering the setup: %v\n", err)
		return ExitFailed
	}

	if opts.DryRun {
		_, _ = fmt.Fprintln(out, "would run uffici doctor — a dry run changes nothing on this machine")
		return ExitOK
	}
	_, _ = fmt.Fprintln(out, "step: run uffici doctor")
	return opts.Doctor(ctx)
}

// pairStep pairs this machine unless told not to. A key already in place is
// kept — a re-run of the line is an upgrade, not a new pairing, which would
// mint a key an admin then has to revoke — UNLESS the line carries a code from
// the portal (#2209): an admin asked for that command to re-pair this machine.
func pairStep(ctx context.Context, opts Options, out io.Writer) int {
	// Pairing FIRST, then the service: a service started before a key exists
	// crash-loops on "no agent key" until pairing lands, and can trip systemd's
	// start limit on the way. A key already in place is kept — a re-run of the
	// line is an upgrade, not a new pairing, which would mint a key an admin
	// then has to revoke — UNLESS the line carries a code from the portal
	// (#2209): an admin asked for that command to re-pair this machine.
	if opts.NoPair {
		return ExitOK
	}
	keyPath := filepath.Join(opts.CompanionHome, "agent-key")
	_, statErr := os.Stat(keyPath)
	paired := statErr == nil
	switch {
	case paired && opts.PairingCode == "":
		_, _ = fmt.Fprintf(out, "already paired: %s exists; run `uffici pair` to pair again\n", keyPath)
	case opts.DryRun && opts.PairingCode != "":
		_, _ = fmt.Fprintln(out, "would pair with the code from the portal")
	case opts.DryRun:
		_, _ = fmt.Fprintf(out, "would pair this machine with your agent (uffici pair --harness %s)\n", NonEmpty(opts.Harness, "unknown"))
	default:
		switch {
		case paired:
			_, _ = fmt.Fprintf(out, "step: pair this machine again with the code from the portal — the new key replaces %s; the old one keeps working for a short overlap\n", keyPath)
		case opts.PairingCode != "":
			_, _ = fmt.Fprintln(out, "step: pair this machine with your agent, with the code from the portal")
		default:
			_, _ = fmt.Fprintln(out, "step: pair this machine with your agent")
		}
		if code := opts.Pair(ctx); code != ExitOK {
			_, _ = fmt.Fprintln(out, "uffici setup: pairing did not complete; nothing after it was done")
			return code
		}
	}
	return ExitOK
}

// recordAgent writes the home's agent.json once its key is in place, and lists
// a home set up outside the default home and the profiles directory in
// elsewhere.json, so every later command finds it (#3426 requirements 8, 11).
func recordAgent(opts Options, out io.Writer) error {
	// An agent with no id is one no preview or pairing named (a run with
	// --no-pair, or a pairing that did not happen): there is nothing to write.
	named := opts.Agent != nil && opts.Agent.AgentID != ""
	if opts.DryRun {
		if named {
			_, _ = fmt.Fprintf(out, "would write %s\n", filepath.Join(opts.CompanionHome, AgentFile))
		}
		return nil
	}
	if named {
		if err := WriteAgentIdentity(opts.CompanionHome, *opts.Agent); err != nil {
			return fmt.Errorf("naming this home's agent: %w", err)
		}
	}
	// Only a home that now holds its agent's key is a home to list.
	if opts.UserHome != "" && !opts.NoPair {
		if err := RememberElsewhere(opts.UserHome, opts.CompanionHome); err != nil {
			return fmt.Errorf("listing this home: %w", err)
		}
	}
	return nil
}

// pluginRepo is the release repository of the plugin a setup installs: the
// named plugin's, else the harness kind's (version 1).
func pluginRepo(opts Options) string {
	if opts.Plugin != "" {
		return PluginRepoPrefix + opts.Plugin
	}
	return PluginRepoPrefix + opts.Harness
}

// NonEmpty is value, or fallback when value is empty.
func NonEmpty(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func installService(ctx context.Context, opts Options, do func(string, func() error) error, out io.Writer) error {
	plan, err := planService(opts.GOOS, opts.UserHome, opts.Binary, opts.GatewayURL, opts.CompanionHome, opts.UID, opts.Logs)
	if err != nil {
		return err
	}
	if err := do(fmt.Sprintf("write the service definition %s", plan.path), func() error {
		if err := os.MkdirAll(filepath.Dir(plan.path), 0o755); err != nil {
			return err
		}
		return os.WriteFile(plan.path, []byte(plan.content), 0o644)
	}); err != nil {
		return fmt.Errorf("installing the service: %w", err)
	}
	for _, argv := range plan.commands {
		linger := argv[0] == LingerCommand[0] && argv[1] == LingerCommand[1]
		optional := linger || (argv[0] == "launchctl" && argv[1] == "bootout")
		what := "run " + strings.Join(argv, " ")
		if linger {
			// #3532: polkit refuses enable-linger without an agent even when the
			// user already lingers, and the hint then reads as a fault. Ask first;
			// a user already lingering is told so and nothing is run.
			if !opts.DryRun && lingers(ctx, opts.Runner, opts.UID) {
				_, _ = fmt.Fprintln(out, lingerOnAlready)
				continue
			}
			what += " — keeps the companion running after you log out"
		}
		if err := do(what, func() error {
			_, err := opts.Runner.Run(ctx, argv[0], argv[1:]...)
			if err != nil && linger {
				// Told only when it happened (#3512 review): setup goes on.
				_, _ = fmt.Fprintln(out, lingerHint)
			}
			if err != nil && optional {
				return nil
			}
			return err
		}); err != nil {
			return fmt.Errorf("starting the service: %w", err)
		}
	}
	return nil
}

// lingers reports whether systemd-logind already keeps this user's manager
// running with no session open. An unanswered question is a no: the enable
// runs, as it always did.
func lingers(ctx context.Context, runner Runner, uid string) bool {
	if uid == "" {
		return false
	}
	answer, err := runner.Stdout(ctx, LingerQuery[0], append(append([]string{}, LingerQuery[1:]...), uid, "--property=Linger", "--value")...)
	return err == nil && strings.TrimSpace(answer) == "yes"
}

// installedPlugin is what installPlugin put where.
type installedPlugin struct {
	manifest Manifest
	home     string
}

func installPlugin(ctx context.Context, opts Options, out io.Writer, do func(string, func() error) error) (installedPlugin, error) {
	repo := PluginRepoPrefix + opts.Harness
	release := opts.Release(repo)
	if opts.PluginVersion != "" {
		release.Version = opts.PluginVersion
	}
	asset := repo + ".tar.gz"
	_, _ = fmt.Fprintf(out, "fetching %s from %s\n", asset, release.Describe())
	data, signedVersion, err := release.FetchSigned(ctx, asset)
	if err != nil {
		return installedPlugin{}, err
	}
	stage, err := os.MkdirTemp("", "uffici-plugin-")
	if err != nil {
		return installedPlugin{}, err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	top, err := extractTar(data, stage, repo)
	if err != nil {
		return installedPlugin{}, fmt.Errorf("unpacking %s: %w", asset, err)
	}
	raw, err := os.ReadFile(filepath.Join(top, ManifestFile))
	if err != nil {
		return installedPlugin{}, fmt.Errorf("%s carries no %s at its top level", asset, ManifestFile)
	}
	manifest, err := ParseManifest(raw)
	if err != nil {
		return installedPlugin{}, err
	}
	if manifest.Harness != opts.Harness {
		return installedPlugin{}, fmt.Errorf("%s is for the harness %q, not %q", asset, manifest.Harness, opts.Harness)
	}
	// 🔴 The plugin is the version its release was SIGNED at (#3118): a release
	// carrying another tag's signature, or a latest that is an older release
	// than it says, is refused here.
	if manifest.Version != signedVersion {
		return installedPlugin{}, fmt.Errorf("%s says it is version %q, but its release was signed at v%s — refusing it", asset, manifest.Version, signedVersion)
	}
	_, _ = fmt.Fprintf(out, "plugin %s %s, for %s\n", manifest.Name, NonEmpty(manifest.Version, "(unversioned)"), manifest.Harness)

	home, err := harnessHome(manifest, opts.HarnessHome, opts.Env, opts.UserHome)
	if err != nil {
		return installedPlugin{}, err
	}
	// Every tool the manifest will run is checked BEFORE anything is removed
	// or written, so a missing tool fails with the harness untouched.
	if err := harnessToolsOnPath(manifest, opts.LookPath, opts.Harness); err != nil {
		return installedPlugin{}, err
	}

	dest := filepath.Join(home, filepath.FromSlash(manifest.PluginDir))
	if err := do(fmt.Sprintf("install the plugin into %s", dest), func() error {
		if err := os.RemoveAll(dest); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		return copyTree(top, dest)
	}); err != nil {
		return installedPlugin{}, fmt.Errorf("installing the plugin: %w", err)
	}

	if len(manifest.Config) > 0 && len(manifest.ConfigSet) == 0 {
		return installedPlugin{}, fmt.Errorf("%s lists configuration to set but no configSet command", ManifestFile)
	}
	for _, cfg := range manifest.Config {
		argv := append(append([]string{}, manifest.ConfigSet...), cfg.Key, cfg.Value)
		if err := do("run "+strings.Join(argv, " "), func() error {
			_, err := opts.Runner.Run(ctx, argv[0], argv[1:]...)
			return err
		}); err != nil {
			return installedPlugin{}, fmt.Errorf("configuring %s: %w", opts.Harness, err)
		}
		if cfg.Note != "" {
			_, _ = fmt.Fprintf(out, "note: %s\n", cfg.Note)
		}
	}

	env, err := manifest.RenderEnv(map[string]string{
		"wireSocket":    filepath.Join(opts.CompanionHome, "wire.sock"),
		"wireTokenFile": filepath.Join(opts.CompanionHome, "wire-token"),
		"companionHome": opts.CompanionHome,
		"home":          home,
	})
	if err != nil {
		return installedPlugin{}, err
	}
	if len(env) > 0 {
		envPath := filepath.Join(home, manifest.EnvFile)
		if len(manifest.EnvPath) > 0 && !opts.DryRun {
			// Stdout alone, last non-empty line, and it must be absolute: a
			// warning on stderr or a banner must not become part of a path.
			if printed, err := opts.Runner.Stdout(ctx, manifest.EnvPath[0], manifest.EnvPath[1:]...); err == nil {
				if line := lastLine(printed); filepath.IsAbs(line) {
					envPath = line
				} else {
					_, _ = fmt.Fprintf(out, "%s printed no absolute path; using %s\n", strings.Join(manifest.EnvPath, " "), envPath)
				}
			}
		}
		if err := do(fmt.Sprintf("write %s into %s", strings.Join(sortedKeys(env), ", "), envPath), func() error {
			return mergeEnvFile(envPath, env)
		}); err != nil {
			return installedPlugin{}, fmt.Errorf("writing the plugin's environment: %w", err)
		}
	}

	if err := do("run "+strings.Join(manifest.Enable, " "), func() error {
		_, err := opts.Runner.Run(ctx, manifest.Enable[0], manifest.Enable[1:]...)
		return err
	}); err != nil {
		return installedPlugin{}, fmt.Errorf("enabling the plugin: %w", err)
	}
	return installedPlugin{manifest: manifest, home: home}, nil
}

// lastLine is the last non-empty line of text, trimmed.
func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func expandHome(path, userHome string) string {
	if path == "~" {
		return userHome
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(userHome, path[2:])
	}
	return path
}

func sortedKeys(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}

// mergeEnvFile sets each variable in a `KEY=value` file, replacing a line
// that already sets it and appending the rest, and keeps the file private.
func mergeEnvFile(path string, env map[string]string) error {
	existing, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var lines []string
	if len(existing) > 0 {
		lines = strings.Split(strings.TrimRight(string(existing), "\n"), "\n")
	}
	seen := map[string]bool{}
	for i, line := range lines {
		key, _, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(strings.TrimPrefix(key, "export "))
		if ok {
			if value, set := env[key]; set {
				lines[i] = key + "=" + value
				seen[key] = true
			}
		}
	}
	for _, key := range sortedKeys(env) {
		if !seen[key] {
			lines = append(lines, key+"="+env[key])
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// extractTar unpacks a gzipped tar whose every entry sits under one top-level
// directory named top, refusing anything that would land elsewhere or is not a
// plain file or directory. Returns the extracted top directory's path.
func extractTar(data []byte, dest, top string) (string, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("not a gzip archive: %w", err)
	}
	reader := tar.NewReader(gz)
	prefix := top + "/"
	var files int
	var total int64
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("not a tar archive: %w", err)
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue // pax global metadata (git archive writes one): not an entry
		}
		name := filepath.ToSlash(header.Name)
		name = strings.TrimPrefix(name, "./")
		if name == top || name == prefix {
			continue
		}
		if !strings.HasPrefix(name, prefix) || strings.Contains(name, "..") || filepath.IsAbs(name) {
			return "", fmt.Errorf("entry %q is outside %s/", header.Name, top)
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return "", err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return "", err
			}
			mode := os.FileMode(0o644)
			if header.Mode&0o111 != 0 {
				mode = 0o755
			}
			file, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return "", err
			}
			// One byte past the cap, per file and in total, is a refusal, never a
			// silent truncation.
			n, err := io.Copy(file, io.LimitReader(reader, MaxAssetBytes+1))
			total += n
			if err == nil && (n > MaxAssetBytes || total > MaxAssetBytes) {
				err = fmt.Errorf("the archive is larger than %d bytes, which no plugin of ours is", MaxAssetBytes)
			}
			if err != nil {
				_ = file.Close()
				return "", err
			}
			if err := file.Close(); err != nil {
				return "", err
			}
			files++
		default:
			return "", fmt.Errorf("entry %q is neither a file nor a directory (a symlink or device is refused)", header.Name)
		}
	}
	if files == 0 {
		return "", fmt.Errorf("the archive holds no files under %s/", top)
	}
	return filepath.Join(dest, top), nil
}

// copyTree copies every file under src to dst, creating directories as needed.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
}
