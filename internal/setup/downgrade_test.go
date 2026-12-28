package setup

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// trainRig is a plugin-process machine on one train at 1.1.0, having come from
// 1.0.0, whose folder it keeps (#3527): the trial machines' shape.
func trainRig(t *testing.T) *pluginUpgradeRig {
	t.Helper()
	u := newPluginUpgradeRig(t)
	for _, v := range []string{"1.0.0", "1.1.0"} {
		u.rs.publish(CompanionRepo, v, map[string][]byte{companionAsset(u.opts.GOOS, "amd64"): companionArchive(t, "binary "+v)})
	}
	u.publish(u.rs, "1.1.0", nil)
	u.up.Current = "1.1.0"
	u.up.Binary = filepath.Join(t.TempDir(), "uffici")
	if code := u.upgrade(); code != ExitOK {
		t.Fatalf("upgrade to 1.1.0: exit %d\n%s", code, u.out)
	}
	if r := u.record(); r.PluginVersion != "1.1.0" || r.PreviousPluginVersion != "1.0.0" {
		t.Fatalf("not at 1.1.0 keeping 1.0.0: %+v", r)
	}
	must(t, os.WriteFile(u.up.Binary, []byte("binary 1.1.0"), 0o755))
	u.out.Reset()
	u.before, _ = os.ReadFile(filepath.Join(u.home, RecordFile))
	u.services = 0
	return u
}

func (u *pluginUpgradeRig) downgrade(yes bool) int {
	u.t.Helper()
	u.events = nil
	return Downgrade(context.Background(), DowngradeOptions{UpgradeOptions: u.up, Yes: yes, ConfirmGoBack: u.goBack}, u.out)
}

func (u *pluginUpgradeRig) binaryNow() string {
	u.t.Helper()
	raw, err := os.ReadFile(u.up.Binary)
	must(u.t, err)
	return string(raw)
}

// 🔴 #3527: one release back, the plugin from the kept folder, its install
// steps run again, and the version it left kept in turn — then forward again.
func TestDowngradeGoesOneReleaseBackAndUpgradeComesForward(t *testing.T) {
	u := trainRig(t)
	installEnv := filepath.Join(u.homes().DataDir, "install.env")
	must(t, os.Remove(installEnv))
	kept := u.record()
	kept.PluginOptions = "claude-plan"
	must(t, WriteRecord(u.home, kept))
	expected := ""
	u.up.ExpectRunning = func(v string) { expected = v }
	if code := u.downgrade(true); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, u.out)
	}
	if expected != "1.0.0" {
		t.Errorf("the doctor was told to expect %q, not the version now on disk", expected)
	}
	out := u.out.String()
	for _, want := range []string{
		"companion 1.1.0 → 1.0.0, plugin kit 1.1.0 → 1.0.0 (the release before 1.1.0)",
		"the plugin goes back to the folder this machine kept: " + u.homes().Version("1.0.0"),
		"done: plugin 1.0.0 back in " + u.homes().Version("1.0.0") + "; 1.1.0 stays kept in " + u.homes().Version("1.1.0"),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if _, err := os.Stat(installEnv); err != nil {
		t.Errorf("the kept folder's install steps did not run: %v", err)
	} else if got := readEnv(t, installEnv)[EnvPluginOptions]; got != "claude-plan" {
		t.Errorf("the kept folder's install steps got %s=%q", EnvPluginOptions, got)
	}
	if got := u.record().PluginOptions; got != "claude-plan" {
		t.Errorf("the downgrade dropped the plugin options: %q", got)
	}
	if u.binaryNow() != "binary 1.0.0" {
		t.Errorf("binary %q", u.binaryNow())
	}
	r := u.record()
	if r.PluginVersion != "1.0.0" || r.PluginPath != u.homes().Version("1.0.0") ||
		r.PreviousPluginVersion != "1.1.0" || r.PreviousPluginPath != u.homes().Version("1.1.0") || r.PendingUpgrade {
		t.Errorf("record %+v", r)
	}
	// The one restart came after the record named the older plugin.
	if len(u.events) == 0 || u.events[0] != "service plugin=1.0.0" || u.events[len(u.events)-1] != "doctor" {
		t.Errorf("events %v", u.events)
	}

	// Forward again, by name, to the kept 1.1.0: taken from its folder.
	u.out.Reset()
	u.up.Current, u.up.Version = "1.0.0", "1.1.0"
	u.up.Exec = func(string, []string) error { return nil }
	if code := u.upgrade(); code != ExitFailed { // the stand-in Exec returns: a handover reads as failed
		t.Fatalf("exit %d:\n%s", code, u.out)
	}
	u.up.Current, u.up.FromVersion = "1.1.0", "1.0.0"
	u.out.Reset()
	if code := u.upgrade(); code != ExitOK {
		t.Fatalf("the handed-over upgrade: exit %d\n%s", code, u.out)
	}
	if r := u.record(); r.PluginVersion != "1.1.0" || r.PreviousPluginVersion != "1.0.0" {
		t.Errorf("forward again: %+v\n%s", r, u.out)
	}
	if !strings.Contains(u.out.String(), "done: plugin 1.1.0 back in") {
		t.Errorf("the kept folder was not used:\n%s", u.out)
	}
}

// 🔴 #3527: the plugin step is decided BEFORE the companion moves — a refusal
// leaves the binary, the record and the service exactly as they were.
func TestDowngradeRefusedPluginStepLeavesBothUntouched(t *testing.T) {
	tcWant := map[string]string{
		"the kept folder's install step fails": "the plugin's install step 1 exited with code 5",
		"the kept folder is gone":              "the kept plugin folder",
		"the older companion fails its check":  "does not match its published checksum",
	}
	for name, change := range map[string]func(u *pluginUpgradeRig){
		"the kept folder's install step fails": func(u *pluginUpgradeRig) {
			path := filepath.Join(u.homes().Version("1.0.0"), ManifestFile)
			raw, err := os.ReadFile(path)
			must(t, err)
			must(t, os.WriteFile(path, []byte(strings.Replace(string(raw), `"dumpenv","${dataDir}/install.env"`, `"exit","5"`, 1)), 0o644))
		},
		"the kept folder is gone": func(u *pluginUpgradeRig) {
			must(t, os.RemoveAll(u.homes().Version("1.0.0")))
		},
		"the older companion fails its check": func(u *pluginUpgradeRig) {
			u.rs.byVersion[CompanionRepo]["1.0.0"][companionAsset(u.opts.GOOS, "amd64")] = []byte("tampered")
		},
	} {
		t.Run(name, func(t *testing.T) {
			u := trainRig(t)
			change(u)
			if code := u.downgrade(true); code != ExitFailed {
				t.Fatalf("exit %d:\n%s", code, u.out)
			}
			if !strings.Contains(u.out.String(), "nothing was changed") || !strings.Contains(u.out.String(), tcWant[name]) {
				t.Errorf("no sentence saying nothing changed:\n%s", u.out)
			}
			if u.binaryNow() != "binary 1.1.0" || u.services != 0 {
				t.Errorf("binary %q, %d restarts", u.binaryNow(), u.services)
			}
			u.assertRecordUnchanged()
		})
	}
}

func TestDowngradeRefusalsChangeNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(u *pluginUpgradeRig)
		yes    bool
		code   int
		want   string
	}{
		"no question wired and no --yes": {func(*pluginUpgradeRig) {}, false, ExitConfig, "run it again with --yes"},
		// 🔴 What the real binary wires with no terminal (#3537 review): a question
		// that gets no answer, never a nil one — refused, exit 2.
		"no terminal to answer and no --yes": {func(u *pluginUpgradeRig) {
			u.goBack = func(string) (bool, bool) { return false, false }
		}, false, ExitConfig, "run it again with --yes"},
		"the person says no": {func(u *pluginUpgradeRig) {
			u.goBack = func(q string) (bool, bool) { return AskYesNo(strings.NewReader("n\n"), io.Discard, q, false) }
		}, false, ExitOK, "Nothing was changed."},
		// 🔴 Enter at "[y/N]" is NO, through the real reader (#3537 review) — and
		// never the restart question's Confirm, whose Enter is yes.
		"the person presses Enter": {func(u *pluginUpgradeRig) {
			u.up.Confirm = func(string) (bool, bool) { return true, true }
			u.goBack = func(q string) (bool, bool) { return AskYesNo(strings.NewReader("\n"), io.Discard, q, false) }
		}, false, ExitOK, "Nothing was changed."},
		"an upgrade still finishing": {func(u *pluginUpgradeRig) {
			record, err := ReadRecord(u.up.CompanionHome)
			must(u.t, err)
			record.PendingUpgrade = true
			must(u.t, WriteRecord(u.up.CompanionHome, record))
			u.before, err = os.ReadFile(filepath.Join(u.up.CompanionHome, RecordFile))
			must(u.t, err)
		}, true, ExitConfig, "an upgrade is still finishing — run uffici doctor, then try again"},
		"a dry run": {func(u *pluginUpgradeRig) { u.up.DryRun = true }, true, ExitOK, "a dry run changes nothing"},
		"the first release": {func(u *pluginUpgradeRig) {
			delete(u.rs.byVersion[CompanionRepo], "1.0.0")
			delete(u.rs.byVersion[CompanionRepo], PluginProcessSince)
		}, true, ExitConfig, "uffici downgrade: 1.1.0 is the first release; there is nothing to go back to"},
		"below the plugin-process floor": {func(u *pluginUpgradeRig) {
			delete(u.rs.byVersion[CompanionRepo], "1.0.0")
			delete(u.rs.byVersion[CompanionRepo], PluginProcessSince)
			u.rs.publish(CompanionRepo, "0.24.0", nil)
		}, true, ExitConfig, "needs " + PluginProcessSince + " or newer"},
		// 🔴 #3639: GitHub's hourly limit is said in plain words, with the
		// time from GitHub's own reset header — never "a minute", never a guess.
		// This rig reads with a token, so the sentence names it (#3646 review);
		// the anonymous words are release_latest_test.go's.
		"GitHub's hourly limit": {func(u *pluginUpgradeRig) { u.rs.listingLimited = true }, true, ExitFailed,
			"uffici downgrade: reading the releases of uffici-ai/uffici-companion: fetching from uffici-ai/uffici-companion (latest release) answered 403: GitHub's hourly limit for UFFICI_GITHUB_TOKEN was reached — try again after " +
				time.Unix(1797188456, 0).UTC().Format("15:04") + " UTC\n"},
		"a development build": {func(u *pluginUpgradeRig) { u.up.Current = "0.0.0-dev" }, true, ExitConfig, "development build"},
	} {
		t.Run(name, func(t *testing.T) {
			u := trainRig(t)
			tc.change(u)
			if code := u.downgrade(tc.yes); code != tc.code || !strings.Contains(u.out.String(), tc.want) {
				t.Fatalf("exit %d, want %d and %q:\n%s", code, tc.code, tc.want, u.out)
			}
			if u.binaryNow() != "binary 1.1.0" || u.services != 0 {
				t.Errorf("binary %q, %d restarts", u.binaryNow(), u.services)
			}
			u.assertRecordUnchanged()
		})
	}
}

// A version 1 plugin (Hermes) has no kept folder: it goes back from its
// release, and the companion only after it.
func TestDowngradeAVersionOnePluginFromItsRelease(t *testing.T) {
	r := newUpgradeRig(t, "0.6.0", "0.6.0")
	r.publishBoth(t, "0.5.0", true)
	r.publishBoth(t, "0.6.0", true)
	must(t, os.WriteFile(r.opts.Binary, []byte("binary 0.6.0"), 0o755))
	code := Downgrade(context.Background(), DowngradeOptions{UpgradeOptions: r.opts, Yes: true}, r.out)
	if code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	if r.binary(t) != "new binary 0.5.0" || installedPluginVersion(mustRecord(t, r.opts.CompanionHome)) != "0.5.0" {
		t.Fatalf("binary %q:\n%s", r.binary(t), r.out)
	}
	out := r.out.String()
	plugin, swapped := strings.Index(out, "step: install the plugin"), strings.Index(out, "step: replace")
	if plugin < 0 || swapped < 0 || plugin > swapped {
		t.Errorf("the plugin must go back before the companion:\n%s", out)
	}
	if r.doctored != 1 {
		t.Errorf("doctor ran %d times", r.doctored)
	}
}

func mustRecord(t *testing.T, home string) Record {
	t.Helper()
	r, err := ReadRecord(home)
	must(t, err)
	return r
}

// 🔴 #3537 review: a swap that fails AFTER the plugin moved says so — never
// "the companion stays" alone, which hides a machine left half-moved.
func TestDowngradeSwapFailureNamesThePluginThatMoved(t *testing.T) {
	u := trainRig(t)
	// A directory where the staged binary goes: the swap's write fails.
	must(t, os.MkdirAll(u.up.Binary+".new/x", 0o755))
	if code := u.downgrade(true); code != ExitFailed {
		t.Fatalf("exit %d:\n%s", code, u.out)
	}
	want := "the companion stays 1.1.0, but plugin kit is now 1.0.0; run uffici upgrade to bring it forward"
	if !strings.Contains(u.out.String(), want) {
		t.Fatalf("no %q in:\n%s", want, u.out)
	}
	if u.binaryNow() != "binary 1.1.0" {
		t.Errorf("binary %q", u.binaryNow())
	}
}
