package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/uffici-ai/uffici-companion/internal/build"
	"github.com/uffici-ai/uffici-companion/internal/pluginrun"
	"github.com/uffici-ai/uffici-companion/internal/setup"
)

// reportPluginProcess is the doctor's section for a plugin that is its own
// process (#3254 requirement 29): the process's state as the running companion
// last wrote it, then what the record and the installed manifest say. It
// reports whether nothing failed; a home with no such plugin prints nothing.
func reportPluginProcess(ctx context.Context, config Config, out io.Writer, say func(label, value string)) bool {
	env := config.Env
	if env == nil {
		env = os.Getenv
	}
	userHome, _ := os.UserHomeDir()
	ok := setup.PluginDoctor(ctx, setup.PluginDoctorOptions{
		Home: config.Home, DefaultHome: filepath.Join(userHome, ".uffici"),
		DevBuild: config.Version == build.DevVersion || (config.Version == "" && build.Version() == build.DevVersion),
		Env:      env, GOOS: runtime.GOOS, Say: say, Out: out,
	})
	if state, found := pluginrun.ReadState(config.Home); found {
		say("process", describeProcess(state))
		if state.State == pluginrun.StateNotStarted {
			ok = false
		}
	}
	return ok
}

// describeProcess is the doctor's line for the plugin process.
func describeProcess(state pluginrun.State) string {
	var line string
	switch state.State {
	case pluginrun.StateRunning:
		line = "running " + state.PluginVersion
	case pluginrun.StateRestarting:
		line = "restarting"
		if state.LastExitCode != nil {
			line += fmt.Sprintf(" — it last exited with code %d", *state.LastExitCode)
		}
	case pluginrun.StateNotStarted:
		line = "not started (" + state.Reason + ")"
	default:
		line = state.State
	}
	if state.Restarts > 0 {
		line += fmt.Sprintf(", restarted %d times", state.Restarts)
	}
	if state.RolledBackFrom != "" {
		line += ", rolled back from " + state.RolledBackFrom
	}
	return line
}

// ResetSettings is `uffici doctor --reset-settings` (#3431): the installed
// plugin's doctor step run with that one argument, its answer printed. 🔴
// Generic: the companion names no file and resets nothing itself.
func ResetSettings(ctx context.Context, config Config, out io.Writer) int {
	env := config.Env
	if env == nil {
		env = os.Getenv
	}
	err := setup.PluginDoctorStep(ctx, setup.PluginDoctorOptions{
		Home: config.Home, Env: env, GOOS: runtime.GOOS, Out: out,
	}, setup.ResetSettingsArg)
	if err != nil {
		_, _ = fmt.Fprintf(out, "  %-12s %v\n", "reset", err)
		return ExitMiss
	}
	_, _ = fmt.Fprintf(out, "  %-12s %s\n", "reset", "done — the plugin answered above")
	return ExitOK
}
