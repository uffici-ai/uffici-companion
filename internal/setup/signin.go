package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// SignInOptions is what `uffici sign-in` decides from (#3254 requirement 42).
type SignInOptions struct {
	CompanionHome string
	PrintCommand  bool
	// Terminal is the person's terminal; nil is a run with none.
	Terminal *Terminal
	Env      func(string) string
	GOOS     string
}

// SignIn runs the recorded plugin's sign-in step attached to the person's
// terminal, or with PrintCommand prints the commands the plugin declares. It
// never pairs, never changes the record and never signals the companion.
func SignIn(ctx context.Context, opts SignInOptions, out io.Writer) int {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }
	record, err := ReadRecord(opts.CompanionHome)
	if err != nil && !errors.Is(err, ErrNoRecord) {
		say("uffici sign-in: %v", err)
		return ExitFailed
	}
	if !record.IsPluginProcess() {
		say("uffici sign-in: this machine has no plugin that is its own process set up — nothing to sign in")
		return ExitFailed
	}
	if opts.PrintCommand {
		if len(record.SignInCommandHint) == 0 {
			say("uffici sign-in: this plugin declares no command to sign in by hand")
			return ExitFailed
		}
		for _, line := range record.SignInCommandHint {
			say("%s", line)
		}
		return ExitOK
	}
	if record.SignInStep == nil {
		say("uffici sign-in: this plugin has no sign-in step")
		return ExitFailed
	}
	if opts.Terminal == nil {
		say("uffici sign-in: signing in needs your terminal, and this run has none — run it from a terminal")
		return ExitConfig
	}
	m, err := InstalledManifest(record)
	if err != nil {
		say("uffici sign-in: %v — run uffici setup again", err)
		return ExitFailed
	}
	if err := runSignIn(ctx, record, m, record.PluginPath, opts.Env, opts.GOOS, *opts.Terminal); err != nil {
		say("uffici sign-in: %v", err)
		var step StepError
		if errors.As(err, &step) {
			return step.Code
		}
		return ExitFailed
	}
	say("signed in")
	return ExitOK
}

// InstalledManifest reads the manifest of the record's current plugin
// directory.
func InstalledManifest(record Record) (Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(record.PluginPath, ManifestFile))
	if err != nil {
		return Manifest{}, fmt.Errorf("the installed plugin's %s cannot be read", ManifestFile)
	}
	return ParseManifest(raw)
}

// runSignIn re-checks the recorded tools, prints the sign-in notice from dir
// and runs the recorded step attached to the terminal: its output is the
// person's, never captured.
func runSignIn(ctx context.Context, record Record, m Manifest, dir string, env func(string) string, goos string, terminal Terminal) error {
	tools, err := checkRecordedTools(ctx, record.Requires, m.Requires, probeFacts{PassEnv: m.Run.PassEnv, Env: env, GOOS: goos})
	if err != nil {
		return err
	}
	if m.SignInNotice != "" {
		text, err := readAssetText(dir, m.SignInNotice)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(terminal.Out, strings.TrimRight(text, "\n"))
	}
	step := *record.SignInStep
	return runManifestStep(ctx, StepSignIn, -1, step, stepRun{
		Argv: bareCommand(step.Command, tools), Dir: record.PluginPath, Terminal: &terminal,
		Env: StepEnv(StepSignIn, StepFacts{
			Tools: tools, PassEnv: m.Run.PassEnv, Env: env, GOOS: goos,
			DataDir: record.DataDir, InstanceHome: record.InstanceHome, RunEnv: record.RunStep.Env, PluginOptions: record.PluginOptions,
		}),
	})
}
