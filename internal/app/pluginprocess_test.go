package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/memory"
	"github.com/uffici-ai/uffici-companion/internal/logship"
	"github.com/uffici-ai/uffici-companion/internal/pluginrun"
	"github.com/uffici-ai/uffici-companion/internal/registry"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

// 🔴 #3254 requirement 27: the plugin process's own output enters the ring
// redacted, as source `plugin` with its stream — never the raw text.
func TestThePluginProcessesOutputIsRedactedIntoTheRing(t *testing.T) {
	const token = "wire-token-0123456789abcdef"
	config := Config{LogShipping: true, HarnessLogLevel: "warn"}
	logging := newLogging(config, &bytes.Buffer{}, token)
	logging.pluginLine("stdout", "before the shipper is known")
	if logging.ring.Len() != 0 {
		t.Fatal("a line was kept with no shipper")
	}
	host := memory.New()
	host.SetShipping(true, "warn")
	shipper := newShipper(config, host, logging, nil)
	logging.shipper.Store(shipper)
	logging.pluginLine("stdout", "connected with "+token)
	logging.pluginLine("stderr", "token=ghp_0123456789abcdefghijklmnopqrstuvwxyz failed") // a fake, credential-shaped line — secret-scan: allow gitleaks:allow
	entries := logging.ring.Drain(10, 1<<20)
	if len(entries) != 2 {
		t.Fatalf("kept %d entries", len(entries))
	}
	for i, want := range []struct{ level, stream string }{{"info", "stdout"}, {"warn", "stderr"}} {
		e := entries[i]
		if e.Source != logship.SourcePlugin || e.Level != want.level || e.Logger != "process" || e.Attrs != `{"stream":"`+want.stream+`"}` || e.Redactions == 0 {
			t.Errorf("entry %d: %+v", i, e)
		}
		if strings.Contains(e.Message, token) || strings.Contains(e.Message, "ghp_") {
			t.Errorf("entry %d carries a secret: %q", i, e.Message)
		}
	}
	host.SetShipping(false, "warn")
	shipper.Tick(context.Background())
	logging.pluginLine("stdout", "after the switch-off")
	if logging.ring.Len() != 0 {
		t.Error("a line was kept after shipping was switched off")
	}
}

func TestStepsBeforeTheFirstRingRunInOrderAndRetry(t *testing.T) {
	var calls []string
	failures := 2
	steps := []beforeRingStep{
		{name: "first", run: func(context.Context) error {
			calls = append(calls, "first")
			if failures > 0 {
				failures--
				return errors.New("not yet")
			}
			return nil
		}, retry: time.Millisecond},
		{name: "second", run: func(context.Context) error { calls = append(calls, "second"); return nil }},
	}
	var logs bytes.Buffer
	if err := runBeforeRings(context.Background(), steps, slog.New(slog.NewJSONHandler(&logs, nil))); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, ",") != "first,first,first,second" {
		t.Errorf("calls %v", calls)
	}
	if strings.Count(logs.String(), `"event":"rings.before_failed"`) != 2 {
		t.Errorf("logs %s", logs.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	never := []beforeRingStep{{name: "never", run: func(context.Context) error { return errors.New("no") }}}
	if err := runBeforeRings(ctx, never, slog.New(slog.DiscardHandler)); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled run returned %v", err)
	}
	// A step that asks for no retry of its own waits for the next connect ticket.
	if err := runBeforeRings(context.Background(), never, slog.New(slog.DiscardHandler)); !errors.Is(err, errBeforeRingsFailed) {
		t.Errorf("a failed step with no retry returned %v", err)
	}
	retrying := []beforeRingStep{{name: "retrying", run: func(context.Context) error { return errors.New("no") }, retry: time.Hour}}
	if err := runBeforeRings(ctx, retrying, slog.New(slog.DiscardHandler)); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled retry returned %v", err)
	}
	if len(beforeRings) != 0 {
		t.Error("this issue registers no step before the first ring")
	}
}

func TestThePluginLogWritesOnlyPluginEntries(t *testing.T) {
	if log, err := openPluginLog(""); log != nil || err != nil {
		t.Fatalf("no path opened %v %v", log, err)
	}
	var none *pluginLog
	none.Write(logship.Entry{Source: logship.SourcePlugin})
	if none.Close() != nil {
		t.Error("closing no log failed")
	}
	path := filepath.Join(t.TempDir(), "plugin.jsonl")
	if err := os.WriteFile(path, []byte("stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	log, err := openPluginLog(path)
	if err != nil {
		t.Fatal(err)
	}
	log.Write(logship.Entry{TS: "t1", Source: logship.SourcePlugin, Level: "info", Logger: "p", Message: "one", Attrs: `{"a":1}`})
	log.Write(logship.Entry{TS: "t2", Source: logship.SourceHarness, Level: "warn", Message: "harness"})
	log.Write(logship.Entry{TS: "t3", Source: logship.SourcePlugin, Level: "warn", Message: "two"})
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	log.Write(logship.Entry{TS: "t4", Source: logship.SourcePlugin, Message: "after"})
	if err := log.Close(); err != nil {
		t.Error("a second close failed")
	}
	raw, _ := os.ReadFile(path)
	want := `{"ts":"t1","source":"plugin","level":"info","logger":"p","message":"one","attrs":{"a":1}}` + "\n" +
		`{"ts":"t3","source":"plugin","level":"warn","message":"two"}` + "\n"
	if string(raw) != want {
		t.Errorf("the log reads %q", raw)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode().Perm())
	}
	if _, err := openPluginLog(filepath.Join(t.TempDir(), "missing", "x")); err == nil {
		t.Error("opened a log in a missing directory")
	}
	broken := &pluginLog{file: os.NewFile(^uintptr(0), "broken")}
	broken.Write(logship.Entry{Source: logship.SourcePlugin, Message: "x"})
	if err := broken.Close(); !errors.Is(err, errPluginLog) {
		t.Errorf("a failed write closed with %v", err)
	}
}

func TestThePluginLogFlagNeedsAFixture(t *testing.T) {
	_, err := LoadConfig(env(map[string]string{"UFFICI_HOME": shortHome(t)}), Config{FixturePluginLog: "/tmp/x.jsonl"})
	if err == nil || !strings.Contains(err.Error(), "--fixture-plugin-log is valid only with --fixture") {
		t.Errorf("without a fixture: %v", err)
	}
}

// 🔴 #3254 requirement 44: an --once run with --fixture-plugin-log leaves every
// plugin line the plugin pushed, redacted, and nothing else.
func TestAFixtureRunWritesThePluginsPushedLines(t *testing.T) {
	runFixturePush(t, func(*Config) {})
}

// A call still running when the drain's bound passes fails the run (#3468):
// the plugin log may have closed under it, so the run cannot vouch for it.
func TestAFixtureRunWhoseDrainTimesOutFails(t *testing.T) {
	saved := callDrainTimeout
	callDrainTimeout = 100 * time.Millisecond
	t.Cleanup(func() { callDrainTimeout = saved })
	scriptDone := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	code := runFixturePushCode(t, func(config *Config) {
		config.afterScript = func() { close(scriptDone) }
		config.beforeLogsPush = func() { <-release }
	})
	if code != ExitMiss {
		t.Fatalf("a drain past its bound exited %d, want %d", code, ExitMiss)
	}
	<-scriptDone
}

// A push the plugin sent BEFORE the post that finished the script is written
// even when its handler runs after the script ended (#3468): the handler is
// held until the script has returned, the interleaving CI met, and the run's
// end must wait for it rather than close the plugin log under it.
func TestAFixtureRunWaitsForAPushTheScriptOutran(t *testing.T) {
	scriptDone := make(chan struct{})
	held := make(chan struct{}, 1)
	runFixturePush(t, func(config *Config) {
		config.afterScript = func() { close(scriptDone) }
		config.beforeLogsPush = func() {
			held <- struct{}{}
			select {
			case <-scriptDone:
			case <-time.After(testwait.Eventually):
			}
		}
	})
	select {
	case <-held:
	default:
		t.Fatal("the push handler never ran, so nothing was held")
	}
}

// runFixturePush runs a fixture to the end with one plugin `logs.push` sent
// before the plugin answers anything, and checks the plugin log holds its line.
func runFixturePush(t *testing.T, tweak func(*Config)) {
	t.Helper()
	if code := runFixturePushCode(t, tweak); code != ExitOK {
		t.Fatalf("exited %d", code)
	}
}

// runFixturePushCode is runFixturePush's run: it returns the exit code, and
// checks the plugin log only when the run exited ExitOK.
func runFixturePushCode(t *testing.T, tweak func(*Config)) int {
	t.Helper()
	home := shortHome(t)
	token, err := EnsureToken(home, "")
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(home, SocketFile)
	logPath := filepath.Join(t.TempDir(), "plugin.jsonl")
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Eventually)
	defer cancel()
	logSink := &syncBuffer{}
	done := make(chan int, 1)
	config := Config{
		Home: home, FixturePath: fixturePath(t), Once: true, FixturePluginLog: logPath,
		Transport: contracts.TransportSocket, SocketPath: socket,
		AgentsHost: registry.KindFixture, Version: "test", LogShipping: true, HarnessLogLevel: "warn",
	}
	tweak(&config)
	go func() {
		code, _ := Run(ctx, config, logSink)
		done <- code
	}()
	plugin := dialPlugin(t, socket, token)
	plugin.send(t, map[string]any{"v": 1, "type": "call", "callId": "logs-1", "op": "logs.push", "deadlineMs": 10000,
		"payload": map[string]any{"entries": []any{
			map[string]any{"ts": "2026-12-05T10:00:00Z", "source": "plugin", "level": "info", "logger": "kit", "message": "said " + token},
			map[string]any{"ts": "2026-12-05T10:00:01Z", "source": "harness", "level": "error", "logger": "h", "message": "harness line"},
		}}})
	pluginCtx, stop := context.WithCancel(ctx)
	defer stop()
	go plugin.answer(pluginCtx, t)
	select {
	case code := <-done:
		if code != ExitOK {
			t.Logf("exited %d\n%s", code, logSink.misses())
			return code
		}
	case <-ctx.Done():
		t.Fatal("the run never finished")
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("the plugin log holds %d lines: %s", len(lines), raw)
	}
	var entry map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &entry); err != nil {
		t.Fatal(err)
	}
	if entry["source"] != "plugin" || entry["logger"] != "kit" || strings.Contains(lines[0], token) || !strings.Contains(entry["message"].(string), "said ") {
		t.Errorf("the plugin log's line: %s", lines[0])
	}
	return ExitOK
}

func TestTheDoctorDescribesThePluginProcess(t *testing.T) {
	three := 3
	for state, want := range map[string]pluginrun.State{
		"running 1.0.0": {State: pluginrun.StateRunning, PluginVersion: "1.0.0"},
		"restarting — it last exited with code 3, restarted 2 times": {State: pluginrun.StateRestarting, LastExitCode: &three, Restarts: 2},
		"restarting": {State: pluginrun.StateRestarting},
		"not started (tools), rolled back from 2.0.0": {State: pluginrun.StateNotStarted, Reason: "tools", RolledBackFrom: "2.0.0"},
		"stopped": {State: pluginrun.StateStopped},
	} {
		if got := describeProcess(want); got != state {
			t.Errorf("%+v → %q, want %q", want, got, state)
		}
	}
	home := shortHome(t)
	var lines []string
	say := func(label, value string) { lines = append(lines, label+": "+value) }
	if !reportPluginProcess(context.Background(), Config{Home: home, Env: env(nil)}, &bytes.Buffer{}, say) || len(lines) != 0 {
		t.Errorf("a home with no plugin: %v", lines)
	}
	raw, _ := json.Marshal(pluginrun.State{State: pluginrun.StateNotStarted, Reason: "dir_source"})
	if err := os.MkdirAll(filepath.Join(home, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "state", pluginrun.StateFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if reportPluginProcess(context.Background(), Config{Home: home}, &bytes.Buffer{}, say) || len(lines) != 1 || lines[0] != "process: not started (dir_source)" {
		t.Errorf("a plugin not started: %v", lines)
	}
	var out bytes.Buffer
	code := DoctorWith(context.Background(), Config{Home: home, GatewayURL: "https://agents.example"}, &out, DoctorOptions{})
	if code == ExitOK || !strings.Contains(out.String(), "process      not started (dir_source)") {
		t.Errorf("the doctor exited %d:\n%s", code, out.String())
	}
}

// #3254: a token supplied from outside is on no disk, so a plugin process is
// handed no file path that names nothing.
func TestAPluginIsHandedATokenFileOnlyWhenTheTokenIsOnDisk(t *testing.T) {
	if got := wireTokenFile(Config{Home: "/h"}); got != filepath.Join("/h", TokenFile) {
		t.Errorf("minted token: %q", got)
	}
	if got := wireTokenFile(Config{Home: "/h", Token: strings.Repeat("t", 40)}); got != "" {
		t.Errorf("a supplied token named a file: %q", got)
	}
}
