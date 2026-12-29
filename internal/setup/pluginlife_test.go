//go:build unix

package setup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// doctorLines runs the doctor's plugin section and returns its labelled lines.
func doctorLines(t *testing.T, r *pluginRig, devBuild bool) (lines []string, out string, ok bool) {
	t.Helper()
	var buf bytes.Buffer
	ok = PluginDoctor(context.Background(), PluginDoctorOptions{
		Home: r.home, DefaultHome: r.home, DevBuild: devBuild, GOOS: runtime.GOOS,
		Env: func(key string) string { return r.env[key] },
		Say: func(label, value string) { lines = append(lines, label+": "+value) }, Out: &buf,
	})
	return lines, buf.String(), ok
}

func installedRig(t *testing.T) *pluginRig {
	t.Helper()
	r := newPluginRig(t)
	if code := r.run(); code != ExitOK {
		t.Fatalf("setup exited %d\n%s", code, r.out)
	}
	return r
}

func hasLine(lines []string, prefix string) bool {
	return slices.ContainsFunc(lines, func(line string) bool { return strings.HasPrefix(line, prefix) })
}

func TestPluginDoctorReportsTheInstalledPluginWithoutItsArgv(t *testing.T) {
	r := installedRig(t)
	lines, out, ok := doctorLines(t, r, true)
	if !ok {
		t.Fatalf("the doctor failed: %v", lines)
	}
	record := r.record()
	for _, prefix := range []string{
		"plugin: uffici-for-kit 1.0.0 for example, from a local folder, in " + record.PluginPath,
		"requires: kit at " + filepath.Join(r.toolDir, "kit") + ": recorded 2.3.1, present 2.3.1",
		"notice: Kit runs the example harness",
		"notices: " + filepath.Join(record.PluginPath, NoticesFile),
		"sign-in: uffici sign-in — Sign in to the example harness now.",
		"plugin check: passed",
	} {
		if !hasLine(lines, prefix) {
			t.Errorf("no line %q in %v", prefix, lines)
		}
	}
	for _, line := range lines {
		if strings.Contains(line, "dumpenv") {
			t.Errorf("the doctor printed a step's argv: %q", line)
		}
	}
	if !strings.Contains(out, "  plugin       step stderr line") {
		t.Errorf("the doctor step's output is not labelled: %q", out)
	}
	env := readEnv(t, filepath.Join(record.DataDir, "doctor.env"))
	want := []string{"HOME", "KIT_MODE", "LANG", "PATH", EnvInstanceHome, EnvPluginData}
	if names := envNames(env); !slices.Equal(names, want) {
		t.Errorf("the doctor step saw %v, want %v", names, want)
	}
}

// 🔴 A machine set up with plugin options may sign in another way than the plugin's
// default: the doctor names the command and leaves the default's notice out, so it never
// contradicts the plugin check that follows.
func TestPluginDoctorLeavesTheSignInNoticeOutOnAMachineWithPluginOptions(t *testing.T) {
	r := newPluginRig(t)
	terminal, _ := pipeTerminal(t)
	r.opts.SignInTerminal = terminal
	r.opts.PluginOptions = "claude-plan"
	if code := r.run(); code != ExitOK {
		t.Fatalf("setup exited %d\n%s", code, r.out)
	}
	lines, _, _ := doctorLines(t, r, true)
	if !hasLine(lines, "sign-in: uffici sign-in") {
		t.Fatalf("no sign-in line in %v", lines)
	}
	for _, line := range lines {
		if strings.Contains(line, "Sign in to the example harness now.") {
			t.Errorf("the default's notice was printed on a machine with plugin options: %q", line)
		}
	}
}

func TestPluginDoctorFailures(t *testing.T) {
	t.Run("a local folder read by a release build", func(t *testing.T) {
		r := installedRig(t)
		lines, _, ok := doctorLines(t, r, false)
		if ok || !slices.Contains(lines, "plugin: "+DirSourceOnRelease) {
			t.Errorf("%v %v", ok, lines)
		}
	})
	t.Run("a tool that is gone", func(t *testing.T) {
		r := installedRig(t)
		if err := os.Remove(filepath.Join(r.toolDir, "kit")); err != nil {
			t.Fatal(err)
		}
		lines, _, ok := doctorLines(t, r, true)
		if ok || !hasLine(lines, "requires: kit at ") || hasLine(lines, "plugin check") {
			t.Errorf("%v %v", ok, lines)
		}
	})
	t.Run("a tool the record does not name", func(t *testing.T) {
		r := installedRig(t)
		record := r.record()
		record.Requires = nil
		if err := WriteRecord(r.home, record); err != nil {
			t.Fatal(err)
		}
		lines, _, ok := doctorLines(t, r, true)
		if ok || !slices.Contains(lines, "requires: kit: not recorded — run uffici setup again") {
			t.Errorf("%v %v", ok, lines)
		}
	})
	t.Run("a doctor step that fails", func(t *testing.T) {
		r := installedRig(t)
		record := r.record()
		record.DoctorStep = &PluginStep{Command: []string{"kit", "exit", "3"}}
		if err := WriteRecord(r.home, record); err != nil {
			t.Fatal(err)
		}
		lines, _, ok := doctorLines(t, r, true)
		if ok || !hasLine(lines, "plugin check: ") || hasLine(lines, "plugin check: passed") {
			t.Errorf("%v %v", ok, lines)
		}
	})
	t.Run("a home under a refused directory", func(t *testing.T) {
		r := installedRig(t)
		record := r.record()
		record.RefuseHomeUnder = []string{r.userHome}
		record.RolledBackPluginVersion = "2.0.0"
		if err := WriteRecord(r.home, record); err != nil {
			t.Fatal(err)
		}
		lines, _, ok := doctorLines(t, r, true)
		if ok || !hasLine(lines, "home: ") || !hasLine(lines, "rolled back: plugin 2.0.0 did not start") {
			t.Errorf("%v %v", ok, lines)
		}
	})
	t.Run("a manifest that is gone", func(t *testing.T) {
		r := installedRig(t)
		if err := os.Remove(filepath.Join(r.record().PluginPath, ManifestFile)); err != nil {
			t.Fatal(err)
		}
		lines, _, ok := doctorLines(t, r, true)
		if ok || !hasLine(lines, "plugin: the installed plugin's") {
			t.Errorf("%v %v", ok, lines)
		}
	})
	t.Run("no record", func(t *testing.T) {
		r := newPluginRig(t)
		lines, _, ok := doctorLines(t, r, true)
		if !ok || len(lines) != 0 {
			t.Errorf("%v %v", ok, lines)
		}
	})
}

func TestRollBackPluginRefusals(t *testing.T) {
	r := installedRig(t)
	if _, err := RollBackPlugin(r.home, nil, runtime.GOOS); err == nil {
		t.Error("rolled back with no previous version")
	}
	record := r.record()
	record.PreviousPluginPath, record.PreviousPluginVersion = filepath.Join(r.home, "gone"), "0.1.0"
	if err := WriteRecord(r.home, record); err != nil {
		t.Fatal(err)
	}
	if _, err := RollBackPlugin(r.home, nil, runtime.GOOS); err == nil {
		t.Error("rolled back to a version with no manifest")
	}
	if _, err := RollBackPlugin(t.TempDir(), nil, runtime.GOOS); err == nil {
		t.Error("rolled back with no record")
	}
	if err := ConfirmPluginStarted(r.home); err != nil {
		t.Errorf("confirming a record not pending: %v", err)
	}
	if r.record().PluginVersion != record.PluginVersion {
		t.Error("confirming a record not pending changed it")
	}
}

func TestPlanPluginRunReadsTheRecordFirst(t *testing.T) {
	home := t.TempDir()
	if plan, refusal := PlanPluginRun(context.Background(), home, true, nil, runtime.GOOS); plan != nil || refusal != nil {
		t.Errorf("no record planned %v %v", plan, refusal)
	}
	writeFile(t, filepath.Join(home, RecordFile), "{")
	if _, refusal := PlanPluginRun(context.Background(), home, true, nil, runtime.GOOS); refusal == nil || refusal.Reason != RefusedRecordState {
		t.Errorf("a corrupt record: %v", refusal)
	}
	if err := WriteRecord(home, Record{Harness: "example"}); err != nil {
		t.Fatal(err)
	}
	if plan, refusal := PlanPluginRun(context.Background(), home, true, nil, runtime.GOOS); plan != nil || refusal != nil {
		t.Errorf("a version 1 record planned %v %v", plan, refusal)
	}
	r := installedRig(t)
	record := r.record()
	record.RefuseHomeUnder = []string{r.userHome}
	if err := WriteRecord(r.home, record); err != nil {
		t.Fatal(err)
	}
	if _, refusal := PlanPluginRun(context.Background(), r.home, true, func(k string) string { return r.env[k] }, runtime.GOOS); refusal == nil || refusal.Reason != RefusedHome {
		t.Errorf("a refused home: %v", refusal)
	}
}

func TestLinePrefixerLabelsEveryLine(t *testing.T) {
	var out bytes.Buffer
	p := &linePrefixer{out: &out, prefix: "> "}
	for _, chunk := range []string{"one\ntw", "o\n", "", "three"} {
		if n, _ := p.Write([]byte(chunk)); n != len(chunk) {
			t.Errorf("wrote %d of %q", n, chunk)
		}
	}
	if out.String() != "> one\n> two\n> three" {
		t.Errorf("%q", out.String())
	}
	if n, _ := (&linePrefixer{}).Write([]byte("x")); n != 1 {
		t.Error("a prefixer with no writer")
	}
}

// capturedIn is every file under home, outside the installed plugin's own
// directories (which hold the scripted program's bytes), that holds text.
func capturedIn(t *testing.T, home string, texts ...string) []string {
	t.Helper()
	var found []string
	files := 0
	err := filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "plugins" {
			return filepath.SkipDir
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		files++
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, text := range texts {
			if strings.Contains(string(raw), text) {
				found = append(found, path+" holds "+text)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 3 {
		t.Fatalf("read only %d files under %s", files, home)
	}
	return found
}

// 🔴 #3254 requirements 15 and 16: a step's output and the sign-in's go to
// the person's terminal and nowhere else — no file in the companion's home,
// the record included, holds a line of either.
func TestStepAndSignInOutputReachOnlyTheTerminal(t *testing.T) {
	r := newPluginRig(t)
	terminal, read := pipeTerminal(t)
	r.opts.SignInTerminal = terminal
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	if !strings.Contains(r.out.String(), "step stderr line") || !strings.Contains(read(), "step stdout: token=") {
		t.Fatalf("the output never reached a terminal:\n%s", r.out)
	}
	lines, out, _ := doctorLines(t, r, true)
	if !strings.Contains(out, "step stderr line") {
		t.Fatalf("the doctor step's output never reached the terminal: %v", lines)
	}
	if found := capturedIn(t, r.home, "step stderr line", "step stdout: token="); len(found) > 0 {
		t.Errorf("step output was captured: %v", found)
	}
}
