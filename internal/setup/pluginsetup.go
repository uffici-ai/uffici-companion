package setup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// stagedPlugin is a version 2 plugin checked and ready to install: the asset
// unpacked into a temporary directory (or a development build's folder, read
// in place), its manifest, and what it needs on this machine.
type stagedPlugin struct {
	dir      string
	cleanup  func()
	manifest Manifest
	source   string
	version  string // the directory name: the signed version, or `dev`
	homes    PluginHomes
	tools    []RecordedTool
	notice   string
}

// pluginAsset is a plugin's release asset for one kind (#3254 requirement 2).
func pluginAsset(plugin, kind string) string {
	return PluginRepoPrefix + plugin + "-" + kind + ".tar.gz"
}

// runPluginSetup is `uffici setup --plugin` (#3254): the order of requirement
// 36. BEFORE pairing, with nothing written to the home and no code spent on a
// refusal: the version, the asset, the manifest, the homes the manifest
// refuses, the tools it requires, the notice, the preflight and the local
// policy's questions. THEN the pairing, the policy, the plugin's directories and install steps, the record, the
// sign-in, and only then the service — so the companion never starts without
// the record of the plugin it must run.
func runPluginSetup(ctx context.Context, opts Options, out io.Writer) int {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }
	fail := func(code int, format string, args ...any) int {
		say("uffici setup: "+format, args...)
		return code
	}
	if opts.Harness == "" {
		return fail(ExitConfig, "--plugin needs --harness: the kind your portal's install line names")
	}
	if opts.PluginDir != "" && !opts.DevBuild {
		return fail(ExitConfig, "--plugin-dir sets a plugin up from a local folder, which only a development build of the companion does; this is a release build")
	}
	staged, err := stagePlugin(ctx, opts, out)
	if err != nil {
		return fail(ExitFailed, "%v", err)
	}
	defer staged.cleanup()
	m := staged.manifest
	// 🔴 Homes of one user are kept apart by each plugin's confinement (#3426
	// requirement 16): the new plugin must declare it too, before any code is spent.
	if opts.RequireConfined && !m.ConfinesCommands {
		return fail(ExitConfig, "this machine already runs another agent, and plugin %s does not confine its commands, so it cannot share an operating-system user with it — use a separate operating-system user for it. Nothing was paired", m.Name)
	}

	// The notice, confirmed before any code is spent (requirement 13).
	say("%s", strings.TrimRight(staged.notice, "\n"))
	switch {
	case opts.AssumeYes:
		say("notice confirmed by --yes")
	case opts.DryRun:
		say("would ask you to confirm the notice above")
	default:
		yes, answered := false, false
		if opts.Confirm != nil {
			yes, answered = opts.Confirm("Install this plugin? [Y/n] ")
		}
		if !answered {
			return fail(ExitConfig, "the notice above needs your confirmation and this run has no terminal to ask on — re-run from a terminal, or with --yes to confirm it")
		}
		if !yes {
			return fail(ExitFailed, "you declined the notice; nothing was installed and no pairing code was used")
		}
	}

	// The preflight (requirement 41): from the asset, nothing installed.
	if m.Preflight != nil {
		if opts.DryRun {
			say("would run the plugin's preflight check")
		} else {
			say("step: the plugin's preflight check")
			if err := runPreflight(ctx, staged, opts.Env, opts.GOOS, out, nil); err != nil {
				return fail(ExitFailed, "%v", err)
			}
		}
	}

	// What the agent's page may set here (#3687): asked before pairing, written
	// after it and before anything of the plugin runs.
	policy, err := decidePolicy(opts, m.Settings, say)
	if err != nil {
		return fail(ExitConfig, "%v", err)
	}

	// An interrupt does not end the wait for a line, so the answers after one
	// are not answers.
	if ctx.Err() != nil {
		return fail(ExitFailed, "interrupted; nothing was installed and no pairing code was used")
	}

	// THEN: pairing.
	if code := pairStep(ctx, opts, out); code != ExitOK {
		return code
	}
	if err := recordAgent(opts, out); err != nil {
		return fail(ExitFailed, "%v", err)
	}
	if policy != nil {
		say("step: write this machine's local policy to %s", filepath.Join(opts.CompanionHome, PolicyFile))
		if err := writePolicy(opts.CompanionHome, *policy); err != nil {
			return fail(ExitFailed, "writing this machine's local policy: %v", err)
		}
	}

	versionDir := staged.homes.Version(staged.version)
	if opts.DryRun {
		say("would install the plugin into %s and run its %d install step(s)", versionDir, len(m.Install))
	} else if err := installPluginVersion(ctx, staged, opts, out); err != nil {
		return fail(ExitFailed, "%v", err)
	}

	vars := staged.vars(versionDir)
	record := Record{
		ManifestVersion: 2, Harness: opts.Harness, Plugin: opts.Plugin,
		GatewayURL: opts.GatewayURL, Service: !opts.NoService,
		LogShipping: opts.Logs.shipping(), HarnessLogLevel: opts.Logs.harnessLevel(),
		PluginOptions: opts.PluginOptions,
		PluginVersion: m.Version, PluginSource: staged.source, PluginPath: versionDir,
		DataDir: staged.homes.DataDir, InstanceHome: staged.homes.InstanceHome,
		Requires: staged.tools, NoticeConfirmed: noticeDigest(staged.notice),
		RunStep:           &PluginStep{Command: renderAll(m.Run.Command, vars), Env: renderEnvMap(m.Run.Env, vars)},
		SignInStep:        renderStep(m.SignIn, vars),
		DoctorStep:        renderStep(m.Doctor, vars),
		UninstallStep:     renderStep(m.Uninstall, vars),
		SignInCommandHint: renderAll(m.SignInCommandHint, vars),
		RefuseHomeUnder:   m.RefuseHomeUnder.For(opts.GOOS),
		PluginFacts:       &PluginFacts{ConfinesCommands: m.ConfinesCommands, DenyRoots: append([]string{}, m.DenyRoots...)},
	}
	if len(record.SignInCommandHint) == 0 {
		record.SignInCommandHint = nil
	}
	// A previous version of the same plugin, set up earlier, stays the one to
	// roll back to.
	if prior, err := ReadRecord(opts.CompanionHome); err == nil && prior.IsPluginProcess() && prior.Plugin == opts.Plugin &&
		prior.Harness == opts.Harness && prior.PluginPath != versionDir {
		record.PreviousPluginPath, record.PreviousPluginVersion = prior.PluginPath, prior.PluginVersion
	}
	if opts.DryRun {
		say("would remember this setup in %s", filepath.Join(opts.CompanionHome, RecordFile))
	} else {
		say("step: remember this setup in %s", filepath.Join(opts.CompanionHome, RecordFile))
		if err := WriteRecord(opts.CompanionHome, record); err != nil {
			return fail(ExitFailed, "remembering the setup: %v", err)
		}
	}

	// The sign-in (requirement 16): after the record, before the service.
	signInFailed := false
	if m.SignIn != nil {
		switch {
		case opts.DryRun:
			say("would run the plugin's sign-in step")
		case opts.SignInTerminal == nil:
			say("The plugin is not signed in yet, and this run has no terminal to do it on. Sign it in later with:")
			say("  %s", signInCommand(opts.CompanionHome, opts.DefaultHome))
		default:
			var err error
			// The sign-in owns the terminal while it runs (#3507): no progress line over it.
			holdWhile(out, func() { err = runSignIn(ctx, record, m, staged.dir, opts.Env, opts.GOOS, *opts.SignInTerminal) })
			if err != nil {
				say("uffici setup: %v — sign in later with %s", err, signInCommand(opts.CompanionHome, opts.DefaultHome))
				signInFailed = true
			}
		}
	}

	// Only now the service (requirement 36).
	if opts.NoService {
		say("Start the companion (or restart it, if it is running) to run the plugin: uffici run")
	} else {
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
		if err := installService(ctx, opts, do, out); err != nil {
			return fail(ExitFailed, "%v", err)
		}
	}

	if opts.DryRun {
		say("would run uffici doctor — a dry run changes nothing on this machine")
		return ExitOK
	}
	say("step: run uffici doctor")
	code := opts.Doctor(ctx)
	if signInFailed && code == ExitOK {
		return ExitFailed
	}
	return code
}

// stagePlugin fetches (or reads) the plugin and checks everything checkable
// before pairing: the notices, the manifest, the homes and the tools.
func stagePlugin(ctx context.Context, opts Options, out io.Writer) (*stagedPlugin, error) {
	repo := PluginRepoPrefix + opts.Plugin
	staged := &stagedPlugin{cleanup: func() {}}
	signedVersion := ""
	what := ""
	if opts.PluginDir != "" {
		dir, err := filepath.Abs(opts.PluginDir)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("--plugin-dir %s is not a directory", opts.PluginDir)
		}
		staged.dir, staged.source, staged.version, what = dir, PluginSourceDir, DevPluginVersion, dir
		_, _ = fmt.Fprintf(out, "plugin from the local folder %s (a development build; no signature)\n", dir)
	} else {
		release := opts.Release(repo)
		if opts.PluginVersion != "" {
			release.Version = opts.PluginVersion
		}
		asset := pluginAsset(opts.Plugin, opts.Harness)
		_, _ = fmt.Fprintf(out, "fetching %s from %s\n", asset, release.Describe())
		data, version, err := release.FetchSigned(ctx, asset)
		if err != nil {
			return nil, err
		}
		stage, err := os.MkdirTemp("", "uffici-plugin-")
		if err != nil {
			return nil, err
		}
		staged.cleanup = func() { _ = os.RemoveAll(stage) }
		top, err := extractTar(data, stage, strings.TrimSuffix(asset, ".tar.gz"))
		if err != nil {
			staged.cleanup()
			return nil, fmt.Errorf("unpacking %s: %w", asset, err)
		}
		staged.dir, staged.source, staged.version, what, signedVersion = top, PluginSourceRelease, version, asset, version
	}
	if err := staged.check(opts, repo, what, signedVersion); err != nil {
		staged.cleanup()
		return nil, err
	}
	tools, err := resolveRequires(ctx, staged.manifest.Requires, opts.LookPath,
		probeFacts{PassEnv: staged.manifest.Run.PassEnv, Env: opts.Env, GOOS: opts.GOOS})
	if err != nil {
		staged.cleanup()
		return nil, err
	}
	staged.tools = tools
	for _, tool := range tools {
		_, _ = fmt.Fprintf(out, "requires %s %s: found %s at %s\n", tool.Tool, requirementOf(staged.manifest, tool.Tool).MinVersion, tool.Version, tool.Path)
	}
	return staged, nil
}

// check holds the staged directory to requirements 2, 3, 7 and 43.
func (s *stagedPlugin) check(opts Options, repo, what, signedVersion string) error {
	raw, err := os.ReadFile(filepath.Join(s.dir, ManifestFile))
	if err != nil {
		return fmt.Errorf("%s carries no %s at its top level", what, ManifestFile)
	}
	if err := checkNotices(s.dir, what); err != nil {
		return err
	}
	m, err := ParseManifest(raw)
	if err != nil {
		return err
	}
	if m.ManifestVersion != 2 {
		return fmt.Errorf("%s holds a version %d manifest — a plugin that is its own process has version 2; refusing it", what, m.ManifestVersion)
	}
	if m.Harness != opts.Harness {
		return fmt.Errorf("%s is for the harness %q, not %q", what, m.Harness, opts.Harness)
	}
	if m.Name != repo {
		return fmt.Errorf("%s names itself %q, not %q — refusing it", what, m.Name, repo)
	}
	if signedVersion != "" && m.Version != signedVersion {
		return fmt.Errorf("%s says it is version %q, but its release was signed at v%s — refusing it", what, m.Version, signedVersion)
	}
	notice, err := readAssetText(s.dir, m.Notice)
	if err != nil {
		return err
	}
	if m.SignInNotice != "" {
		if _, err := readAssetText(s.dir, m.SignInNotice); err != nil {
			return err
		}
	}
	s.manifest, s.notice = m, notice
	s.homes = pluginHomes(opts.CompanionHome, m.Name, opts.Harness, m.InstanceHome, workspaceOf(opts.CompanionHome, opts.Env))
	if err := checkInstanceHome(opts.CompanionHome, s.homes); err != nil {
		return err
	}
	if err := checkRefusedHomes(m.RefuseHomeUnder.For(opts.GOOS), s.homes.paths(opts.CompanionHome)); err != nil {
		return err
	}
	return nil
}

// paths are the four directories a refused home is checked against.
func (h PluginHomes) paths(home string) map[string]string {
	return map[string]string{
		"companion home": home, "workspace": h.Workspace,
		"plugin data directory": h.DataDir, "instance home": h.InstanceHome,
	}
}

// workspaceOf is the workspace as the daemon resolves it for a version 2
// plugin, whose manifest names none: UFFICI_WORKSPACE, else the home's.
func workspaceOf(home string, env func(string) string) string {
	if env != nil {
		if ws := env("UFFICI_WORKSPACE"); ws != "" {
			return ws
		}
	}
	return filepath.Join(home, "workspace")
}

// vars are the four placeholders' values for a version directory.
func (s *stagedPlugin) vars(versionDir string) map[string]string {
	return map[string]string{
		phPluginDir: versionDir, phDataDir: s.homes.DataDir,
		phInstanceHome: s.homes.InstanceHome, phWorkspace: s.homes.Workspace,
	}
}

func requirementOf(m Manifest, tool string) Requirement {
	for _, r := range m.Requires {
		if r.Tool == tool {
			return r
		}
	}
	return Requirement{}
}

// bareCommand replaces a bare first word by its recorded tool's path
// (#3254 requirement 10).
func bareCommand(argv []string, tools []RecordedTool) []string {
	out := append([]string{}, argv...)
	for _, tool := range tools {
		if out[0] == tool.Tool {
			out[0] = tool.Path
			break
		}
	}
	return out
}

// runPreflight runs the manifest's preflight from the staged directory, in its
// small environment, bounded (#3254 requirement 41). out nil discards its
// output (a scheduled upgrade).
func runPreflight(ctx context.Context, s *stagedPlugin, env func(string) string, goos string, out io.Writer, tools []RecordedTool) error {
	if tools == nil {
		tools = s.tools
	}
	home, err := os.MkdirTemp("", "uffici-preflight-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(home) }()
	if out == nil {
		out = io.Discard
	}
	argv := bareCommand(renderAll(s.manifest.Preflight.Command, map[string]string{phPluginDir: s.dir}), tools)
	return runManifestStep(ctx, StepPreflight, -1, *s.manifest.Preflight, stepRun{
		Argv: argv, Dir: s.dir, Bound: bounds.preflight, Out: out,
		Env: StepEnv(StepPreflight, StepFacts{Tools: tools, PassEnv: s.manifest.Run.PassEnv, Env: env, GOOS: goos, TempHome: home}),
	})
}

// installPluginVersion unpacks the staged plugin into its version directory,
// makes the data directory and instance home, and runs the install steps.
// A failed step removes the version directory it made (#3254 requirement 15).
func installPluginVersion(ctx context.Context, s *stagedPlugin, opts Options, out io.Writer) error {
	versionDir := s.homes.Version(s.version)
	created := false
	switch _, err := os.Stat(versionDir); {
	case s.source == PluginSourceDir || errors.Is(err, os.ErrNotExist):
		// A version directory is never rewritten once installed; a development
		// folder's copy is replaced on every setup.
		if err := mkdirPrivate(s.homes.Root, opts.CompanionHome); err != nil {
			return err
		}
		staging, err := os.MkdirTemp(s.homes.Root, ".installing-")
		if err != nil {
			return err
		}
		if err := copyTree(s.dir, staging); err != nil {
			_ = os.RemoveAll(staging)
			return err
		}
		if err := os.Chmod(staging, 0o700); err != nil {
			_ = os.RemoveAll(staging)
			return err
		}
		if err := os.RemoveAll(versionDir); err != nil {
			_ = os.RemoveAll(staging)
			return err
		}
		if err := os.Rename(staging, versionDir); err != nil {
			_ = os.RemoveAll(staging)
			return err
		}
		created = true
	case err != nil:
		return err
	default:
		_, _ = fmt.Fprintf(out, "plugin %s is already installed in %s; its install steps are not run again\n", s.version, versionDir)
		return nil
	}
	_, _ = fmt.Fprintf(out, "installed the plugin into %s\n", versionDir)
	for _, dir := range []string{s.homes.DataDir, filepath.Join(s.homes.DataDir, "home"), s.homes.InstanceHome} {
		if err := mkdirPrivate(dir, opts.CompanionHome); err != nil {
			return err
		}
	}
	if err := runInstallSteps(ctx, s.manifest, s.vars(versionDir), versionDir, s.tools, s.homes, opts.Env, opts.GOOS, opts.PluginOptions, out); err != nil {
		if created {
			_ = os.RemoveAll(versionDir)
		}
		return err
	}
	return nil
}

// runInstallSteps runs every install step, in order, in the version directory.
func runInstallSteps(ctx context.Context, m Manifest, vars map[string]string, dir string, tools []RecordedTool, homes PluginHomes, env func(string) string, goos, pluginOptions string, out io.Writer) error {
	facts := StepFacts{
		Tools: tools, PassEnv: m.Run.PassEnv, Env: env, GOOS: goos,
		DataDir: homes.DataDir, InstanceHome: homes.InstanceHome, RunEnv: renderEnvMap(m.Run.Env, vars),
		PluginOptions: pluginOptions,
	}
	for i, step := range m.Install {
		_, _ = fmt.Fprintf(out, "step: the plugin's install step %d of %d\n", i+1, len(m.Install))
		if err := runManifestStep(ctx, StepInstall, i, step, stepRun{
			Argv: bareCommand(renderAll(step.Command, vars), tools), Dir: dir, Out: out,
			Env: StepEnv(StepInstall, facts),
		}); err != nil {
			return err
		}
	}
	return nil
}

// renderEnvMap renders every value of a run.env.
func renderEnvMap(env map[string]string, vars map[string]string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	out := make(map[string]string, len(env))
	for name, value := range env {
		out[name] = render(value, vars)
	}
	return out
}

// noticeDigest is the record's trace of the confirmed notice: its digest only.
func noticeDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// signInCommand is the line a person runs to sign the plugin in later — never
// the step's argv, which only works inside the environment the companion builds.
func signInCommand(home, defaultHome string) string {
	if defaultHome != "" && filepath.Clean(home) == filepath.Clean(defaultHome) {
		return "uffici sign-in"
	}
	return "uffici sign-in --home " + home
}
