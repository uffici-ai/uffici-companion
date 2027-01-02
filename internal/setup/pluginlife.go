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

// DirSourceOnRelease is the sentence for a record whose plugin a development
// build installed from a local folder, read by a release build (#3254
// requirement 38).
const DirSourceOnRelease = "this plugin was installed from a local folder by a development build; run setup again"

// RunPlan is what `uffici run` starts a version 2 plugin from: the record, the
// installed manifest and the recorded tools as checked just now.
type RunPlan struct {
	Record   Record
	Manifest Manifest
	Tools    []RecordedTool
}

// RunRefusal is why `uffici run` starts no plugin: one sentence, for one warn
// line and the doctor.
type RunRefusal struct {
	Reason   string
	Sentence string
}

// The refusal reasons, a closed vocabulary.
const (
	RefusedDirSource   = "dir_source"
	RefusedManifest    = "manifest"
	RefusedTools       = "tools"
	RefusedHome        = "refused_home"
	RefusedNoRunStep   = "no_run_step"
	RefusedRecordState = "record"
)

// PlanPluginRun reads the record and decides whether a version 2 plugin may
// start (#3254 requirements 22, 38, 43, 9): nil and nil when the record holds
// none. A refusal is not an error: the companion runs on without a plugin.
func PlanPluginRun(ctx context.Context, home string, devBuild bool, env func(string) string, goos string) (*RunPlan, *RunRefusal) {
	record, err := ReadRecord(home)
	if errors.Is(err, ErrNoRecord) {
		return nil, nil
	}
	if err != nil {
		return nil, &RunRefusal{Reason: RefusedRecordState, Sentence: err.Error()}
	}
	if !record.IsPluginProcess() {
		return nil, nil
	}
	if record.PluginSource == PluginSourceDir && !devBuild {
		return nil, &RunRefusal{Reason: RefusedDirSource, Sentence: DirSourceOnRelease}
	}
	m, err := InstalledManifest(record)
	if err != nil {
		return nil, &RunRefusal{Reason: RefusedManifest, Sentence: err.Error() + " — run uffici setup again"}
	}
	if err := checkRefusedHomes(record.RefuseHomeUnder, recordPaths(home, record, env)); err != nil {
		return nil, &RunRefusal{Reason: RefusedHome, Sentence: err.Error()}
	}
	tools, err := checkRecordedTools(ctx, record.Requires, m.Requires, probeFacts{PassEnv: m.Run.PassEnv, Env: env, GOOS: goos})
	if err != nil {
		return nil, &RunRefusal{Reason: RefusedTools, Sentence: err.Error()}
	}
	return &RunPlan{Record: record, Manifest: m, Tools: tools}, nil
}

// recordPaths are the four directories a refused home is checked against, as
// the record names them.
func recordPaths(home string, record Record, env func(string) string) map[string]string {
	return map[string]string{
		"companion home": home, "workspace": workspaceOf(home, env),
		"plugin data directory": record.DataDir, "instance home": record.InstanceHome,
	}
}

// RunCommand is the plugin's argv with a bare tool name replaced by its
// recorded path (#3254 requirement 10).
func (p *RunPlan) RunCommand() []string { return bareCommand(p.Record.RunStep.Command, p.Tools) }

// ConfirmPluginStarted is the first hello of a plugin pending its upgrade: the
// pending flag is cleared and every version directory but the current and the
// previous one is removed (#3254 requirement 19). A record not pending is left
// alone.
func ConfirmPluginStarted(home string) error {
	return ConfirmPluginStartedAt(home, time.Now())
}

// ConfirmPluginStartedAt is ConfirmPluginStarted with the instant the hello was
// accepted, kept in the record for the upgrade's ready wait (#3531 review).
func ConfirmPluginStartedAt(home string, helloAt time.Time) error {
	record, err := ReadRecord(home)
	if err != nil || !record.IsPluginProcess() || !record.PendingUpgrade {
		return err
	}
	record.PendingUpgrade = false
	record.PluginHelloAt = helloAt
	if err := WriteRecord(home, record); err != nil {
		return err
	}
	root := filepath.Dir(record.PluginPath)
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || path == record.PluginPath || path == record.PreviousPluginPath {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return nil
}

// RollBackPlugin puts the previous version back in the record: its directory,
// its manifest's steps rendered for it, and the failed version remembered so
// upgrade does not try it again (#3254 requirement 19).
func RollBackPlugin(home string, env func(string) string, goos string) (Record, error) {
	record, err := ReadRecord(home)
	if err != nil {
		return record, err
	}
	if record.PreviousPluginPath == "" {
		return record, fmt.Errorf("no previous plugin to roll back to")
	}
	previous := record
	previous.PluginPath = record.PreviousPluginPath
	m, err := InstalledManifest(previous)
	if err != nil {
		return record, err
	}
	vars := map[string]string{
		phPluginDir: previous.PluginPath, phDataDir: record.DataDir,
		phInstanceHome: record.InstanceHome, phWorkspace: workspaceOf(home, env),
	}
	previous.PluginVersion = record.PreviousPluginVersion
	previous.PreviousPluginPath, previous.PreviousPluginVersion = "", ""
	previous.RolledBackPluginVersion = record.PluginVersion
	previous.PendingUpgrade = false
	previous = renderedFor(previous, m, vars, goos)
	if err := WriteRecord(home, previous); err != nil {
		return record, err
	}
	return previous, nil
}

// renderedFor is record with every step and fact its plugin's manifest m gives
// it, rendered for vars — what a rollback and a downgrade both write.
func renderedFor(record Record, m Manifest, vars map[string]string, goos string) Record {
	record.RunStep = &PluginStep{Command: renderAll(m.Run.Command, vars), Env: renderEnvMap(m.Run.Env, vars)}
	record.SignInStep, record.DoctorStep = renderStep(m.SignIn, vars), renderStep(m.Doctor, vars)
	record.UninstallStep = renderStep(m.Uninstall, vars)
	record.SignInCommandHint = nil
	if len(m.SignInCommandHint) > 0 {
		record.SignInCommandHint = renderAll(m.SignInCommandHint, vars)
	}
	record.RefuseHomeUnder = m.RefuseHomeUnder.For(goos)
	record.PluginFacts = &PluginFacts{ConfinesCommands: m.ConfinesCommands, DenyRoots: append([]string{}, m.DenyRoots...)}
	return record
}

// PluginDoctorOptions is what the doctor's plugin section reads.
type PluginDoctorOptions struct {
	Home string
	// DefaultHome is the home `uffici sign-in` uses with no --home.
	DefaultHome string
	DevBuild    bool
	Env         func(string) string
	GOOS        string
	// Say prints one labelled line on the terminal.
	Say func(label, value string)
	// Out takes the plugin's doctor step's output, prefixed `plugin`.
	Out io.Writer
}

// PluginDoctor prints what `uffici doctor` reports of a version 2 plugin
// (#3254 requirement 29) — never a step's argv — and reports whether nothing
// failed. A record holding none prints nothing.
func PluginDoctor(ctx context.Context, o PluginDoctorOptions) bool {
	record, err := ReadRecord(o.Home)
	if err != nil || !record.IsPluginProcess() {
		return err == nil || errors.Is(err, ErrNoRecord)
	}
	ok := true
	source := "a signed release"
	if record.PluginSource == PluginSourceDir {
		source = "a local folder"
	}
	o.Say("plugin", fmt.Sprintf("%s %s for %s, from %s, in %s", PluginRepoPrefix+record.Plugin, record.PluginVersion, record.Harness, source, record.PluginPath))
	if record.PluginSource == PluginSourceDir && !o.DevBuild {
		o.Say("plugin", DirSourceOnRelease)
		ok = false
	}
	if record.PreviousPluginVersion != "" && record.PreviousPluginPath != "" {
		o.Say("previous", previousKeptSentence(record.PreviousPluginVersion, record.PreviousPluginPath))
	}
	if record.RolledBackPluginVersion != "" {
		o.Say("rolled back", fmt.Sprintf("plugin %s did not start, and the companion went back to %s", record.RolledBackPluginVersion, record.PluginVersion))
	}
	m, err := InstalledManifest(record)
	if err != nil {
		o.Say("plugin", err.Error()+" — run uffici setup again")
		return false
	}
	facts := probeFacts{PassEnv: m.Run.PassEnv, Env: o.Env, GOOS: o.GOOS}
	recorded := map[string]RecordedTool{}
	for _, tool := range record.Requires {
		recorded[tool.Tool] = tool
	}
	var tools []RecordedTool
	for _, req := range m.Requires {
		tool, found := recorded[req.Tool]
		if !found {
			o.Say("requires", fmt.Sprintf("%s: not recorded — run uffici setup again", req.Tool))
			ok = false
			continue
		}
		version, err := checkTool(ctx, tool, req, append(tools, tool), facts)
		if err != nil {
			o.Say("requires", fmt.Sprintf("%s at %s (recorded %s): %v — run uffici setup again", tool.Tool, tool.Path, tool.Version, err))
			ok = false
			continue
		}
		o.Say("requires", fmt.Sprintf("%s at %s: recorded %s, present %s", tool.Tool, tool.Path, tool.Version, version))
		tools = append(tools, tool)
	}
	if err := checkRefusedHomes(record.RefuseHomeUnder, recordPaths(o.Home, record, o.Env)); err != nil {
		o.Say("home", err.Error())
		ok = false
	}
	if notice, err := readAssetText(record.PluginPath, m.Notice); err == nil {
		o.Say("notice", strings.ReplaceAll(strings.TrimRight(notice, "\n"), "\n", "\n               "))
	}
	o.Say("notices", filepath.Join(record.PluginPath, NoticesFile))
	if record.SignInStep != nil {
		line := signInCommand(o.Home, o.DefaultHome)
		// The notice describes the plugin's default sign-in. A machine set up with plugin
		// options may sign in another way, which the plugin's own check reports below, so the
		// notice is left out there rather than contradict it.
		if m.SignInNotice != "" && record.PluginOptions == "" {
			if text, err := readAssetText(record.PluginPath, m.SignInNotice); err == nil {
				line += " — " + strings.TrimSpace(text)
			}
		}
		o.Say("sign-in", line)
	}
	if record.DoctorStep != nil && len(tools) == len(m.Requires) {
		step := *record.DoctorStep
		err := runManifestStep(ctx, StepDoctor, -1, step, stepRun{
			Argv: bareCommand(step.Command, tools), Dir: record.PluginPath, Bound: bounds.doctor,
			Out: &linePrefixer{out: o.Out, prefix: fmt.Sprintf("  %-12s ", "plugin")},
			Env: StepEnv(StepDoctor, StepFacts{
				Tools: tools, PassEnv: m.Run.PassEnv, Env: o.Env, GOOS: o.GOOS,
				DataDir: record.DataDir, InstanceHome: record.InstanceHome, RunEnv: record.RunStep.Env, PluginOptions: record.PluginOptions,
			}),
		})
		if err != nil {
			o.Say("plugin check", err.Error())
			ok = false
		} else {
			o.Say("plugin check", "passed")
		}
	}
	return ok
}

// linePrefixer writes each line of a step's output with a label before it.
type linePrefixer struct {
	out     io.Writer
	prefix  string
	partial bool
}

func (l *linePrefixer) Write(p []byte) (int, error) {
	if l.out == nil {
		return len(p), nil
	}
	for _, line := range strings.SplitAfter(string(p), "\n") {
		if line == "" {
			continue
		}
		if !l.partial {
			_, _ = io.WriteString(l.out, l.prefix)
		}
		_, _ = io.WriteString(l.out, line)
		l.partial = !strings.HasSuffix(line, "\n")
	}
	return len(p), nil
}

// ResetSettingsArg is the one argument `uffici doctor --reset-settings`
// appends to the manifest's doctor step (#3431). 🔴 The companion names no
// file and knows nothing of what the plugin resets: it runs the step and
// prints its answer.
const ResetSettingsArg = "--reset-settings"

// ErrNoDoctorStep is a home whose plugin declares no doctor step to run.
var ErrNoDoctorStep = errors.New("the installed plugin has no doctor step — nothing to reset")

// PluginDoctorStep runs the installed plugin's doctor step with extra appended
// to its command, its output on o.Out prefixed `plugin` (#3431). Nothing else
// of the doctor runs; a tool that no longer checks out is an error naming it.
func PluginDoctorStep(ctx context.Context, o PluginDoctorOptions, extra ...string) error {
	record, err := ReadRecord(o.Home)
	if err != nil {
		return err
	}
	if !record.IsPluginProcess() || record.DoctorStep == nil {
		return ErrNoDoctorStep
	}
	return runRecordedStep(ctx, o, record, StepDoctor, *record.DoctorStep, bounds.doctor, extra...)
}

// ErrNoUninstallStep is a home whose plugin declares no uninstall step.
var ErrNoUninstallStep = errors.New("the installed plugin has no uninstall step")

// PluginUninstallStep runs the installed plugin's uninstall step (#3427), its
// output on o.Out prefixed `plugin`, bounded like the doctor step.
func PluginUninstallStep(ctx context.Context, o PluginDoctorOptions) error {
	record, err := ReadRecord(o.Home)
	if err != nil {
		return err
	}
	if !record.IsPluginProcess() || record.UninstallStep == nil {
		return ErrNoUninstallStep
	}
	return runRecordedStep(ctx, o, record, StepUninstall, *record.UninstallStep, bounds.doctor)
}

// runRecordedStep runs one of the record's rendered steps under the rules every
// manifest step runs under, once the plugin's recorded tools still check out.
func runRecordedStep(ctx context.Context, o PluginDoctorOptions, record Record, kind StepKind, step PluginStep, bound time.Duration, extra ...string) error {
	m, err := InstalledManifest(record)
	if err != nil {
		return fmt.Errorf("%w — run uffici setup again", err)
	}
	facts := probeFacts{PassEnv: m.Run.PassEnv, Env: o.Env, GOOS: o.GOOS}
	recorded := map[string]RecordedTool{}
	for _, tool := range record.Requires {
		recorded[tool.Tool] = tool
	}
	var tools []RecordedTool
	for _, req := range m.Requires {
		tool, found := recorded[req.Tool]
		if !found {
			return fmt.Errorf("%s: not recorded — run uffici setup again", req.Tool)
		}
		if _, err := checkTool(ctx, tool, req, append(tools, tool), facts); err != nil {
			return fmt.Errorf("%s at %s: %w — run uffici setup again", tool.Tool, tool.Path, err)
		}
		tools = append(tools, tool)
	}
	return runManifestStep(ctx, kind, -1, step, stepRun{
		Argv: append(bareCommand(step.Command, tools), extra...), Dir: record.PluginPath, Bound: bound,
		Out: &linePrefixer{out: o.Out, prefix: fmt.Sprintf("  %-12s ", "plugin")},
		Env: StepEnv(kind, StepFacts{
			Tools: tools, PassEnv: m.Run.PassEnv, Env: o.Env, GOOS: o.GOOS,
			DataDir: record.DataDir, InstanceHome: record.InstanceHome, RunEnv: record.RunStep.Env, PluginOptions: record.PluginOptions,
		}),
	})
}
