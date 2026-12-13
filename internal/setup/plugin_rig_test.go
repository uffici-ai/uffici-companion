//go:build unix

package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

// scriptedPath is the scripted program every version 2 test runs as a plugin
// and as a required tool: built once, from internal/testdata/scripted.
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

func copyFile(t *testing.T, src, dst string, mode os.FileMode) {
	t.Helper()
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, raw, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dst, mode); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// v2Manifest is a version 2 manifest for the scripted plugin `kit`, for the
// kind `example`, every optional step present.
func v2Manifest() map[string]any {
	return map[string]any{
		"manifestVersion": 2, "harness": "example", "name": "uffici-for-kit", "version": "1.0.0",
		"requires":  []any{map[string]any{"tool": "kit", "minVersion": "2.0", "versionArgv": []any{"--version"}}},
		"install":   []any{map[string]any{"command": []any{"kit", "dumpenv", "${dataDir}/install.env"}}},
		"signIn":    map[string]any{"command": []any{"kit", "dumpenv", "${dataDir}/signin.env"}},
		"doctor":    map[string]any{"command": []any{"kit", "dumpenv", "${dataDir}/doctor.env"}},
		"uninstall": map[string]any{"command": []any{"kit", "dumpenv", "${dataDir}/uninstall.env"}},
		"run": map[string]any{
			"command": []any{"${pluginDir}/bin/plugin", "plugin"},
			"env":     map[string]any{"KIT_MODE": "companion ${instanceHome}"},
			"passEnv": []any{"LANG"},
		},
		"signInNotice":      "SIGNIN.txt",
		"signInCommandHint": []any{"kit login --home ${instanceHome}"},
		"notice":            "NOTICE.txt",
		"instanceHome":      "instances/kit",
		"confinesCommands":  true,
		"denyRoots":         []any{"~/.kit"},
		"settings": []any{
			map[string]any{"key": "sandbox.network", "type": "enum", "values": []any{"on", "off"}, "default": "off", "group": "general", "restart": true},
			map[string]any{"key": "extraRoots", "type": "pathList", "maxItems": 2, "default": []any{"/srv/data"}, "group": "advanced", "restart": true},
		},
	}
}

// orderRunner is a service Runner that notes, at each call, whether the
// record existed — the order guard of requirement 36.
type orderRunner struct {
	*recorder
	home   string
	events *[]string
}

func (o orderRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	_, err := os.Stat(filepath.Join(o.home, RecordFile))
	*o.events = append(*o.events, fmt.Sprintf("service record=%v", err == nil))
	return o.recorder.Run(ctx, name, args...)
}

func (o orderRunner) Stdout(ctx context.Context, name string, args ...string) (string, error) {
	return o.Run(ctx, name, args...)
}

// pluginRig is one version 2 setup against temporary homes, a scripted tool on
// a private search path, and a stand-in pairing and service.
type pluginRig struct {
	t        *testing.T
	opts     Options
	out      *bytes.Buffer
	runner   *recorder
	events   []string
	home     string
	userHome string
	toolDir  string
	src      string
	manifest map[string]any
	env      map[string]string
	behave   map[string]any
	// afterWrite changes the source after it was written; preexisting says
	// the test made the home itself.
	afterWrite  func()
	preexisting bool
}

func newPluginRig(t *testing.T) *pluginRig {
	t.Helper()
	root := t.TempDir()
	r := &pluginRig{
		t: t, out: &bytes.Buffer{}, runner: &recorder{answers: map[string]string{}, fail: map[string]bool{}},
		userHome: filepath.Join(root, "user"), toolDir: filepath.Join(root, "tools"), src: filepath.Join(root, "src"),
		manifest: v2Manifest(), behave: map[string]any{"hello": true},
		env: map[string]string{
			"LANG": "en_US.UTF-8", "UFFICI_EXTRA": "leak", "AWS_SECRET_ACCESS_KEY": "secret-shaped-value",
			"OUTSIDE_LIST": "x", "HOME": "/the/persons/home", "PATH": "/the/persons/path",
		},
	}
	r.home = filepath.Join(r.userHome, ".uffici")
	if err := os.MkdirAll(r.userHome, 0o755); err != nil {
		t.Fatal(err)
	}
	r.installTool("kit", "2.3.1")
	r.opts = Options{
		Plugin: "kit", Harness: "example", PluginDir: r.src, DevBuild: true,
		GatewayURL: "https://agents.example", AssumeYes: true, DefaultHome: r.home,
		GOOS: runtime.GOOS, UserHome: r.userHome, CompanionHome: r.home, Binary: "/opt/uffici", UID: "1000",
		Env: func(key string) string { return r.env[key] },
		LookPath: func(name string) (string, error) {
			path := filepath.Join(r.toolDir, name)
			if _, err := os.Stat(path); err != nil {
				return "", errors.New("not found")
			}
			return path, nil
		},
		Runner:  orderRunner{recorder: r.runner, home: r.home, events: &r.events},
		Release: func(string) Release { t.Fatal("a folder setup fetched a release"); return Release{} },
		Gateway: noGatewayVersion,
		Pair:    func(context.Context) int { r.events = append(r.events, "pair"); return ExitOK },
		Doctor:  func(context.Context) int { r.events = append(r.events, "doctor"); return ExitOK },
	}
	return r
}

// installTool puts the scripted program on the private search path as tool.
func (r *pluginRig) installTool(tool, version string) string {
	r.t.Helper()
	path := filepath.Join(r.toolDir, tool)
	copyFile(r.t, scriptedPath, path, 0o755)
	writeFile(r.t, path+".version", version+"\n")
	if err := os.Chmod(r.toolDir, 0o755); err != nil {
		r.t.Fatal(err)
	}
	return path
}

// writeSource writes the plugin folder from the rig's manifest and behaviour.
func (r *pluginRig) writeSource() {
	r.t.Helper()
	r.writeSourceTo(r.src)
}

func (r *pluginRig) writeSourceTo(dir string) {
	r.t.Helper()
	copyFile(r.t, scriptedPath, filepath.Join(dir, "bin", "plugin"), 0o755)
	writeFile(r.t, filepath.Join(dir, NoticesFile), "This asset carries no third-party code.\n")
	writeFile(r.t, filepath.Join(dir, "NOTICE.txt"), "Kit runs the example harness under your account.\n")
	writeFile(r.t, filepath.Join(dir, "SIGNIN.txt"), "Sign in to the example harness now.\n")
	writeFile(r.t, filepath.Join(dir, ManifestFile), string(mustJSON(r.t, r.manifest)))
	writeFile(r.t, filepath.Join(dir, "behave.json"), string(mustJSON(r.t, r.behave)))
}

func (r *pluginRig) run() int {
	r.t.Helper()
	r.writeSource()
	if r.afterWrite != nil {
		r.afterWrite()
	}
	return Run(context.Background(), r.opts, r.out)
}

func (r *pluginRig) record() Record {
	r.t.Helper()
	record, err := ReadRecord(r.home)
	if err != nil {
		r.t.Fatalf("reading the record: %v\n%s", err, r.out)
	}
	return record
}

func (r *pluginRig) homes() PluginHomes {
	return pluginHomes(r.home, "uffici-for-kit", "example", "instances/kit", filepath.Join(r.home, "workspace"))
}

// assertNothingSpent holds a refusal before pairing to what requirement 36
// promises: no pairing, no record, no service call, nothing in the home.
func (r *pluginRig) assertNothingSpent() {
	r.t.Helper()
	for _, event := range r.events {
		r.t.Errorf("a refusal before pairing still did %q\n%s", event, r.out)
	}
	if entries, err := os.ReadDir(r.home); err == nil && len(entries) > 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		r.t.Errorf("a refusal before pairing wrote %v into the home", names)
	}
}

// readEnv reads an environment a scripted step dumped.
func readEnv(t *testing.T, path string) map[string]string {
	t.Helper()
	var raw []byte
	deadline := time.Now().Add(testwait.Eventually)
	for {
		var err error
		raw, err = os.ReadFile(path)
		if err == nil || time.Now().After(deadline) {
			if err != nil {
				t.Fatalf("no environment was dumped to %s: %v", path, err)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	env := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		key, value, _ := strings.Cut(line, "=")
		env[key] = value
	}
	return env
}

func envNames(env map[string]string) []string {
	var names []string
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// recordKeys are the JSON keys of the record file, as written.
func recordKeys(t *testing.T, home string) map[string]json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(home, RecordFile))
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	return keys
}

// processAlive is whether the pid names a live process.
func processAlive(pid string) bool {
	n, err := strconv.Atoi(pid)
	if err != nil {
		return false
	}
	return syscall.Kill(n, 0) == nil
}
