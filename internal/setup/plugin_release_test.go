//go:build unix

package setup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/statedir"
	"github.com/uffici-ai/uffici-companion/internal/surface"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

// dirTarball packs a folder under top/, keeping each file's executable bit.
func dirTarball(t *testing.T, dir, top string, extra func(*tar.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	must(t, tw.WriteHeader(&tar.Header{Name: top + "/", Typeflag: tar.TypeDir, Mode: 0o755}))
	must(t, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, _ := entry.Info()
		if err := tw.WriteHeader(&tar.Header{Name: top + "/" + filepath.ToSlash(rel), Typeflag: tar.TypeReg, Mode: int64(info.Mode().Perm()), Size: int64(len(body))}); err != nil {
			return err
		}
		_, err = tw.Write(body)
		return err
	}))
	if extra != nil {
		extra(tw)
	}
	must(t, tw.Close())
	must(t, gz.Close())
	return buf.Bytes()
}

const kitRepo = PluginRepoPrefix + "kit"

// kitAsset is the asset of the scripted plugin for the kind `example`.
var kitAsset = pluginAsset("kit", "example")

// useRelease turns the rig into a release setup: the plugin published at
// version from the rig's manifest.
func (r *pluginRig) useRelease(version string) *releases {
	r.t.Helper()
	rs := newReleases(r.t, testToken)
	r.publish(rs, version, nil)
	r.opts.PluginDir = ""
	r.opts.Release = func(repo string) Release { return rs.release(repo, "") }
	return rs
}

// publish packs the rig's source at version and publishes it.
func (r *pluginRig) publish(rs *releases, version string, extra func(*tar.Writer)) {
	r.t.Helper()
	r.manifest["version"] = version
	dir := r.t.TempDir()
	r.writeSourceTo(dir)
	if r.afterWrite != nil {
		saved := r.src
		r.src = dir
		r.afterWrite()
		r.src = saved
	}
	rs.publish(kitRepo, version, map[string][]byte{kitAsset: dirTarball(r.t, dir, strings.TrimSuffix(kitAsset, ".tar.gz"), extra)})
}

// runRelease runs setup without rewriting the folder source.
func (r *pluginRig) runRelease() int {
	r.t.Helper()
	return Run(context.Background(), r.opts, r.out)
}

func TestPluginSetupFromASignedRelease(t *testing.T) {
	r := newPluginRig(t)
	r.useRelease("1.2.0")
	if code := r.runRelease(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	record := r.record()
	if record.PluginSource != PluginSourceRelease || record.PluginVersion != "1.2.0" || record.PluginPath != r.homes().Version("1.2.0") {
		t.Errorf("record %q %q %q", record.PluginSource, record.PluginVersion, record.PluginPath)
	}
	info, err := os.Stat(filepath.Join(record.PluginPath, "bin", "plugin"))
	if err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Errorf("the plugin's program is not executable: %v %v", err, info)
	}
	// A second setup at the same version keeps the version directory.
	r.out.Reset()
	if code := r.runRelease(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	if !strings.Contains(r.out.String(), "is already installed") {
		t.Errorf("a re-run rewrote the version directory:\n%s", r.out)
	}
}

func TestPluginSetupRefusesABadRelease(t *testing.T) {
	cases := map[string]struct {
		change func(r *pluginRig, rs *releases)
		want   string
	}{
		"another version inside": {func(r *pluginRig, rs *releases) {
			r.manifest["version"] = "9.9.9"
			dir := t.TempDir()
			r.writeSourceTo(dir)
			rs.publish(kitRepo, "1.2.0", map[string][]byte{kitAsset: dirTarball(t, dir, strings.TrimSuffix(kitAsset, ".tar.gz"), nil)})
		}, "signed at v1.2.0"},
		"an entry outside the top directory": {func(r *pluginRig, rs *releases) {
			r.publish(rs, "1.2.0", func(tw *tar.Writer) {
				must(t, tw.WriteHeader(&tar.Header{Name: "elsewhere/x", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}))
				_, _ = tw.Write([]byte("x"))
			})
		}, "is outside"},
		"an unsigned release": {func(_ *pluginRig, rs *releases) {
			delete(rs.assets[kitRepo], ChecksumsFile+BundleSuffix)
		}, "refusing an unsigned release"},
		"a tampered asset": {func(_ *pluginRig, rs *releases) {
			rs.assets[kitRepo][kitAsset] = append(rs.assets[kitRepo][kitAsset], 0)
		}, "does not match its published checksum"},
		"no asset for the kind": {func(_ *pluginRig, rs *releases) {
			body := rs.assets[kitRepo][kitAsset]
			rs.publish(kitRepo, "1.2.0", map[string][]byte{pluginAsset("kit", "other"): body})
		}, "does not list " + kitAsset},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newPluginRig(t)
			rs := r.useRelease("1.2.0")
			c.change(r, rs)
			if code := r.runRelease(); code == ExitOK {
				t.Fatalf("exit 0:\n%s", r.out)
			}
			if !strings.Contains(r.out.String(), c.want) {
				t.Errorf("want %q in:\n%s", c.want, r.out)
			}
			r.assertNothingSpent()
		})
	}
}

// pluginUpgradeRig is a machine set up from a release at 1.0.0, upgraded by
// `uffici upgrade` against the same loopback releases.
type pluginUpgradeRig struct {
	*pluginRig
	rs       *releases
	up       UpgradeOptions
	onRun    func()
	goBack   func(string) (bool, bool)
	services int
	before   []byte
}

func newPluginUpgradeRig(t *testing.T) *pluginUpgradeRig {
	t.Helper()
	r := newPluginRig(t)
	rs := r.useRelease("1.0.0")
	if code := r.runRelease(); code != ExitOK {
		t.Fatalf("setup exit %d:\n%s", code, r.out)
	}
	r.out.Reset()
	rs.publish(CompanionRepo, PluginProcessSince, map[string][]byte{companionAsset(r.opts.GOOS, "amd64"): companionArchive(t, "binary")})
	u := &pluginUpgradeRig{pluginRig: r, rs: rs}
	u.before, _ = os.ReadFile(filepath.Join(r.home, RecordFile))
	u.up = UpgradeOptions{
		Current: PluginProcessSince, GOOS: r.opts.GOOS, GOARCH: "amd64",
		UserHome: r.userHome, CompanionHome: r.home, Binary: r.opts.Binary, UID: "1000",
		Env: r.opts.Env, LookPath: r.opts.LookPath, Release: rs.release, Gateway: noGatewayVersion,
		Runner: upgradeServiceRunner{u},
		Exec:   func(string, []string) error { t.Fatal("handed over"); return nil },
		Doctor: func(context.Context) int { r.events = append(r.events, "doctor"); return ExitOK },
		// The restart is the companion's: the stand-in clears the pending flag.
		PendingWait: testwait.Eventually,
	}
	u.onRun = func() {
		// The new plugin says hello (the companion confirms it, keeping the
		// previous version), then reports ready.
		must(t, ConfirmPluginStarted(r.home))
		writePluginStatus(t, r.home, true, time.Now())
	}
	return u
}

// writePluginStatus stands in for the companion's plugin status file (#3523):
// what the plugin last reported, and since when.
func writePluginStatus(t *testing.T, home string, ready bool, since time.Time) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"ready": ready, "since": since.UTC().Format(time.RFC3339Nano)})
	must(t, err)
	must(t, statedir.WriteFile(filepath.Join(home, surface.StateDir), surface.PluginStatusFile, raw))
}

type upgradeServiceRunner struct{ u *pluginUpgradeRig }

func (s upgradeServiceRunner) Run(_ context.Context, _ string, _ ...string) (string, error) {
	record, _ := ReadRecord(s.u.home)
	s.u.events = append(s.u.events, "service plugin="+record.PluginVersion)
	s.u.services++
	if s.u.onRun != nil {
		s.u.onRun()
	}
	return "", nil
}

func (s upgradeServiceRunner) Stdout(ctx context.Context, name string, args ...string) (string, error) {
	return s.Run(ctx, name, args...)
}

func (u *pluginUpgradeRig) upgrade() int {
	u.t.Helper()
	u.events = nil
	return Upgrade(context.Background(), u.up, u.out)
}

func (u *pluginUpgradeRig) assertRecordUnchanged() {
	u.t.Helper()
	now, _ := os.ReadFile(filepath.Join(u.home, RecordFile))
	if !bytes.Equal(now, u.before) {
		u.t.Errorf("the record changed:\n%s\n→\n%s", u.before, now)
	}
}

func TestPluginUpgradeInstallsBesideAndRestartsOnceAfterTheRecord(t *testing.T) {
	u := newPluginUpgradeRig(t)
	u.publish(u.rs, "1.1.0", nil)
	if code := u.upgrade(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, u.out)
	}
	for _, event := range u.events {
		if strings.HasPrefix(event, "service") && event != "service plugin=1.1.0" {
			t.Errorf("the service was restarted before the record named the new plugin: %v", u.events)
		}
	}
	if u.events[len(u.events)-1] != "doctor" {
		t.Errorf("events %v", u.events)
	}
	record := u.record()
	if record.PluginVersion != "1.1.0" || record.PreviousPluginVersion != "1.0.0" || record.PreviousPluginPath != u.homes().Version("1.0.0") {
		t.Errorf("record %q previous %q %q", record.PluginVersion, record.PreviousPluginVersion, record.PreviousPluginPath)
	}
	for _, v := range []string{"1.0.0", "1.1.0"} {
		if _, err := os.Stat(u.homes().Version(v)); err != nil {
			t.Errorf("version %s: %v", v, err)
		}
	}
	if !strings.Contains(u.out.String(), "done: plugin 1.1.0 started") {
		t.Errorf("no start line:\n%s", u.out)
	}
	if !strings.Contains(u.out.String(), "done: plugin 1.1.0 is ready\nstep: run uffici doctor") {
		t.Errorf("the doctor did not wait for ready:\n%s", u.out)
	}
}

// #3523: the closing doctor runs only once the new plugin reported, since the
// restart — ready or not — and a plugin still starting past the bound reads
// "still starting", never a fault.
func TestPluginUpgradeDoctorWaitsForThePluginsReport(t *testing.T) {
	t.Run("ready after a delay", func(t *testing.T) {
		u := newPluginUpgradeRig(t)
		u.publish(u.rs, "1.1.0", nil)
		var wrote atomic.Bool
		u.onRun = func() {
			must(t, ConfirmPluginStarted(u.home))
			go func() {
				time.Sleep(600 * time.Millisecond)
				wrote.Store(true)
				writePluginStatus(t, u.home, true, time.Now())
			}()
		}
		u.up.Doctor = func(context.Context) int {
			if !wrote.Load() {
				t.Error("the doctor ran before the plugin was ready")
			}
			u.events = append(u.events, "doctor")
			return ExitOK
		}
		if code := u.upgrade(); code != ExitOK {
			t.Fatalf("exit %d:\n%s", code, u.out)
		}
		if u.events[len(u.events)-1] != "doctor" || !strings.Contains(u.out.String(), "done: plugin 1.1.0 is ready") {
			t.Errorf("events %v:\n%s", u.events, u.out)
		}
	})
	t.Run("its own not-ready report", func(t *testing.T) {
		u := newPluginUpgradeRig(t)
		u.publish(u.rs, "1.1.0", nil)
		u.onRun = func() {
			must(t, ConfirmPluginStarted(u.home))
			writePluginStatus(t, u.home, false, time.Now())
		}
		if code := u.upgrade(); code != ExitOK || u.events[len(u.events)-1] != "doctor" {
			t.Fatalf("exit %d events %v:\n%s", code, u.events, u.out)
		}
	})
	t.Run("the outgoing plugin's not-ready status, written after the restart and before the hello, is ignored (#3531 review)", func(t *testing.T) {
		u := newPluginUpgradeRig(t)
		u.publish(u.rs, "1.1.0", nil)
		var once sync.Once
		u.onRun = func() {
			once.Do(func() {
				// The old plugin reports not-ready as it stops: after the restart
				// began, before the new plugin's hello.
				writePluginStatus(t, u.home, false, time.Now())
				time.Sleep(5 * time.Millisecond)
				must(t, ConfirmPluginStartedAt(u.home, time.Now()))
			})
		}
		u.up.PendingWait = 400 * time.Millisecond
		if code := u.upgrade(); code != ExitOK {
			t.Fatalf("exit %d:\n%s", code, u.out)
		}
		if slices.Contains(u.events, "doctor") {
			t.Errorf("the doctor ran on the outgoing plugin's status: %v", u.events)
		}
		if !strings.Contains(u.out.String(), "Plugin 1.1.0 is still starting after 400ms.") {
			t.Errorf("no still-starting line:\n%s", u.out)
		}
	})
	t.Run("never ready, an old report beside it", func(t *testing.T) {
		u := newPluginUpgradeRig(t)
		u.publish(u.rs, "1.1.0", nil)
		// A report from before the restart is the old plugin's, never this one's.
		writePluginStatus(t, u.home, true, time.Now().Add(-time.Hour))
		u.onRun = func() { must(t, ConfirmPluginStarted(u.home)) }
		u.up.PendingWait = 400 * time.Millisecond
		if code := u.upgrade(); code != ExitOK {
			t.Fatalf("exit %d:\n%s", code, u.out)
		}
		if slices.Contains(u.events, "doctor") {
			t.Errorf("the doctor ran on a plugin still starting: %v", u.events)
		}
		if !strings.Contains(u.out.String(), "Plugin 1.1.0 is still starting after 400ms. Run uffici doctor in a minute to see it ready.") {
			t.Errorf("no still-starting line:\n%s", u.out)
		}
	})
}

// #3525: the previous version's folder is kept for a rollback, the upgrade
// and the doctor say so, and the next upgrade removes the oldest.
func TestPluginUpgradeSaysThePreviousIsKeptAndTheNextRemovesIt(t *testing.T) {
	u := newPluginUpgradeRig(t)
	u.publish(u.rs, "1.1.0", nil)
	if code := u.upgrade(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, u.out)
	}
	want := "The previous plugin 1.0.0 stays in " + u.homes().Version("1.0.0") + " so the companion can go back to it if this one fails to start; the next upgrade removes it."
	if !strings.Contains(u.out.String(), want) {
		t.Errorf("want %q in:\n%s", want, u.out)
	}
	lines, _, _ := doctorLines(t, u.pluginRig, true)
	if !slices.Contains(lines, "previous: "+want) {
		t.Errorf("the doctor does not say it: %v", lines)
	}
	u.out.Reset()
	u.publish(u.rs, "1.2.0", nil)
	if code := u.upgrade(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, u.out)
	}
	if _, err := os.Stat(u.homes().Version("1.0.0")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the oldest version stayed: %v", err)
	}
	for _, v := range []string{"1.1.0", "1.2.0"} {
		if _, err := os.Stat(u.homes().Version(v)); err != nil {
			t.Errorf("version %s: %v", v, err)
		}
	}
}

func TestPluginUpgradeFailuresLeaveTheRecordAndTheRunningPlugin(t *testing.T) {
	cases := map[string]struct {
		change func(u *pluginUpgradeRig)
		want   string
	}{
		"a failing install step": {func(u *pluginUpgradeRig) {
			u.manifest["install"] = []any{map[string]any{"command": []any{"kit", "exit", "5"}}}
			u.publish(u.rs, "1.1.0", nil)
		}, "the plugin's install step 1 exited with code 5"},
		"a tampered asset": {func(u *pluginUpgradeRig) {
			u.publish(u.rs, "1.1.0", nil)
			u.rs.assets[kitRepo][kitAsset] = append(u.rs.assets[kitRepo][kitAsset], 0)
		}, "does not match its published checksum"},
		"a required tool gone": {func(u *pluginUpgradeRig) {
			u.publish(u.rs, "1.1.0", nil)
			must(u.t, os.Remove(filepath.Join(u.toolDir, "kit")))
		}, "run uffici setup again"},
		"a tool too old for the new manifest": {func(u *pluginUpgradeRig) {
			u.manifest["requires"] = []any{map[string]any{"tool": "kit", "minVersion": "3.0", "versionArgv": []any{"--version"}}}
			u.publish(u.rs, "1.1.0", nil)
		}, "kit is 2.3.1; the plugin needs kit 3.0 or newer"},
		"a refused home": {func(u *pluginUpgradeRig) {
			u.manifest["refuseHomeUnder"] = map[string]any{u.opts.GOOS: []any{u.userHome}}
			u.publish(u.rs, "1.1.0", nil)
		}, "choose another home"},
		"a failing preflight": {func(u *pluginUpgradeRig) {
			u.manifest["preflight"] = map[string]any{"command": []any{"kit", "exit", "21"}, "failures": map[string]any{"21": "Cannot run here."}}
			u.publish(u.rs, "1.1.0", nil)
		}, "Cannot run here."},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			u := newPluginUpgradeRig(t)
			c.change(u)
			if code := u.upgrade(); code == ExitOK {
				t.Fatalf("exit 0:\n%s", u.out)
			}
			if !strings.Contains(u.out.String(), c.want) || !strings.Contains(u.out.String(), "the plugin 1.0.0 stays installed and running") {
				t.Errorf("want %q in:\n%s", c.want, u.out)
			}
			u.assertRecordUnchanged()
			if u.services != 0 {
				t.Errorf("a failed plugin step restarted the service")
			}
			if _, err := os.Stat(u.homes().Version("1.1.0")); err == nil {
				t.Errorf("a failed plugin step left its version directory")
			}
		})
	}
}

// #3516: a plugin step that fails AFTER the companion's binary was swapped says
// plainly that the companion moved and the plugin did not.
func TestPluginUpgradeFailureAfterTheSwapSaysTheCompanionMoved(t *testing.T) {
	u := newPluginUpgradeRig(t)
	u.up.FromVersion = "0.1.0"
	u.manifest["install"] = []any{map[string]any{"command": []any{"kit", "exit", "5"}}}
	u.publish(u.rs, "1.1.0", nil)
	if code := u.upgrade(); code != ExitFailed {
		t.Fatalf("exit %d:\n%s", code, u.out)
	}
	want := "the plugin 1.0.0 stays installed and running; the companion on disk is already " + PluginProcessSince + " (it was 0.1.0), and its service runs the previous one until it restarts"
	if !strings.Contains(u.out.String(), want) {
		t.Errorf("want %q in:\n%s", want, u.out)
	}
}

// #3516: an upgrade that did what it set out to do exits 0 even when the
// doctor afterwards finds a problem, and says so on its own line.
func TestPluginUpgradeExitIsTheUpgradesAndTheDoctorsVerdictIsBesideIt(t *testing.T) {
	u := newPluginUpgradeRig(t)
	u.up.Doctor = func(context.Context) int { return 3 }
	u.publish(u.rs, "1.1.0", nil)
	if code := u.upgrade(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, u.out)
	}
	if !strings.Contains(u.out.String(), "The upgrade itself is done. uffici doctor found a problem on this machine (its exit 3)") {
		t.Errorf("no doctor verdict line:\n%s", u.out)
	}
}

func TestPluginUpgradeSkipsAKindTheReleaseDoesNotCarry(t *testing.T) {
	u := newPluginUpgradeRig(t)
	u.publish(u.rs, "1.1.0", nil)
	body := u.rs.assets[kitRepo][kitAsset]
	u.rs.publish(kitRepo, "1.1.0", map[string][]byte{pluginAsset("kit", "other"): body})
	if code := u.upgrade(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, u.out)
	}
	if !strings.Contains(u.out.String(), "no plugin for example at 1.1.0; the installed one stays") {
		t.Errorf("no skip line:\n%s", u.out)
	}
	u.assertRecordUnchanged()
	if u.services != 0 {
		t.Errorf("a skipped plugin restarted the service")
	}
}

func TestPluginUpgradeSkipsAVersionThisMachineRolledBack(t *testing.T) {
	u := newPluginUpgradeRig(t)
	record := u.record()
	record.RolledBackPluginVersion = "1.1.0"
	must(t, WriteRecord(u.home, record))
	u.before, _ = os.ReadFile(filepath.Join(u.home, RecordFile))
	u.publish(u.rs, "1.1.0", nil)
	if code := u.upgrade(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, u.out)
	}
	if !strings.Contains(u.out.String(), "was rolled back on this machine") {
		t.Errorf("no skip line:\n%s", u.out)
	}
	u.assertRecordUnchanged()
}

func TestPluginUpgradeReportsARollbackAndATimeout(t *testing.T) {
	u := newPluginUpgradeRig(t)
	u.publish(u.rs, "1.1.0", nil)
	u.onRun = func() {
		record, _ := ReadRecord(u.home)
		if !record.PendingUpgrade {
			return
		}
		record.PendingUpgrade = false
		record.RolledBackPluginVersion = record.PluginVersion
		record.PluginVersion, record.PluginPath = record.PreviousPluginVersion, record.PreviousPluginPath
		must(t, WriteRecord(u.home, record))
	}
	if code := u.upgrade(); code != ExitFailed || !strings.Contains(u.out.String(), "plugin 1.1.0 did not start, and the companion went back to 1.0.0") {
		t.Fatalf("exit %d:\n%s", code, u.out)
	}

	u = newPluginUpgradeRig(t)
	u.publish(u.rs, "1.1.0", nil)
	u.onRun = nil
	u.up.PendingWait = 300 * time.Millisecond
	if code := u.upgrade(); code != ExitFailed || !strings.Contains(u.out.String(), "has not said hello after") {
		t.Fatalf("exit %d:\n%s", code, u.out)
	}
}

func TestPluginUpgradeWithoutAServiceSaysToRestart(t *testing.T) {
	u := newPluginUpgradeRig(t)
	record := u.record()
	record.Service = false
	must(t, WriteRecord(u.home, record))
	u.publish(u.rs, "1.1.0", nil)
	if code := u.upgrade(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, u.out)
	}
	if !strings.Contains(u.out.String(), "restart it yourself") || u.services != 0 {
		t.Errorf("services %d:\n%s", u.services, u.out)
	}
}

func TestPluginUpgradeNoticeChanged(t *testing.T) {
	for _, attended := range []bool{false, true} {
		u := newPluginUpgradeRig(t)
		u.afterWrite = func() { writeFile(u.t, filepath.Join(u.src, "NOTICE.txt"), "A new notice.\n") }
		u.publish(u.rs, "1.1.0", nil)
		if attended {
			u.up.Confirm = func(string) (bool, bool) { return true, true }
		}
		if code := u.upgrade(); code != ExitOK {
			t.Fatalf("exit %d:\n%s", code, u.out)
		}
		warned := strings.Contains(u.out.String(), "event=upgrade.plugin_notice_changed")
		shown := strings.Contains(u.out.String(), "A new notice.")
		if attended != shown || attended == warned {
			t.Errorf("attended=%v: warned %v, shown %v:\n%s", attended, warned, shown, u.out)
		}
	}
}

func TestPluginUpgradeNeverMovesTheCompanionBelowPluginProcesses(t *testing.T) {
	// Upgrade only moves forward (#3527), so a name below the installed
	// companion is refused before the plugin-process check could matter, and a
	// gateway naming one moves nothing; the downgrade holds the same floor.
	for name, tc := range map[string]struct {
		set  func(u *pluginUpgradeRig)
		code int
		line string
	}{
		"by flag":    {func(u *pluginUpgradeRig) { u.up.Version = "0.24.0" }, ExitConfig, "upgrade only moves forward"},
		"by gateway": {func(u *pluginUpgradeRig) { u.up.Gateway = gatewayNaming("main", "0.24.0", nil) }, ExitOK, "nothing to do"},
	} {
		t.Run(name, func(t *testing.T) {
			u := newPluginUpgradeRig(t)
			u.publish(u.rs, "1.0.0", nil)
			tc.set(u)
			if code := u.upgrade(); code != tc.code || !strings.Contains(u.out.String(), tc.line) {
				t.Fatalf("exit %d:\n%s", code, u.out)
			}
			u.assertRecordUnchanged()
		})
	}
	if !knowsPluginProcess(PluginProcessSince+"-rc.1") || knowsPluginProcess("0.24.9") || knowsPluginProcess("garbage") {
		t.Errorf("knowsPluginProcess")
	}
}

func TestPluginUpgradeLeavesAFolderPluginAlone(t *testing.T) {
	r := newPluginRig(t)
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	rs := newReleases(t, testToken)
	rs.publish(CompanionRepo, PluginProcessSince, map[string][]byte{companionAsset(r.opts.GOOS, "amd64"): companionArchive(t, "binary")})
	r.out.Reset()
	code := Upgrade(context.Background(), UpgradeOptions{
		Current: PluginProcessSince, GOOS: r.opts.GOOS, GOARCH: "amd64", UserHome: r.userHome, CompanionHome: r.home,
		Env: r.opts.Env, Release: rs.release, Gateway: noGatewayVersion,
	}, r.out)
	if code != ExitOK || !strings.Contains(r.out.String(), "upgrade leaves it alone") {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
}
