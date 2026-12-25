//go:build unix

package setup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// policyRig is a setup at a terminal: the notice confirmed, and every policy
// question answered by the first entry whose key the question names.
func policyRig(t *testing.T, answers map[string]string) (*pluginRig, *[]string) {
	t.Helper()
	r := newPluginRig(t)
	r.manifest["settings"] = []any{
		map[string]any{"key": "tone", "type": "enum", "values": []any{"plain", "warm"}, "default": "plain", "group": "general", "restart": true},
		map[string]any{"key": "net", "type": "enum", "values": []any{"on", "off", "lan"}, "default": "off", "group": "advanced", "restart": true},
		map[string]any{"key": "extraRoots", "type": "pathList", "maxItems": 2, "default": []any{}, "group": "advanced", "restart": true},
	}
	r.opts.AssumeYes = false
	r.opts.Confirm = func(string) (bool, bool) { return true, true }
	asked := &[]string{}
	r.opts.Ask = func(prompt string) (string, bool) {
		*asked = append(*asked, prompt)
		for key, answer := range answers {
			if strings.Contains(prompt, key) {
				return answer, true
			}
		}
		return "", false
	}
	return r, asked
}

func policyText(t *testing.T, r *pluginRig) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(r.home, PolicyFile))
	if err != nil {
		t.Fatalf("no policy: %v\n%s", err, r.out)
	}
	return strings.Join(strings.Fields(string(raw)), "")
}

// 🔴 #3687: Enter at every question is the tightest policy, private to the
// person, and only the settings that widen the machine are asked about.
func TestSetupWritesTheTightestPolicyByDefault(t *testing.T) {
	r, asked := policyRig(t, map[string]string{"net": "\n", "extraRoots": "\n"})
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	if got, want := policyText(t, r), `{"version":1,"settings":{"extraRoots":{"under":[]},"net":{"allow":[]}}}`; got != want {
		t.Errorf("policy %s, want %s", got, want)
	}
	info, err := os.Stat(filepath.Join(r.home, PolicyFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v — want 0600", info.Mode(), err)
	}
	if len(*asked) != 2 {
		t.Errorf("asked %q, want the two advanced settings alone", *asked)
	}
	// The plugin finds the file two folders above its data directory.
	if got := filepath.Dir(filepath.Dir(r.homes().DataDir)); got != r.home {
		t.Errorf("the plugin would look for the policy in %s, not %s", got, r.home)
	}
}

func TestSetupWritesWhatThePersonAllows(t *testing.T) {
	r, _ := policyRig(t, map[string]string{"net": " YES \n", "extraRoots": "~/work, /srv/data/../shared ,\n"})
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	want := `{"version":1,"settings":{"extraRoots":{"under":["` + filepath.Join(r.userHome, "work") + `","/srv/shared"]},"net":{"allow":["on","lan"]}}}`
	if got := policyText(t, r); got != want {
		t.Errorf("policy %s, want %s", got, want)
	}
}

// 🔴 A policy already there is the owner's: never asked again, never replaced.
func TestSetupNeverReplacesAPolicy(t *testing.T) {
	r, asked := policyRig(t, nil)
	writeFile(t, filepath.Join(r.home, PolicyFile), "mine")
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	if got := policyText(t, r); got != "mine" || len(*asked) != 0 {
		t.Errorf("policy %q after asking %q", got, *asked)
	}
	if err := writePolicy(r.home, LocalPolicy{Version: 1}); err == nil {
		t.Error("writePolicy replaced a policy")
	}
}

func TestSetupStopsBeforePairingWithoutAPolicyAnswer(t *testing.T) {
	cases := map[string]struct {
		change func(r *pluginRig)
		want   string
	}{
		"nobody answers":    {func(*pluginRig) {}, "--yes to set none"},
		"no way to ask":     {func(r *pluginRig) { r.opts.Ask = nil }, "--yes to set none"},
		"no usable folders": {func(r *pluginRig) { r.opts.Ask = func(string) (string, bool) { return "work", true } }, `"work" is not a full path`},
		"folders unanswered": {func(r *pluginRig) {
			r.opts.Ask = func(p string) (string, bool) { return "", strings.Contains(p, "net") }
		}, "--yes to set none"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r, _ := policyRig(t, nil)
			c.change(r)
			if code := r.run(); code == ExitOK {
				t.Fatalf("setup went on:\n%s", r.out)
			}
			if !strings.Contains(r.out.String(), c.want) {
				t.Errorf("no %q in:\n%s", c.want, r.out)
			}
			r.assertNothingSpent()
		})
	}
}

// Ctrl-C does not end the wait for a line: what is typed after it is no answer.
func TestSetupWritesNoPolicyOnceInterrupted(t *testing.T) {
	r, _ := policyRig(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.opts.Ask = func(string) (string, bool) { cancel(); return "", true }
	r.writeSource()
	if code := Run(ctx, r.opts, r.out); code != ExitFailed || !strings.Contains(r.out.String(), "interrupted") {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	r.assertNothingSpent()
}

// fullDisk is a file whose every write fails.
type fullDisk struct{}

func (fullDisk) Write([]byte) (int, error) { return 0, errors.New("no space left") }
func (fullDisk) Close() error              { return nil }

func TestAHalfWrittenPolicyIsRemoved(t *testing.T) {
	path := filepath.Join(t.TempDir(), PolicyFile)
	writeFile(t, path, "{")
	if err := finishPolicy(fullDisk{}, path, []byte("{}")); err == nil {
		t.Fatal("a failed write passed")
	}
	if _, err := os.Lstat(path); err == nil {
		t.Error("the half-written policy was left for the next setup to keep")
	}
}

func TestSetupWritesNoPolicyUnasked(t *testing.T) {
	for name, c := range map[string]struct {
		change func(r *pluginRig)
		want   string
	}{
		"--yes":     {func(r *pluginRig) { r.opts.AssumeYes = true }, "no local policy set (--yes)"},
		"--dry-run": {func(r *pluginRig) { r.opts.DryRun = true }, "would ask what the agent's page may set"},
	} {
		t.Run(name, func(t *testing.T) {
			r, asked := policyRig(t, nil)
			c.change(r)
			if code := r.run(); code != ExitOK {
				t.Fatalf("exit %d:\n%s", code, r.out)
			}
			if _, err := os.Lstat(filepath.Join(r.home, PolicyFile)); err == nil || len(*asked) != 0 {
				t.Errorf("asked %q; the policy exists: %v", *asked, err == nil)
			}
			if !strings.Contains(r.out.String(), c.want) {
				t.Errorf("no %q in:\n%s", c.want, r.out)
			}
		})
	}
	t.Run("a plugin with nothing to cap", func(t *testing.T) {
		r, asked := policyRig(t, nil)
		r.manifest["settings"] = []any{}
		if code := r.run(); code != ExitOK || len(*asked) != 0 {
			t.Fatalf("exit %d, asked %q:\n%s", code, *asked, r.out)
		}
	})
}
