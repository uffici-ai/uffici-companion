//go:build unix

package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func resetOptions(r *pluginRig, out *bytes.Buffer) PluginDoctorOptions {
	return PluginDoctorOptions{Home: r.home, GOOS: runtime.GOOS, Out: out,
		Env: func(key string) string { return r.env[key] }}
}

// 🔴 #3431: `uffici doctor --reset-settings` runs the manifest's doctor step
// with exactly that one argument appended, and prints its answer. The scripted
// `kit exit` needs an argument: alone it fails, with the reset argument it
// answers — so a pass proves the argument reached the step.
func TestTheResetRunsTheDoctorStepWithItsOneArgument(t *testing.T) {
	r := installedRig(t)
	record := r.record()
	record.DoctorStep = &PluginStep{Command: []string{"kit", "exit"}}
	if err := WriteRecord(r.home, record); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := PluginDoctorStep(context.Background(), resetOptions(r, &out), ResetSettingsArg); err != nil {
		t.Fatalf("the reset failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "  plugin       step output marker") {
		t.Fatalf("the step's answer was not printed: %q", out.String())
	}
	out.Reset()
	if err := PluginDoctorStep(context.Background(), resetOptions(r, &out)); err == nil {
		t.Fatal("the step without its argument passed — the test proves nothing")
	}
}

func TestTheResetNeedsADoctorStep(t *testing.T) {
	r := installedRig(t)
	record := r.record()
	record.DoctorStep = nil
	if err := WriteRecord(r.home, record); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := PluginDoctorStep(context.Background(), resetOptions(r, &out), ResetSettingsArg); !errors.Is(err, ErrNoDoctorStep) {
		t.Fatalf("got %v", err)
	}
}

// #3427 requirement 7: setup records the manifest's `uninstall` step, and
// `uffici uninstall` runs it — in the step's own environment, like every step.
func TestUninstallRunsTheRecordedUninstallStep(t *testing.T) {
	r := installedRig(t)
	record := r.record()
	if record.UninstallStep == nil {
		t.Fatal("setup did not record the manifest's uninstall step")
	}
	var out bytes.Buffer
	if err := PluginUninstallStep(context.Background(), resetOptions(r, &out)); err != nil {
		t.Fatalf("the uninstall step failed: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(record.DataDir, "uninstall.env")); err != nil {
		t.Fatalf("the step did not run: %v", err)
	}
	record.UninstallStep = nil
	if err := WriteRecord(r.home, record); err != nil {
		t.Fatal(err)
	}
	if err := PluginUninstallStep(context.Background(), resetOptions(r, &out)); !errors.Is(err, ErrNoUninstallStep) {
		t.Fatalf("got %v", err)
	}
}
