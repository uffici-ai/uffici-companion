//go:build unix

package pluginrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/procgroup"
	"github.com/uffici-ai/uffici-companion/internal/setup"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

// scriptedPath is the scripted program that stands in for the plugin.
var scriptedPath string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "uffici-scripted-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	scriptedPath = filepath.Join(dir, "scripted")
	build := exec.Command("go", "build", "-o", scriptedPath, "../testdata/scripted")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "building the scripted program: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// rig is one companion home with a version 2 plugin installed in it.
type rig struct {
	t        *testing.T
	home     string
	data     string
	instance string
	root     string
	tempBase string
	env      map[string]string
	lines    *lineLog
	logs     *syncBuffer
}

// syncBuffer is a log buffer the supervisor writes while the test reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type lineLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *lineLog) add(stream, line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, stream+": "+line)
}

func (l *lineLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.lines)
}

func newRig(t *testing.T) *rig {
	t.Helper()
	home := t.TempDir()
	tempBase, err := os.MkdirTemp("/tmp", "pr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tempBase) })
	r := &rig{
		t: t, home: home, data: filepath.Join(home, "data"), instance: filepath.Join(home, "instance"),
		root: filepath.Join(home, "plugins", "uffici-for-kit-example"), tempBase: tempBase,
		env: map[string]string{}, lines: &lineLog{}, logs: &syncBuffer{},
	}
	for _, dir := range []string{r.data, r.instance, r.root} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

// install writes one version's directory: its manifest, its program and its
// script.
func (r *rig) install(version string, behave map[string]any, requires []any) string {
	r.t.Helper()
	dir := filepath.Join(r.root, version)
	manifest := map[string]any{
		"manifestVersion": 2, "harness": "example", "name": "uffici-for-kit", "version": version,
		"requires": requires, "install": []any{}, "notice": "NOTICE.txt", "instanceHome": "instances/kit",
		"run": map[string]any{"command": []any{"${pluginDir}/bin/plugin", "plugin"}, "env": map[string]any{}, "passEnv": []any{"LANG"}},
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		r.t.Fatal(err)
	}
	behaveRaw, err := json.Marshal(behave)
	if err != nil {
		r.t.Fatal(err)
	}
	program, err := os.ReadFile(scriptedPath)
	if err != nil {
		r.t.Fatal(err)
	}
	for path, body := range map[string][]byte{
		setup.ManifestFile: raw, "behave.json": behaveRaw, "NOTICE.txt": []byte("notice\n"), "bin/plugin": program,
	} {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(full, body, 0o700); err != nil {
			r.t.Fatal(err)
		}
	}
	return dir
}

// record writes the record naming version as installed, changed by edit.
func (r *rig) record(version string, edit func(*setup.Record)) {
	r.t.Helper()
	path := filepath.Join(r.root, version)
	record := setup.Record{
		ManifestVersion: 2, Harness: "example", Plugin: "kit", PluginVersion: version,
		PluginSource: setup.PluginSourceRelease, PluginPath: path, DataDir: r.data, InstanceHome: r.instance,
		RunStep:     &setup.PluginStep{Command: []string{filepath.Join(path, "bin", "plugin"), "plugin"}, Env: map[string]string{"KIT_MODE": "companion"}},
		PluginFacts: &setup.PluginFacts{DenyRoots: []string{}},
	}
	if edit != nil {
		edit(&record)
	}
	if err := setup.WriteRecord(r.home, record); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) options() Options {
	return Options{
		Home: r.home, Env: func(name string) string { return r.env[name] }, GOOS: "linux", UID: os.Getuid(),
		WireSocket: "/run/wire.sock", WireTokenFile: filepath.Join(r.home, "wire-token"),
		Logger: slog.New(slog.NewJSONHandler(r.logs, nil)), Line: r.lines.add,
		InitialBackoff: 20 * time.Millisecond, MaxBackoff: 40 * time.Millisecond, StopGrace: 2 * time.Second,
		HelloWait: 300 * time.Millisecond, TempBase: r.tempBase,
	}
}

func (r *rig) start(o Options) *Supervisor {
	r.t.Helper()
	s, err := Start(context.Background(), o)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(s.Stop)
	return s
}

func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(testwait.Eventually)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func lineCount(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), "\n")
}

func pidIn(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.Fields(string(raw))[0])
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestPluginRunsInTheRunStepsEnvironmentOnly(t *testing.T) {
	t.Setenv("UFFICI_TEST_LEAK", "the companion's own environment")
	r := newRig(t)
	envFile := filepath.Join(r.data, "run.env")
	r.install("1.0.0", map[string]any{"envFile": envFile, "stderr": []string{"plugin stderr line"}}, []any{})
	r.record("1.0.0", nil)
	r.env["LANG"], r.env["SECRET_TOKEN"] = "en_US.UTF-8", "not-for-the-plugin"
	s := r.start(r.options())
	eventually(t, "the plugin's environment", func() bool { return lineCount(envFile) > 0 })
	raw, _ := os.ReadFile(envFile)
	var names []string
	values := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		name, value, _ := strings.Cut(line, "=")
		names = append(names, name)
		values[name] = value
	}
	want := []string{"HOME", "KIT_MODE", "LANG", "PATH", setup.EnvInstanceHome, setup.EnvPluginData, setup.EnvSocketDir, setup.EnvWireSocket, setup.EnvWireTokenFile}
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Errorf("the plugin saw %v, want exactly %v", names, want)
	}
	if values[setup.EnvWireSocket] != "/run/wire.sock" || values[setup.EnvPluginData] != r.data || values["HOME"] != filepath.Join(r.data, "home") {
		t.Errorf("the plugin's values: %v", values)
	}
	socketDir := values[setup.EnvSocketDir]
	if info, err := os.Stat(socketDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the socket directory %s: %v %v", socketDir, info, err)
	}
	eventually(t, "the plugin's standard error", func() bool { return slices.Contains(r.lines.all(), "stderr: plugin stderr line") })
	if st := s.State(); st.State != StateRunning || st.PluginVersion != "1.0.0" {
		t.Errorf("state %+v", st)
	}
	if read, ok := ReadState(r.home); !ok || read.State != StateRunning {
		t.Errorf("the state file reads %+v %v", read, ok)
	}
	if !exists(filepath.Join(r.data, PidFile)) {
		t.Error("no pid file while the plugin runs")
	}
	s.Stop()
	if exists(filepath.Join(r.data, PidFile)) || exists(socketDir) {
		t.Error("the pid file or the socket directory outlived the stop")
	}
	if read, _ := ReadState(r.home); read.State != StateStopped {
		t.Errorf("after the stop the state is %+v", read)
	}
}

func TestPluginIsRestartedWithABackoffAfterItExits(t *testing.T) {
	r := newRig(t)
	starts := filepath.Join(r.data, "starts")
	r.install("1.0.0", map[string]any{"startsFile": starts, "exitAfterMs": 20, "exitCode": 3}, []any{})
	r.record("1.0.0", nil)
	s := r.start(r.options())
	eventually(t, "three starts", func() bool { return lineCount(starts) >= 3 })
	eventually(t, "the exit recorded", func() bool {
		st := s.State()
		return st.Restarts >= 2 && st.LastExitCode != nil && *st.LastExitCode == 3
	})
	if !strings.Contains(r.logs.String(), `"event":"plugin.exited"`) {
		t.Errorf("no exit line: %s", r.logs.String())
	}
}

func TestStopEndsThePluginsWholeGroup(t *testing.T) {
	r := newRig(t)
	grandchild := filepath.Join(r.data, "grandchild")
	r.install("1.0.0", map[string]any{"grandchild": grandchild}, []any{})
	r.record("1.0.0", nil)
	s := r.start(r.options())
	eventually(t, "the grandchild", func() bool { return lineCountOrBytes(grandchild) })
	pid := pidIn(t, grandchild)
	s.Stop()
	eventually(t, "the grandchild gone", func() bool { return !alive(pid) })
}

func lineCountOrBytes(path string) bool {
	raw, err := os.ReadFile(path)
	return err == nil && len(raw) > 0
}

func TestWhatAnExitedPluginLeftInItsGroupIsStopped(t *testing.T) {
	r := newRig(t)
	grandchild := filepath.Join(r.data, "grandchild")
	r.install("1.0.0", map[string]any{"grandchild": grandchild, "exitAfterMs": 200, "exitCode": 1}, []any{})
	r.record("1.0.0", nil)
	o := r.options()
	o.InitialBackoff = time.Hour
	s := r.start(o)
	eventually(t, "the grandchild", func() bool { return lineCountOrBytes(grandchild) })
	pid := pidIn(t, grandchild)
	eventually(t, "the restart wait", func() bool { return s.State().State == StateRestarting })
	eventually(t, "the grandchild gone", func() bool { return !alive(pid) })
}

// startOld starts a group the way a previous companion would have, and writes
// its pid file.
func startOld(t *testing.T, dataDir string, startTime func(int) string) int {
	t.Helper()
	pids := filepath.Join(t.TempDir(), "pids")
	cmd := exec.Command(scriptedPath, "sleepgroup", pids)
	procgroup.Prepare(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() { _ = procgroup.Kill(cmd.Process.Pid) })
	eventually(t, "the old group", func() bool { return lineCountOrBytes(pids) })
	raw, _ := json.Marshal(pidRecord{PGID: cmd.Process.Pid, StartTime: startTime(cmd.Process.Pid)})
	if err := os.WriteFile(filepath.Join(dataDir, PidFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func TestAPluginAPreviousCompanionLeftRunningIsStoppedFirst(t *testing.T) {
	r := newRig(t)
	r.install("1.0.0", map[string]any{}, []any{})
	r.record("1.0.0", nil)
	old := startOld(t, r.data, func(pid int) string { started, _ := procgroup.StartTime(pid); return started })
	r.start(r.options())
	eventually(t, "the old plugin gone", func() bool { return !procgroup.Alive(old) })
}

func TestAPidFileNamingAnotherProcessStopsNothing(t *testing.T) {
	r := newRig(t)
	r.install("1.0.0", map[string]any{}, []any{})
	r.record("1.0.0", nil)
	other := startOld(t, r.data, func(int) string { return "another start" })
	s := r.start(r.options())
	eventually(t, "the plugin running", func() bool { return s.State().State == StateRunning })
	if !procgroup.Alive(other) {
		t.Error("a process the pid file merely named was stopped")
	}
}

func TestAnUpgradeThatNeverSaysHelloIsRolledBack(t *testing.T) {
	for name, behave := range map[string]map[string]any{
		"it runs silent": {},
		"it crash-loops": {"exitAfterMs": 10, "exitCode": 2},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			v1Starts := filepath.Join(r.data, "v1.starts")
			r.install("1.0.0", map[string]any{"startsFile": v1Starts}, []any{})
			r.install("2.0.0", behave, []any{})
			r.record("2.0.0", func(rec *setup.Record) {
				rec.PreviousPluginPath, rec.PreviousPluginVersion, rec.PendingUpgrade = filepath.Join(r.root, "1.0.0"), "1.0.0", true
			})
			s := r.start(r.options())
			eventually(t, "the previous version running", func() bool { return lineCount(v1Starts) > 0 })
			record, err := setup.ReadRecord(r.home)
			if err != nil {
				t.Fatal(err)
			}
			if record.PluginVersion != "1.0.0" || record.RolledBackPluginVersion != "2.0.0" || record.PendingUpgrade || record.PreviousPluginPath != "" {
				t.Errorf("the record after the rollback: %+v", record)
			}
			eventually(t, "the state", func() bool { st := s.State(); return st.RolledBackFrom == "2.0.0" && st.PluginVersion == "1.0.0" })
			if !strings.Contains(r.logs.String(), `"event":"plugin.rolled_back"`) {
				t.Errorf("no rollback line: %s", r.logs.String())
			}
		})
	}
}

func TestARollbackToAVersionThatCannotRunStartsNothing(t *testing.T) {
	r := newRig(t)
	r.install("1.0.0", map[string]any{}, []any{map[string]any{"tool": "kit", "minVersion": "1.0", "versionArgv": []any{"--version"}}})
	r.install("2.0.0", map[string]any{}, []any{})
	r.record("2.0.0", func(rec *setup.Record) {
		rec.PreviousPluginPath, rec.PreviousPluginVersion, rec.PendingUpgrade = filepath.Join(r.root, "1.0.0"), "1.0.0", true
	})
	s := r.start(r.options())
	eventually(t, "the supervisor done", func() bool {
		select {
		case <-s.done:
			return true
		default:
			return false
		}
	})
	if st, _ := ReadState(r.home); st.State != StateNotStarted || st.RolledBackFrom != "2.0.0" {
		t.Errorf("state %+v", st)
	}
}

func TestAFailedRollbackKeepsTheUpgradeRunning(t *testing.T) {
	r := newRig(t)
	r.install("2.0.0", map[string]any{}, []any{})
	r.record("2.0.0", func(rec *setup.Record) {
		rec.PreviousPluginPath, rec.PreviousPluginVersion, rec.PendingUpgrade = filepath.Join(r.root, "1.0.0"), "1.0.0", true
	})
	s := r.start(r.options())
	eventually(t, "the rollback attempt", func() bool { return strings.Contains(r.logs.String(), `"event":"plugin.rollback_failed"`) })
	eventually(t, "running again", func() bool { return s.State().State == StateRunning })
}

func TestTheFirstHelloConfirmsAnUpgradeAndPrunesOldVersions(t *testing.T) {
	r := newRig(t)
	r.install("0.9.0", map[string]any{}, []any{})
	r.install("1.0.0", map[string]any{}, []any{})
	r.install("2.0.0", map[string]any{}, []any{})
	partial := filepath.Join(r.root, ".partial")
	if err := os.MkdirAll(partial, 0o700); err != nil {
		t.Fatal(err)
	}
	r.record("2.0.0", func(rec *setup.Record) {
		rec.PreviousPluginPath, rec.PreviousPluginVersion, rec.PendingUpgrade = filepath.Join(r.root, "1.0.0"), "1.0.0", true
	})
	o := r.options()
	o.HelloWait = time.Hour
	s := r.start(o)
	eventually(t, "the plugin running", func() bool { return s.State().State == StateRunning })
	said := time.Now()
	s.Hello()
	// The record is written before the prune runs (#3610): wait for both, never the record alone.
	eventually(t, "the upgrade confirmed and the old version pruned", func() bool {
		record, err := setup.ReadRecord(r.home)
		return err == nil && !record.PendingUpgrade && !exists(filepath.Join(r.root, "0.9.0"))
	})
	// The instant of the hello, which the upgrade's ready wait counts from (#3531 review).
	if record, _ := setup.ReadRecord(r.home); record.PluginHelloAt.Before(said) || record.PluginHelloAt.After(time.Now()) {
		t.Errorf("pluginHelloAt %v, want the hello's instant (after %v)", record.PluginHelloAt, said)
	}
	if !exists(filepath.Join(r.root, "1.0.0")) || !exists(filepath.Join(r.root, "2.0.0")) || !exists(partial) {
		t.Error("the prune kept or removed the wrong directories")
	}
	s.Hello() // a later hello changes nothing
	// Stopped, the supervisor's loop — and the prune inside it — has certainly
	// finished: an over-prune still running at the check above cannot race past this.
	s.Stop()
	if !exists(filepath.Join(r.root, "1.0.0")) || !exists(filepath.Join(r.root, "2.0.0")) || !exists(partial) {
		t.Error("once the supervisor stopped, the prune had removed a directory it must keep")
	}
}

func TestRefusalsStartNoPlugin(t *testing.T) {
	t.Run("no record", func(t *testing.T) {
		r := newRig(t)
		writeState(r.home, State{State: StateRunning})
		s, err := Start(context.Background(), r.options())
		if s != nil || err != nil {
			t.Fatalf("started %v %v", s, err)
		}
		if _, ok := ReadState(r.home); ok {
			t.Error("a stale state outlived a record with no plugin")
		}
		s.Hello()
		s.Stop()
	})
	cases := map[string]struct {
		edit   func(*setup.Record)
		reason string
	}{
		"a local folder on a release build": {func(rec *setup.Record) { rec.PluginSource = setup.PluginSourceDir }, setup.RefusedDirSource},
		"no manifest":                       {func(rec *setup.Record) { rec.PluginPath = filepath.Join(rec.PluginPath, "gone") }, setup.RefusedManifest},
		"a tool that is gone": {func(rec *setup.Record) {
			rec.PluginPath = strings.Replace(rec.PluginPath, "1.0.0", "3.0.0", 1)
		}, setup.RefusedTools},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.install("1.0.0", map[string]any{}, []any{})
			r.install("3.0.0", map[string]any{}, []any{map[string]any{"tool": "kit", "minVersion": "1.0", "versionArgv": []any{"--version"}}})
			r.record("1.0.0", c.edit)
			s, err := Start(context.Background(), r.options())
			if s != nil || err != nil {
				t.Fatalf("started %v %v", s, err)
			}
			if st, _ := ReadState(r.home); st.State != StateNotStarted || st.Reason != c.reason {
				t.Errorf("state %+v, want reason %s", st, c.reason)
			}
			if !strings.Contains(r.logs.String(), `"event":"plugin.not_started"`) {
				t.Errorf("no warn line: %s", r.logs.String())
			}
		})
	}
	t.Run("a token supplied from outside", func(t *testing.T) {
		r := newRig(t)
		r.install("1.0.0", map[string]any{}, []any{})
		r.record("1.0.0", nil)
		o := r.options()
		o.WireTokenFile = ""
		s, err := Start(context.Background(), o)
		if s != nil || err != nil {
			t.Fatalf("started %v %v", s, err)
		}
		if st, _ := ReadState(r.home); st.State != StateNotStarted || st.Reason != ReasonTokenSupplied {
			t.Errorf("state %+v", st)
		}
	})
	t.Run("no socket directory", func(t *testing.T) {
		r := newRig(t)
		r.install("1.0.0", map[string]any{}, []any{})
		r.record("1.0.0", nil)
		o := r.options()
		o.TempBase = filepath.Join(r.tempBase, strings.Repeat("x", 80))
		if _, err := Start(context.Background(), o); err == nil {
			t.Fatal("started without a socket directory")
		}
		if st, _ := ReadState(r.home); st.State != StateNotStarted || st.Reason != "socket_dir" {
			t.Errorf("state %+v", st)
		}
	})
}

func TestTheCallersContextStopsThePlugin(t *testing.T) {
	r := newRig(t)
	r.install("1.0.0", map[string]any{}, []any{})
	r.record("1.0.0", nil)
	ctx, cancel := context.WithCancel(context.Background())
	s, err := Start(ctx, r.options())
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "running", func() bool { return s.State().State == StateRunning })
	cancel()
	<-s.done
	if s.State().State != StateStopped {
		t.Errorf("state %+v", s.State())
	}
}

func TestAPluginThatCannotStartIsRetried(t *testing.T) {
	r := newRig(t)
	dir := r.install("1.0.0", map[string]any{}, []any{})
	r.record("1.0.0", nil)
	if err := os.Remove(filepath.Join(dir, "bin", "plugin")); err != nil {
		t.Fatal(err)
	}
	r.start(r.options())
	eventually(t, "the start failure", func() bool { return strings.Contains(r.logs.String(), `"errorName":"not_found"`) })
}

func TestSocketDir(t *testing.T) {
	short, err := os.MkdirTemp("/tmp", "x")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	uid := os.Getuid()
	home := t.TempDir()
	env := func(value string) func(string) string {
		return func(name string) string {
			if name == "XDG_RUNTIME_DIR" {
				return value
			}
			return ""
		}
	}
	runtimeDir := filepath.Join(short, "run")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := SocketDir(home, env(runtimeDir), uid, short)
	if err != nil || filepath.Dir(dir) != filepath.Join(runtimeDir, "uffici") {
		t.Errorf("with a runtime directory: %s %v", dir, err)
	}
	again, _ := SocketDir(home, env(runtimeDir), uid, short)
	if again != dir {
		t.Errorf("the same home moved from %s to %s", dir, again)
	}
	for name, value := range map[string]string{"relative": "run", "too long": "/" + strings.Repeat("r", 60), "unset": ""} {
		dir, err := SocketDir(home, env(value), uid, short)
		if err != nil || filepath.Dir(dir) != filepath.Join(short, "uffici-"+strconv.Itoa(uid)) {
			t.Errorf("%s runtime directory: %s %v", name, dir, err)
		}
	}
	if _, err := SocketDir(home, nil, uid+1, short); err == nil || !strings.Contains(err.Error(), "not this user's") {
		t.Errorf("another user's directory: %v", err)
	}
	linked := filepath.Join(short, "linked")
	if err := os.Mkdir(linked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(short, "run"), filepath.Join(linked, "uffici-"+strconv.Itoa(uid))); err != nil {
		t.Fatal(err)
	}
	if _, err := SocketDir(home, nil, uid, linked); err == nil || !strings.Contains(err.Error(), "link") {
		t.Errorf("a linked parent: %v", err)
	}
	if _, err := SocketDir(home, nil, uid, filepath.Join(short, strings.Repeat("l", 60))); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Errorf("a long base: %v", err)
	}
	file := filepath.Join(short, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SocketDir(home, nil, uid, file); err == nil {
		t.Error("a base that is a file")
	}
	if loose := filepath.Join(short, "uffici-"+strconv.Itoa(uid)); true {
		if err := os.Chmod(loose, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := SocketDir(home, nil, uid, short); err != nil {
			t.Fatal(err)
		}
		if info, _ := os.Stat(loose); info.Mode().Perm() != 0o700 {
			t.Errorf("the parent stayed %v", info.Mode().Perm())
		}
	}
}

func TestOutputBeyondTheLineLimitIsDroppedAndCounted(t *testing.T) {
	var logs bytes.Buffer
	limit := newLineLimit(slog.New(slog.NewJSONHandler(&logs, nil)))
	kept := 0
	for range LinesPerMinute + 5 {
		if limit.admit() {
			kept++
		}
	}
	if kept != LinesPerMinute {
		t.Errorf("kept %d lines", kept)
	}
	limit.window = limit.window.Add(-time.Minute)
	if !limit.admit() || !strings.Contains(logs.String(), `"event":"plugin.output_dropped"`) || !strings.Contains(logs.String(), `"count":5`) {
		t.Errorf("a new window: %s", logs.String())
	}
}

func TestReadStateAndErrName(t *testing.T) {
	home := t.TempDir()
	if _, ok := ReadState(home); ok {
		t.Error("an absent state read")
	}
	writeState(home, State{State: StateRunning})
	if err := os.WriteFile(filepath.Join(home, "state", StateFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := ReadState(home); ok {
		t.Error("a corrupt state read")
	}
	_, execErr := exec.LookPath("no-such-program-anywhere")
	for err, want := range map[error]string{
		execErr: "exec", os.ErrNotExist: "not_found", os.ErrPermission: "permission", errors.New("x"): "*errors.errorString",
	} {
		if got := errName(err); got != want {
			t.Errorf("errName(%v) = %s, want %s", err, got, want)
		}
	}
}
