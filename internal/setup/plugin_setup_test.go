//go:build unix

package setup

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

func TestPluginSetupFromAFolderInstallsRecordsAndThenStartsTheService(t *testing.T) {
	r := newPluginRig(t)
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	h := r.homes()
	versionDir := h.Version(DevPluginVersion)
	for _, dir := range []string{versionDir, h.DataDir, filepath.Join(h.DataDir, "home"), h.InstanceHome} {
		info, err := os.Stat(dir)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, mode %v — want a 0700 directory", dir, err, info)
		}
	}
	if _, err := os.Stat(filepath.Join(h.DataDir, "install.env")); err != nil {
		t.Errorf("the install step did not run: %v", err)
	}
	record := r.record()
	switch {
	case !record.IsPluginProcess(), record.Plugin != "kit", record.Harness != "example":
		t.Errorf("record names %d %q %q", record.ManifestVersion, record.Plugin, record.Harness)
	case record.PluginSource != PluginSourceDir, record.PluginPath != versionDir, record.PluginVersion != "1.0.0":
		t.Errorf("record's plugin is %q %q %q", record.PluginSource, record.PluginPath, record.PluginVersion)
	case len(record.Requires) != 1 || record.Requires[0].Path != filepath.Join(r.toolDir, "kit") || record.Requires[0].Version != "2.3.1":
		t.Errorf("record's requires are %+v", record.Requires)
	case record.RunStep == nil || record.RunStep.Command[0] != filepath.Join(versionDir, "bin", "plugin"):
		t.Errorf("record's run step is %+v", record.RunStep)
	case record.RunStep.Env["KIT_MODE"] != "companion "+h.InstanceHome:
		t.Errorf("record's run env is %v", record.RunStep.Env)
	case !slices.Equal(record.SignInCommandHint, []string{"kit login --home " + h.InstanceHome}):
		t.Errorf("record's sign-in hint is %v", record.SignInCommandHint)
	case record.PluginFacts == nil || !record.ConfinesCommands || !slices.Equal(record.DenyRoots, []string{"~/.kit"}):
		t.Errorf("record's plugin facts are %+v", record.PluginFacts)
	case record.NoticeConfirmed != noticeDigest("Kit runs the example harness under your account.\n"):
		t.Errorf("record's notice digest is %q", record.NoticeConfirmed)
	}
	keys := recordKeys(t, r.home)
	for _, absent := range []string{"settings", "pluginDir", "preflight"} {
		if _, ok := keys[absent]; ok {
			t.Errorf("the record holds %q", absent)
		}
	}
	// Order (requirement 36): pairing, then the service, which finds the record.
	if len(r.events) < 2 || r.events[0] != "pair" || !strings.HasPrefix(r.events[1], "service record=true") {
		t.Errorf("events %v — want pairing, then a service call that finds the record", r.events)
	}
	if !strings.Contains(r.out.String(), "Kit runs the example harness under your account.") {
		t.Errorf("the notice was not printed:\n%s", r.out)
	}
}

func TestAVersionOneRecordWritesNoVersionTwoKeys(t *testing.T) {
	home := t.TempDir()
	if err := WriteRecord(home, Record{Harness: "example", Service: true}); err != nil {
		t.Fatal(err)
	}
	for key := range recordKeys(t, home) {
		if slices.Contains([]string{"manifestVersion", "confinesCommands", "denyRoots", "plugin", "pluginPath"}, key) {
			t.Errorf("a version 1 record holds %q", key)
		}
	}
	record, err := ReadRecord(home)
	if err != nil || record.IsPluginProcess() || record.PluginFacts != nil {
		t.Errorf("read back %+v, %v", record, err)
	}
}

func TestAVersionTwoRecordWritesEmptyDenyRoots(t *testing.T) {
	r := newPluginRig(t)
	delete(r.manifest, "denyRoots")
	delete(r.manifest, "confinesCommands")
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	keys := recordKeys(t, r.home)
	if string(keys["denyRoots"]) != "[]" || string(keys["confinesCommands"]) != "false" {
		t.Errorf("denyRoots %s, confinesCommands %s — want [] and false", keys["denyRoots"], keys["confinesCommands"])
	}
}

func TestPluginSetupRefusesBeforePairing(t *testing.T) {
	cases := map[string]struct {
		change func(r *pluginRig)
		want   string
	}{
		"a declined notice": {func(r *pluginRig) {
			r.opts.AssumeYes = false
			r.opts.Confirm = func(string) (bool, bool) { return false, true }
		}, "you declined the notice"},
		"no terminal and no --yes": {func(r *pluginRig) {
			r.opts.AssumeYes = false
			r.opts.Confirm = nil
		}, "--yes"},
		"an unanswered question": {func(r *pluginRig) {
			r.opts.AssumeYes = false
			r.opts.Confirm = func(string) (bool, bool) { return false, false }
		}, "--yes"},
		"a missing tool": {func(r *pluginRig) {
			_ = os.Remove(filepath.Join(r.toolDir, "kit"))
		}, "kit is not on your PATH — the plugin needs kit 2.0 or newer"},
		"a tool too old": {func(r *pluginRig) {
			writeFile(r.t, filepath.Join(r.toolDir, "kit.version"), "1.9.9\n")
		}, "kit is 1.9.9; the plugin needs kit 2.0 or newer"},
		"a tool in a world-writable directory": {func(r *pluginRig) {
			if err := os.Chmod(r.toolDir, 0o777); err != nil {
				r.t.Fatal(err)
			}
		}, "writable by other users"},
		"a tool writable by others": {func(r *pluginRig) {
			if err := os.Chmod(filepath.Join(r.toolDir, "kit"), 0o757); err != nil {
				r.t.Fatal(err)
			}
		}, "writable by other users"},
		"a probe that needs the person's home": {func(r *pluginRig) {
			writeFile(r.t, filepath.Join(r.toolDir, "kit.needs-rc"), "")
			writeFile(r.t, filepath.Join(r.userHome, ".toolrc"), "")
			r.env["HOME"] = r.userHome
		}, "did not answer its version check"},
		"a probe that prints no version": {func(r *pluginRig) {
			writeFile(r.t, filepath.Join(r.toolDir, "kit.version"), "unknown\n")
		}, "printed no version"},
		"a missing notices file": {func(r *pluginRig) {
			r.afterWrite = func() { _ = os.Remove(filepath.Join(r.src, NoticesFile)) }
		}, "carries no THIRD-PARTY-NOTICES.txt"},
		"an empty notices file": {func(r *pluginRig) {
			r.afterWrite = func() { writeFile(r.t, filepath.Join(r.src, NoticesFile), "") }
		}, "THIRD-PARTY-NOTICES.txt is empty"},
		"a notices file that is a directory": {func(r *pluginRig) {
			r.afterWrite = func() {
				_ = os.Remove(filepath.Join(r.src, NoticesFile))
				_ = os.Mkdir(filepath.Join(r.src, NoticesFile), 0o755)
			}
		}, "is not a regular file"},
		"a missing notice text": {func(r *pluginRig) {
			r.afterWrite = func() { _ = os.Remove(filepath.Join(r.src, "NOTICE.txt")) }
		}, "names NOTICE.txt, which is not a file in it"},
		"a missing sign-in notice text": {func(r *pluginRig) {
			r.afterWrite = func() { _ = os.Remove(filepath.Join(r.src, "SIGNIN.txt")) }
		}, "names SIGNIN.txt"},
		"another kind": {func(r *pluginRig) { r.manifest["harness"] = "other" }, `is for the harness "other", not "example"`},
		"another name": {func(r *pluginRig) { r.manifest["name"] = "uffici-for-other" }, `names itself "uffici-for-other"`},
		"a version 1 manifest": {func(r *pluginRig) {
			r.manifest = goodManifest()
			r.manifest["harness"] = "example"
		}, "holds a version 1 manifest"},
		"an instance home over the plugins": {func(r *pluginRig) {
			r.manifest["instanceHome"] = "plugins/kit"
		}, "overlaps"},
		"an instance home over the workspace": {func(r *pluginRig) {
			r.manifest["instanceHome"] = "workspace/kit"
		}, "overlaps"},
		"an instance home leaving through a link": {func(r *pluginRig) {
			if err := os.MkdirAll(r.home, 0o700); err != nil {
				r.t.Fatal(err)
			}
			if err := os.Symlink(r.userHome, filepath.Join(r.home, "out")); err != nil {
				r.t.Fatal(err)
			}
			r.manifest["instanceHome"] = "out/kit"
			r.preexisting = true
		}, "outside the companion's home"},
		"a missing folder": {func(r *pluginRig) {
			r.opts.PluginDir = filepath.Join(r.src, "nowhere")
		}, "is not a directory"},
		"a manifest the schema refuses": {func(r *pluginRig) {
			r.manifest["pluginDir"] = "plugins/uffici-for-kit"
		}, "does not match the manifest schema"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newPluginRig(t)
			c.change(r)
			code := r.run()
			if code == ExitOK {
				t.Fatalf("exit 0:\n%s", r.out)
			}
			if !strings.Contains(r.out.String(), c.want) {
				t.Errorf("want %q in:\n%s", c.want, r.out)
			}
			if !r.preexisting {
				r.assertNothingSpent()
			} else if len(r.events) > 0 {
				t.Errorf("a refusal before pairing still did %v", r.events)
			}
		})
	}
}

func TestPluginSetupAcceptsAToolLinkedFromAGroupWritableDirectory(t *testing.T) {
	r := newPluginRig(t)
	// The real file sits in a directory nobody else may write; the link the
	// search path finds sits in one the group may.
	realDir := filepath.Join(t.TempDir(), "realDir")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile(t, scriptedPath, filepath.Join(realDir, "kit"), 0o755)
	writeFile(t, filepath.Join(realDir, "kit.version"), "2.5.0\n")
	if err := os.Chmod(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(r.toolDir, "kit"))
	_ = os.Remove(filepath.Join(r.toolDir, "kit.version"))
	if err := os.Symlink(filepath.Join(realDir, "kit"), filepath.Join(r.toolDir, "kit")); err != nil {
		t.Fatal(err)
	}
	// The probe reads the version beside the path it was run by.
	if err := os.Symlink(filepath.Join(realDir, "kit.version"), filepath.Join(r.toolDir, "kit.version")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(r.toolDir, 0o775); err != nil {
		t.Fatal(err)
	}
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	if got := r.record().Requires[0].Path; got != filepath.Join(r.toolDir, "kit") {
		t.Errorf("recorded %s — want the link as found", got)
	}
}

func TestPluginSetupPreflight(t *testing.T) {
	t.Run("a failure with a sentence ends setup before any request", func(t *testing.T) {
		r := newPluginRig(t)
		r.manifest["preflight"] = map[string]any{
			"command":  []any{"${pluginDir}/bin/plugin", "exit", "21"},
			"failures": map[string]any{"21": "This machine cannot run kit: it needs a newer system."},
		}
		if code := r.run(); code == ExitOK {
			t.Fatalf("exit 0:\n%s", r.out)
		}
		if !strings.Contains(r.out.String(), "This machine cannot run kit: it needs a newer system.") {
			t.Errorf("no sentence:\n%s", r.out)
		}
		if !strings.Contains(r.out.String(), "step output marker") {
			t.Errorf("the step's output did not reach the terminal:\n%s", r.out)
		}
		r.assertNothingSpent()
	})
	t.Run("a failure without a sentence names the step and code", func(t *testing.T) {
		r := newPluginRig(t)
		r.manifest["preflight"] = map[string]any{"command": []any{"kit", "exit", "9"}}
		if code := r.run(); code == ExitOK {
			t.Fatalf("exit 0:\n%s", r.out)
		}
		if !strings.Contains(r.out.String(), "the plugin's preflight step exited with code 9") {
			t.Errorf("no step and code:\n%s", r.out)
		}
		r.assertNothingSpent()
	})
	t.Run("a step past its bound is killed with its grandchild", func(t *testing.T) {
		defer shortenBounds(t)()
		bounds.preflight = 700 * time.Millisecond
		r := newPluginRig(t)
		pids := filepath.Join(t.TempDir(), "pids")
		r.manifest["preflight"] = map[string]any{"command": []any{"kit", "sleepgroup", pids}}
		start := time.Now()
		if code := r.run(); code == ExitOK {
			t.Fatalf("exit 0:\n%s", r.out)
		}
		if time.Since(start) > testwait.Eventually {
			t.Errorf("the bound did not hold: %s", time.Since(start))
		}
		if !strings.Contains(r.out.String(), "ran past its") {
			t.Errorf("no bound sentence:\n%s", r.out)
		}
		assertGone(t, pids)
		r.assertNothingSpent()
	})
	t.Run("a zero exit is followed by pairing", func(t *testing.T) {
		r := newPluginRig(t)
		r.manifest["preflight"] = map[string]any{"command": []any{"kit", "exit", "0"}}
		if code := r.run(); code != ExitOK {
			t.Fatalf("exit %d:\n%s", code, r.out)
		}
		if len(r.events) == 0 || r.events[0] != "pair" {
			t.Errorf("events %v", r.events)
		}
	})
	t.Run("a dry run does not run it", func(t *testing.T) {
		r := newPluginRig(t)
		r.opts.DryRun = true
		r.manifest["preflight"] = map[string]any{"command": []any{"kit", "exit", "21"}}
		if code := r.run(); code != ExitOK {
			t.Fatalf("exit %d:\n%s", code, r.out)
		}
		if !strings.Contains(r.out.String(), "would run the plugin's preflight check") || strings.Contains(r.out.String(), "step output marker") {
			t.Errorf("a dry run ran the preflight:\n%s", r.out)
		}
		if _, err := os.Stat(r.home); err == nil {
			t.Errorf("a dry run wrote the home")
		}
	})
}

func TestPluginSetupRefusedHomes(t *testing.T) {
	t.Run("a home under a listed directory, given directly", func(t *testing.T) {
		r := newPluginRig(t)
		r.manifest["refuseHomeUnder"] = map[string]any{runtime.GOOS: []any{r.userHome}}
		if code := r.run(); code == ExitOK {
			t.Fatalf("exit 0:\n%s", r.out)
		}
		if !strings.Contains(r.out.String(), "sits under "+r.userHome) || !strings.Contains(r.out.String(), "choose another home") {
			t.Errorf("no refusal:\n%s", r.out)
		}
		r.assertNothingSpent()
	})
	t.Run("a home under a listed directory, through a link", func(t *testing.T) {
		r := newPluginRig(t)
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(r.userHome, link); err != nil {
			t.Fatal(err)
		}
		r.opts.CompanionHome = filepath.Join(link, ".uffici")
		r.manifest["refuseHomeUnder"] = map[string]any{runtime.GOOS: []any{r.userHome}}
		if code := r.run(); code == ExitOK {
			t.Fatalf("exit 0:\n%s", r.out)
		}
		if !strings.Contains(r.out.String(), "choose another home") {
			t.Errorf("no refusal:\n%s", r.out)
		}
		r.assertNothingSpent()
	})
	t.Run("a home beside a listed directory", func(t *testing.T) {
		r := newPluginRig(t)
		beside := filepath.Join(filepath.Dir(r.userHome), "other")
		r.manifest["refuseHomeUnder"] = map[string]any{runtime.GOOS: []any{beside}}
		if code := r.run(); code != ExitOK {
			t.Fatalf("exit %d:\n%s", code, r.out)
		}
		if got := r.record().RefuseHomeUnder; !slices.Equal(got, []string{beside}) {
			t.Errorf("recorded %v", got)
		}
	})
}

func TestPluginSetupInstallFailure(t *testing.T) {
	for name, c := range map[string]struct {
		failures map[string]any
		want     string
	}{
		"with a sentence":    {map[string]any{"3": "Kit could not fetch its runtime."}, "Kit could not fetch its runtime."},
		"without a sentence": {nil, "the plugin's install step 2 exited with code 3"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPluginRig(t)
			step := map[string]any{"command": []any{"kit", "exit", "3"}}
			if c.failures != nil {
				step["failures"] = c.failures
			}
			r.manifest["install"] = append(r.manifest["install"].([]any), step)
			if code := r.run(); code == ExitOK {
				t.Fatalf("exit 0:\n%s", r.out)
			}
			if !strings.Contains(r.out.String(), c.want) || !strings.Contains(r.out.String(), "step output marker") {
				t.Errorf("want %q and the step's output in:\n%s", c.want, r.out)
			}
			if _, err := os.Stat(r.homes().Version(DevPluginVersion)); err == nil {
				t.Errorf("a failed install left its version directory")
			}
			if _, err := ReadRecord(r.home); err == nil {
				t.Errorf("a failed install left a record")
			}
			for _, event := range r.events {
				if strings.HasPrefix(event, "service") {
					t.Errorf("a failed install changed the service")
				}
			}
		})
	}
}

func TestPluginSetupSignIn(t *testing.T) {
	t.Run("with no terminal it prints the command and carries on", func(t *testing.T) {
		r := newPluginRig(t)
		if code := r.run(); code != ExitOK {
			t.Fatalf("exit %d:\n%s", code, r.out)
		}
		out := r.out.String()
		if !strings.Contains(out, "\n  uffici sign-in\n") {
			t.Errorf("no sign-in line:\n%s", out)
		}
		if strings.Contains(out, "signin.env") || strings.Contains(out, "dumpenv") {
			t.Errorf("the step's argv was printed:\n%s", out)
		}
		if _, err := os.Stat(filepath.Join(r.homes().DataDir, "signin.env")); err == nil {
			t.Errorf("the sign-in step ran with no terminal")
		}
	})
	t.Run("a home not the default one is named", func(t *testing.T) {
		r := newPluginRig(t)
		r.opts.DefaultHome = filepath.Join(r.userHome, "elsewhere")
		if code := r.run(); code != ExitOK {
			t.Fatalf("exit %d:\n%s", code, r.out)
		}
		if !strings.Contains(r.out.String(), "uffici sign-in --home "+r.home) {
			t.Errorf("no --home:\n%s", r.out)
		}
	})
	t.Run("on a terminal it runs after the record and before the service", func(t *testing.T) {
		r := newPluginRig(t)
		terminal, read := pipeTerminal(t)
		r.opts.SignInTerminal = terminal
		r.manifest["install"] = []any{map[string]any{"command": []any{"kit", "exit", "0"}}}
		r.manifest["signIn"] = map[string]any{"command": []any{"kit", "dumpenv", "${dataDir}/signin.env"}}
		if code := r.run(); code != ExitOK {
			t.Fatalf("exit %d:\n%s", code, r.out)
		}
		shown := read()
		if !strings.Contains(shown, "Sign in to the example harness now.") || !strings.Contains(shown, "step stdout") {
			t.Errorf("the terminal showed:\n%s", shown)
		}
		if strings.Contains(r.out.String(), "step stdout") {
			t.Errorf("the sign-in's output reached setup's own output:\n%s", r.out)
		}
		env := readEnv(t, filepath.Join(r.homes().DataDir, "signin.env"))
		if env[EnvPluginData] != r.homes().DataDir {
			t.Errorf("sign-in env %v", envNames(env))
		}
	})
	t.Run("a failed sign-in finishes setup and exits non-zero", func(t *testing.T) {
		r := newPluginRig(t)
		terminal, _ := pipeTerminal(t)
		r.opts.SignInTerminal = terminal
		r.manifest["signIn"] = map[string]any{"command": []any{"kit", "exit", "4"}, "failures": map[string]any{"4": "The example harness refused the sign-in."}}
		if code := r.run(); code == ExitOK {
			t.Fatalf("exit 0:\n%s", r.out)
		}
		if !strings.Contains(r.out.String(), "The example harness refused the sign-in.") {
			t.Errorf("no sentence:\n%s", r.out)
		}
		if !slices.Contains(r.events, "doctor") || r.record().PluginPath == "" {
			t.Errorf("setup stopped at the sign-in: %v", r.events)
		}
	})
}

func TestPluginSetupWithoutAServiceSaysToStartTheCompanion(t *testing.T) {
	r := newPluginRig(t)
	r.opts.NoService = true
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	if !strings.Contains(r.out.String(), "Start the companion (or restart it") {
		t.Errorf("no start line:\n%s", r.out)
	}
	for _, event := range r.events {
		if strings.HasPrefix(event, "service") {
			t.Errorf("--no-service still called the service")
		}
	}
}

func TestPluginSetupReleaseBuildRefusesAFolder(t *testing.T) {
	r := newPluginRig(t)
	r.opts.DevBuild = false
	if code := r.run(); code != ExitConfig {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	if !strings.Contains(r.out.String(), "only a development build") {
		t.Errorf("no sentence:\n%s", r.out)
	}
	r.assertNothingSpent()
}

func TestPluginSetupFlagRefusals(t *testing.T) {
	r := newPluginRig(t)
	r.opts.Harness = ""
	if code := r.run(); code != ExitConfig || !strings.Contains(r.out.String(), "--plugin needs --harness") {
		t.Errorf("exit %d:\n%s", code, r.out)
	}
	r = newPluginRig(t)
	r.opts.Plugin = ""
	if code := r.run(); code != ExitConfig || !strings.Contains(r.out.String(), "--plugin-dir needs --plugin") {
		t.Errorf("exit %d:\n%s", code, r.out)
	}
}

func TestPluginSetupDryRunWritesNothing(t *testing.T) {
	r := newPluginRig(t)
	r.opts.DryRun = true
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	if _, err := os.Stat(r.home); err == nil {
		t.Errorf("a dry run wrote the home")
	}
	for _, want := range []string{"would install the plugin", "would remember this setup", "would run the plugin's sign-in step", "would write the service definition"} {
		if !strings.Contains(r.out.String(), want) {
			t.Errorf("want %q in:\n%s", want, r.out)
		}
	}
}

func TestPluginSetupRerunKeepsTheInstalledFolderCopyFresh(t *testing.T) {
	r := newPluginRig(t)
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	r.behave["hello"] = false
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	raw, err := os.ReadFile(filepath.Join(r.homes().Version(DevPluginVersion), "behave.json"))
	if err != nil || !strings.Contains(string(raw), "false") {
		t.Errorf("the dev copy was not replaced: %s %v", raw, err)
	}
}

// shortenBounds restores the step bounds after a test changed them.
func shortenBounds(t *testing.T) func() {
	t.Helper()
	saved := bounds
	return func() { bounds = saved }
}

// pipeTerminal is a terminal whose input is closed and whose output is read
// back once the step ended.
func pipeTerminal(t *testing.T) (*Terminal, func() string) {
	t.Helper()
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close() })
	path := filepath.Join(t.TempDir(), "terminal")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	return &Terminal{In: in, Out: out}, func() string {
		raw, _ := os.ReadFile(path)
		return string(raw)
	}
}

// assertGone waits for every pid in the file to be gone.
func assertGone(t *testing.T, pidFile string) {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("no pids were written: %v", err)
	}
	for _, field := range strings.Fields(string(raw)) {
		deadline := time.Now().Add(testwait.Eventually)
		for processAlive(field) {
			if time.Now().After(deadline) {
				t.Errorf("process %s outlived the stop", field)
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}
