package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/procgroup"
)

// StepKind names what a version 2 manifest runs (#3254 requirements 10, 11, 41).
type StepKind string

// The step kinds, and the version probe (requirement 9), which gets the
// preflight's smaller environment.
const (
	StepPreflight StepKind = "preflight"
	StepInstall   StepKind = "install"
	StepSignIn    StepKind = "signIn"
	StepDoctor    StepKind = "doctor"
	StepUninstall StepKind = "uninstall"
	StepRun       StepKind = "run"
	StepProbe     StepKind = "probe"
)

// The bounds of the steps (#3254 Interfaces).
const (
	ProbeBound     = 5 * time.Second
	PreflightBound = 60 * time.Second
	DoctorBound    = 30 * time.Second
)

// bounds are the bounds in force: the constants, shortened by tests only.
var bounds = struct{ probe, preflight, doctor time.Duration }{ProbeBound, PreflightBound, DoctorBound}

// systemPath ends every step's search path.
const systemPath = "/usr/bin:/bin"

// The variables the companion itself sets for a plugin (#3254 requirement 11).
const (
	EnvWireSocket    = "UFFICI_WIRE_SOCKET"
	EnvWireTokenFile = "UFFICI_WIRE_TOKEN_FILE"
	EnvSocketDir     = "UFFICI_SOCKET_DIR"
	EnvPluginData    = "UFFICI_PLUGIN_DATA"
	EnvInstanceHome  = "UFFICI_INSTANCE_HOME"
	EnvLocalDisplay  = "UFFICI_LOCAL_DISPLAY"
	// EnvPluginOptions carries the machine's plugin options, comma-separated, to
	// every step that runs in the plugin's homes: words the plugin defines and
	// the companion only records and passes on (see PluginOptions).
	EnvPluginOptions = "UFFICI_PLUGIN_OPTIONS"
)

// StepFacts is what a step's environment is built from — never the
// companion's own environment beyond the names it lists.
type StepFacts struct {
	// Tools are the recorded `requires` paths, in manifest order.
	Tools []RecordedTool
	// PassEnv are the manifest's pass-through names; Env reads their values.
	PassEnv []string
	Env     func(string) string
	GOOS    string
	// DataDir and InstanceHome are the plugin's; empty before setup made them.
	DataDir, InstanceHome string
	// The wire, for the run step only.
	WireSocket, WireTokenFile, SocketDir string
	// RunEnv is the manifest's run.env, rendered.
	RunEnv map[string]string
	// TempHome is the empty HOME of the preflight and the probe.
	TempHome string
	// PluginOptions are the recorded plugin options, normalized; empty passes none.
	PluginOptions string
}

// StepPath is the search path of every manifest-run step (#3254 requirement
// 10): the directory of each recorded tool, in order, then the system's.
func StepPath(tools []RecordedTool) string {
	var dirs []string
	for _, tool := range tools {
		dir := filepath.Dir(tool.Path)
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return joinPath(append(dirs, systemPath))
}

func joinPath(parts []string) string {
	out := ""
	for i, part := range parts {
		if i > 0 {
			out += string(os.PathListSeparator)
		}
		out += part
	}
	return out
}

// StepEnv builds a step's environment from nothing (#3254 requirement 11; the
// preflight's and the probe's, requirement 41).
func StepEnv(kind StepKind, f StepFacts) []string {
	env := []string{"PATH=" + StepPath(f.Tools)}
	passed := map[string]bool{}
	for _, name := range f.PassEnv {
		if !slices.Contains(PermittedPassEnv, name) || f.Env == nil {
			continue
		}
		if value := f.Env(name); value != "" {
			env = append(env, name+"="+value)
			passed[name] = true
		}
	}
	small := kind == StepPreflight || kind == StepProbe
	if !passed["HOME"] {
		if small {
			env = append(env, "HOME="+f.TempHome)
		} else {
			env = append(env, "HOME="+filepath.Join(f.DataDir, "home"))
		}
	}
	if small {
		return env
	}
	env = append(env, EnvPluginData+"="+f.DataDir, EnvInstanceHome+"="+f.InstanceHome)
	if kind == StepRun {
		env = append(env, EnvWireSocket+"="+f.WireSocket, EnvWireTokenFile+"="+f.WireTokenFile, EnvSocketDir+"="+f.SocketDir)
	}
	if f.PluginOptions != "" {
		env = append(env, EnvPluginOptions+"="+f.PluginOptions)
	}
	if kind == StepSignIn && localDisplay(f.GOOS, f.Env) {
		env = append(env, EnvLocalDisplay+"=1")
	}
	for _, name := range sortedKeys(f.RunEnv) {
		env = append(env, name+"="+f.RunEnv[name])
	}
	return env
}

// localDisplay is whether the person's session is local and graphical: the
// answer is passed to a sign-in step, never the variables it came from.
func localDisplay(goos string, env func(string) string) bool {
	if env == nil || env("SSH_CONNECTION") != "" || env("SSH_TTY") != "" {
		return false
	}
	switch goos {
	case "darwin":
		return true
	case "linux":
		return env("DISPLAY") != "" || env("WAYLAND_DISPLAY") != ""
	}
	return false
}

// Terminal is the person's terminal a step is attached to.
type Terminal struct {
	In  *os.File
	Out io.Writer
}

// stepRun is one step to run.
type stepRun struct {
	Argv []string
	Dir  string
	Env  []string
	// Bound is the step's time limit; zero is none. At the bound its process
	// group is killed.
	Bound time.Duration
	// Out takes the step's output: the person's terminal, never a log.
	Out io.Writer
	// Terminal attaches the step to the person's terminal, in the companion's
	// own process group (a background group reading a terminal is stopped).
	Terminal *Terminal
}

// errStepBound is a step that outlived its bound.
var errStepBound = errors.New("the step ran past its bound")

// runStepProcess runs a step and returns its exit code. Standard input is
// closed unless the step is attached to a terminal; no shell is involved.
func runStepProcess(ctx context.Context, s stepRun) (int, error) {
	cmd := exec.Command(s.Argv[0], s.Argv[1:]...)
	cmd.Dir = s.Dir
	cmd.Env = s.Env
	if s.Terminal != nil {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = s.Terminal.In, s.Terminal.Out, s.Terminal.Out
	} else {
		cmd.Stdout, cmd.Stderr = s.Out, s.Out
		procgroup.Prepare(cmd)
	}
	// A grandchild holding the output open never keeps the step from ending.
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return -1, fmt.Errorf("starting %s: %w", filepath.Base(s.Argv[0]), err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var timeout <-chan time.Time
	if s.Bound > 0 {
		timer := time.NewTimer(s.Bound)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case err := <-done:
		return exitCode(err)
	case <-timeout:
		killStep(cmd, s.Terminal == nil)
		_, _ = exitCode(<-done) // the process is gone; how it ended no longer matters
		return -1, errStepBound
	case <-ctx.Done():
		killStep(cmd, s.Terminal == nil)
		_, _ = exitCode(<-done) // the process is gone; how it ended no longer matters
		return -1, ctx.Err()
	}
}

func killStep(cmd *exec.Cmd, group bool) {
	if group {
		_ = procgroup.Kill(cmd.Process.Pid)
		return
	}
	_ = cmd.Process.Kill()
}

func exitCode(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return -1, err
}

// stepFailure is the sentence for a step that exited non-zero: the manifest's
// for that code, else the step's kind, index and code.
func stepFailure(kind StepKind, index int, code int, failures map[string]string) string {
	if sentence, ok := failures[strconv.Itoa(code)]; ok {
		return sentence
	}
	if index >= 0 {
		return fmt.Sprintf("the plugin's %s step %d exited with code %d", kind, index+1, code)
	}
	return fmt.Sprintf("the plugin's %s step exited with code %d", kind, code)
}

// runManifestStep runs a step and turns its outcome into an error carrying the
// sentence to print, or nil.
func runManifestStep(ctx context.Context, kind StepKind, index int, step PluginStep, s stepRun) error {
	code, err := runStepProcess(ctx, s)
	switch {
	case errors.Is(err, errStepBound):
		return fmt.Errorf("the plugin's %s step ran past its %s bound and was stopped", kind, s.Bound)
	case err != nil:
		return fmt.Errorf("the plugin's %s step could not run: %w", kind, err)
	case code != 0:
		return StepError{Code: code, Sentence: stepFailure(kind, index, code, step.Failures)}
	}
	return nil
}

// StepError is a step that exited non-zero: its code and the sentence to say.
type StepError struct {
	Code     int
	Sentence string
}

func (e StepError) Error() string { return e.Sentence }
