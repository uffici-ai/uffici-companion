//go:build unix

package setup

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestVersionTwoManifestAcceptsTheFullShape(t *testing.T) {
	m, err := ParseManifest(mustJSON(t, v2Manifest()))
	if err != nil {
		t.Fatal(err)
	}
	if m.ManifestVersion != 2 || len(m.Settings) != 2 || m.Run == nil || !m.ConfinesCommands {
		t.Errorf("parsed %+v", m)
	}
	minimal := v2Manifest()
	for _, key := range []string{"signIn", "doctor", "uninstall", "signInNotice", "signInCommandHint", "confinesCommands", "denyRoots", "settings"} {
		delete(minimal, key)
	}
	minimal["requires"], minimal["install"] = []any{}, []any{}
	minimal["run"] = map[string]any{"command": []any{"${pluginDir}/bin/plugin"}, "env": map[string]any{}, "passEnv": []any{}}
	if _, err := ParseManifest(mustJSON(t, minimal)); err != nil {
		t.Errorf("the minimal manifest: %v", err)
	}
}

func TestVersionTwoManifestRefusals(t *testing.T) {
	setting := func(m map[string]any) map[string]any { return m["settings"].([]any)[0].(map[string]any) }
	pathSetting := func(m map[string]any) map[string]any { return m["settings"].([]any)[1].(map[string]any) }
	run := func(m map[string]any) map[string]any { return m["run"].(map[string]any) }
	long := "/" + strings.Repeat("a", 512)
	cases := map[string]func(m map[string]any){
		"an unknown key":                       func(m map[string]any) { m["surprise"] = true },
		"a version 1 key":                      func(m map[string]any) { m["pluginDir"] = "plugins/x" },
		"no run step":                          func(m map[string]any) { delete(m, "run") },
		"no notice":                            func(m map[string]any) { delete(m, "notice") },
		"a setting that does not restart":      func(m map[string]any) { setting(m)["restart"] = false },
		"a path setting that does not restart": func(m map[string]any) { pathSetting(m)["restart"] = false },
		"a setting without restart":            func(m map[string]any) { delete(setting(m), "restart") },
		"a null default":                       func(m map[string]any) { setting(m)["default"] = nil },
		"an extra key on a setting":            func(m map[string]any) { setting(m)["label"] = "Network" },
		"a setting of an unknown type":         func(m map[string]any) { setting(m)["type"] = "number" },
		"a setting in an unknown group":        func(m map[string]any) { setting(m)["group"] = "secret" },
		"an enum default outside its values":   func(m map[string]any) { setting(m)["default"] = "maybe" },
		"an enum with repeated values":         func(m map[string]any) { setting(m)["values"] = []any{"on", "on"} },
		"an enum value with a space":           func(m map[string]any) { setting(m)["values"] = []any{"on", "o n"} },
		"a setting declared twice":             func(m map[string]any) { pathSetting(m)["key"] = "sandbox.network" },
		"a path list default over its bound":   func(m map[string]any) { pathSetting(m)["default"] = []any{"/a", "/b", "/c"} },
		"a path list bound over eight":         func(m map[string]any) { pathSetting(m)["maxItems"] = 9 },
		"a relative default path":              func(m map[string]any) { pathSetting(m)["default"] = []any{"rel"} },
		"a default path too long":              func(m map[string]any) { pathSetting(m)["default"] = []any{long} },
		"a run.env PATH":                       func(m map[string]any) { run(m)["env"] = map[string]any{"PATH": "/x"} },
		"a run.env of the companion's":         func(m map[string]any) { run(m)["env"] = map[string]any{"UFFICI_WIRE_SOCKET": "/x"} },
		"a run.env of a passed name":           func(m map[string]any) { run(m)["env"] = map[string]any{"LANG": "C"} },
		"a run.env lower-case name":            func(m map[string]any) { run(m)["env"] = map[string]any{"lower": "x"} },
		"a passEnv off the list":               func(m map[string]any) { run(m)["passEnv"] = []any{"AWS_SECRET_ACCESS_KEY"} },
		"a passEnv twice":                      func(m map[string]any) { run(m)["passEnv"] = []any{"LANG", "LANG"} },
		"a preflight with ${dataDir}":          func(m map[string]any) { m["preflight"] = map[string]any{"command": []any{"kit", "${dataDir}"}} },
		"an unknown placeholder":               func(m map[string]any) { run(m)["command"] = []any{"kit", "${secret}"} },
		"a hint with an unknown placeholder":   func(m map[string]any) { m["signInCommandHint"] = []any{"kit ${nope}"} },
		"a first word not required":            func(m map[string]any) { run(m)["command"] = []any{"sh", "-c", "x"} },
		"a first word leaving the plugin":      func(m map[string]any) { run(m)["command"] = []any{"${pluginDir}/../x"} },
		"a first word with an empty segment":   func(m map[string]any) { run(m)["command"] = []any{"${pluginDir}//x"} },
		"a first word that is a placeholder":   func(m map[string]any) { run(m)["command"] = []any{"${pluginDir}/${dataDir}"} },
		"an empty command":                     func(m map[string]any) { run(m)["command"] = []any{} },
		"a tool required twice":                func(m map[string]any) { m["requires"] = append(m["requires"].([]any), m["requires"].([]any)[0]) },
		"a failure code out of range": func(m map[string]any) {
			m["signIn"] = map[string]any{"command": []any{"kit"}, "failures": map[string]any{"0": "x"}}
		},
		"an instance home leaving":              func(m map[string]any) { m["instanceHome"] = "../x" },
		"a refused home that is relative":       func(m map[string]any) { m["refuseHomeUnder"] = map[string]any{"linux": []any{"rel"}} },
		"a deny root outside the person's home": func(m map[string]any) { m["denyRoots"] = []any{"/etc"} },
		"a sign-in hint too long":               func(m map[string]any) { m["signInCommandHint"] = []any{"a", "b", "c", "d", "e"} },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			m := v2Manifest()
			change(m)
			if _, err := ParseManifest(mustJSON(t, m)); err == nil {
				t.Errorf("accepted")
			}
		})
	}
}

func TestStepEnvIsBuiltFromNothing(t *testing.T) {
	t.Setenv("UFFICI_LEAK_PROBE", "from the companion's own environment")
	person := map[string]string{
		"LANG": "C.UTF-8", "TZ": "UTC", "AWS_SECRET_ACCESS_KEY": "x", "DISPLAY": ":0", "SSH_CONNECTION": "",
		"HOME": "/persons/home", "UFFICI_LEAK_PROBE": "y",
	}
	facts := StepFacts{
		Tools:   []RecordedTool{{Tool: "kit", Path: "/opt/kit/bin/kit"}, {Tool: "other", Path: "/opt/kit/bin/other"}},
		PassEnv: []string{"LANG", "TZ", "AWS_SECRET_ACCESS_KEY"}, Env: func(k string) string { return person[k] },
		GOOS: "linux", DataDir: "/d", InstanceHome: "/i", WireSocket: "/s/wire", WireTokenFile: "/t", SocketDir: "/s",
		RunEnv: map[string]string{"KIT_MODE": "x"}, TempHome: "/tmp/h",
	}
	base := []string{"PATH", "HOME", "LANG", "TZ"}
	want := map[StepKind][]string{
		StepPreflight: base,
		StepProbe:     base,
		StepInstall:   append(slices.Clone(base), EnvPluginData, EnvInstanceHome, "KIT_MODE"),
		StepDoctor:    append(slices.Clone(base), EnvPluginData, EnvInstanceHome, "KIT_MODE"),
		StepSignIn:    append(slices.Clone(base), EnvPluginData, EnvInstanceHome, "KIT_MODE", EnvLocalDisplay),
		StepRun:       append(slices.Clone(base), EnvPluginData, EnvInstanceHome, "KIT_MODE", EnvWireSocket, EnvWireTokenFile, EnvSocketDir),
	}
	for kind, names := range want {
		env := map[string]string{}
		for _, kv := range StepEnv(kind, facts) {
			k, v, _ := strings.Cut(kv, "=")
			env[k] = v
		}
		got := envNames(env)
		slices.Sort(names)
		if !slices.Equal(got, names) {
			t.Errorf("%s: %v, want %v", kind, got, names)
		}
		if env["PATH"] != "/opt/kit/bin:/usr/bin:/bin" {
			t.Errorf("%s: PATH %q", kind, env["PATH"])
		}
		small := kind == StepPreflight || kind == StepProbe
		if (small && env["HOME"] != "/tmp/h") || (!small && env["HOME"] != "/d/home") {
			t.Errorf("%s: HOME %q", kind, env["HOME"])
		}
	}
	facts.PassEnv = append(facts.PassEnv, "HOME")
	for _, kv := range StepEnv(StepInstall, facts) {
		if kv == "HOME=/persons/home" {
			return
		}
	}
	t.Errorf("a passed HOME was not the person's")
}

func TestLocalDisplay(t *testing.T) {
	for _, c := range []struct {
		goos string
		env  map[string]string
		want bool
	}{
		{"darwin", nil, true},
		{"darwin", map[string]string{"SSH_CONNECTION": "1 2 3 4"}, false},
		{"darwin", map[string]string{"SSH_TTY": "/dev/ttys1"}, false},
		{"linux", nil, false},
		{"linux", map[string]string{"DISPLAY": ":0"}, true},
		{"linux", map[string]string{"WAYLAND_DISPLAY": "wayland-0"}, true},
		{"linux", map[string]string{"DISPLAY": ":0", "SSH_CONNECTION": "x"}, false},
		{"windows", map[string]string{"DISPLAY": ":0"}, false},
	} {
		if got := localDisplay(c.goos, func(k string) string { return c.env[k] }); got != c.want {
			t.Errorf("%s %v: %v", c.goos, c.env, got)
		}
	}
	if localDisplay("darwin", nil) {
		t.Errorf("no environment reads as local")
	}
}

func TestStepsSeeOnlyTheirOwnEnvironment(t *testing.T) {
	t.Setenv("UFFICI_LEAK_PROBE", "from the companion's own environment")
	r := newPluginRig(t)
	terminal, _ := pipeTerminal(t)
	r.opts.SignInTerminal = terminal
	r.manifest["preflight"] = map[string]any{"command": []any{"kit", "dumpenv", filepath.Join(r.userHome, "preflight.env")}}
	writeFile(t, filepath.Join(r.toolDir, "kit.dumpenv"), "")
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	allowed := []string{"PATH", "HOME", "LANG", EnvPluginData, EnvInstanceHome, EnvLocalDisplay, "KIT_MODE"}
	for _, file := range []string{
		filepath.Join(r.userHome, "preflight.env"), filepath.Join(r.toolDir, "kit.env"),
		filepath.Join(r.homes().DataDir, "install.env"), filepath.Join(r.homes().DataDir, "signin.env"),
	} {
		env := readEnv(t, file)
		for name := range env {
			if !slices.Contains(allowed, name) {
				t.Errorf("%s holds %s", filepath.Base(file), name)
			}
		}
		if env["HOME"] == "/the/persons/home" || env["PATH"] == "/the/persons/path" {
			t.Errorf("%s holds the person's own HOME or PATH", filepath.Base(file))
		}
	}
}

// The plugin options a setup was given are recorded and reach the plugin's
// install and sign-in steps as one variable; the companion reads none of them.
func TestPluginOptionsAreRecordedAndPassedToThePluginsSteps(t *testing.T) {
	r := newPluginRig(t)
	terminal, _ := pipeTerminal(t)
	r.opts.SignInTerminal = terminal
	r.opts.PluginOptions = "claude-plan"
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	if got := r.record().PluginOptions; got != "claude-plan" {
		t.Fatalf("recorded %q", got)
	}
	for _, file := range []string{"install.env", "signin.env"} {
		if got := readEnv(t, filepath.Join(r.homes().DataDir, file))[EnvPluginOptions]; got != "claude-plan" {
			t.Errorf("%s: %s=%q", file, EnvPluginOptions, got)
		}
	}
}

func TestSignInCommand(t *testing.T) {
	t.Setenv("UFFICI_LEAK_PROBE", "from the companion's own environment")
	r := newPluginRig(t)
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	sign := func(opts SignInOptions) (int, string) {
		var out strings.Builder
		opts.CompanionHome, opts.Env, opts.GOOS = r.home, r.opts.Env, r.opts.GOOS
		code := SignIn(context.Background(), opts, &out)
		return code, out.String()
	}
	if code, out := sign(SignInOptions{PrintCommand: true}); code != ExitOK || out != "kit login --home "+r.homes().InstanceHome+"\n" {
		t.Errorf("print-command: %d %q", code, out)
	}
	if code, out := sign(SignInOptions{}); code != ExitConfig || !strings.Contains(out, "needs your terminal") {
		t.Errorf("no terminal: %d %q", code, out)
	}
	terminal, read := pipeTerminal(t)
	if code, out := sign(SignInOptions{Terminal: terminal}); code != ExitOK || !strings.Contains(out, "signed in") {
		t.Errorf("signed in: %d %q", code, out)
	}
	if !strings.Contains(read(), "Sign in to the example harness now.") {
		t.Errorf("no sign-in notice on the terminal")
	}
	// 🔴 #3254 requirement 33: `uffici sign-in` runs the step in the step's
	// environment, never the companion's own.
	allowed := []string{"PATH", "HOME", "LANG", EnvPluginData, EnvInstanceHome, EnvLocalDisplay, "KIT_MODE"}
	for name := range readEnv(t, filepath.Join(r.homes().DataDir, "signin.env")) {
		if !slices.Contains(allowed, name) {
			t.Errorf("uffici sign-in's step saw %s", name)
		}
	}

	record := r.record()
	record.SignInStep = &PluginStep{Command: []string{"kit", "exit", "7"}}
	must(t, WriteRecord(r.home, record))
	if code, _ := sign(SignInOptions{Terminal: terminal}); code != 7 {
		t.Errorf("a failed step exits %d, want its code", code)
	}
	record.SignInStep, record.SignInCommandHint = nil, nil
	must(t, WriteRecord(r.home, record))
	if code, out := sign(SignInOptions{Terminal: terminal}); code != ExitFailed || !strings.Contains(out, "no sign-in step") {
		t.Errorf("no step: %d %q", code, out)
	}
	if code, out := sign(SignInOptions{PrintCommand: true}); code != ExitFailed || !strings.Contains(out, "declares no command") {
		t.Errorf("no hint: %d %q", code, out)
	}
	record.SignInStep = &PluginStep{Command: []string{"kit"}}
	record.PluginPath = filepath.Join(r.home, "gone")
	must(t, WriteRecord(r.home, record))
	if code, out := sign(SignInOptions{Terminal: terminal}); code != ExitFailed || !strings.Contains(out, "run uffici setup again") {
		t.Errorf("no manifest: %d %q", code, out)
	}
	must(t, WriteRecord(r.home, Record{Harness: "example"}))
	if code, out := sign(SignInOptions{Terminal: terminal}); code != ExitFailed || !strings.Contains(out, "nothing to sign in") {
		t.Errorf("version 1: %d %q", code, out)
	}
	must(t, os.WriteFile(filepath.Join(r.home, RecordFile), []byte("{"), 0o600))
	if code, _ := sign(SignInOptions{}); code != ExitFailed {
		t.Errorf("a broken record: %d", code)
	}

}

func TestReadRecordHoldsAVersionTwoRecordToItsRules(t *testing.T) {
	good := func() Record {
		return Record{
			ManifestVersion: 2, Harness: "example", Plugin: "kit", PluginSource: PluginSourceRelease,
			PluginPath: "/h/plugins/x/1", DataDir: "/h/plugin-data/x", InstanceHome: "/h/instances/kit",
			RunStep: &PluginStep{Command: []string{"/h/plugins/x/1/bin/plugin"}}, PluginFacts: &PluginFacts{},
		}
	}
	for name, change := range map[string]func(r *Record){
		"an unknown version":   func(r *Record) { r.ManifestVersion = 3 },
		"no plugin":            func(r *Record) { r.Plugin = "" },
		"no kind":              func(r *Record) { r.Harness = "" },
		"a relative path":      func(r *Record) { r.DataDir = "plugin-data" },
		"an unknown source":    func(r *Record) { r.PluginSource = "web" },
		"no run step":          func(r *Record) { r.RunStep = nil },
		"a relative workspace": func(r *Record) { r.Workspace = "ws" },
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			record := good()
			change(&record)
			must(t, WriteRecord(home, record))
			if _, err := ReadRecord(home); err == nil {
				t.Errorf("read back")
			}
		})
	}
	home := t.TempDir()
	must(t, WriteRecord(home, good()))
	if record, err := ReadRecord(home); err != nil || !record.IsPluginProcess() {
		t.Errorf("a good record: %v", err)
	}
}

func TestInstanceHomeAndRefusedHomes(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	must(t, os.MkdirAll(home, 0o700))
	ws := filepath.Join(home, "workspace")
	for name, c := range map[string]struct {
		instance string
		ok       bool
	}{
		"inside":            {"instances/kit", true},
		"the home itself":   {".", false},
		"under the data":    {"plugin-data/kit", false},
		"above the plugins": {"plugins/..", false},
	} {
		h := pluginHomes(home, "uffici-for-kit", "example", c.instance, ws)
		if err := checkInstanceHome(home, h); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := checkRefusedHomes([]string{"/nowhere/at/all"}, map[string]string{"home": home}); err != nil {
		t.Errorf("an absent listed directory refused: %v", err)
	}
	if err := checkRefusedHomes([]string{home}, map[string]string{"home": filepath.Join(home, "deeper", "still")}); err == nil {
		t.Errorf("a path under a listed directory, not yet made, was accepted")
	}
	if refusals := (&HomeRefusals{Linux: []string{"/l"}, Darwin: []string{"/d"}}); refusals.For("windows") != nil || refusals.For("linux")[0] != "/l" || (*HomeRefusals)(nil).For("linux") != nil {
		t.Errorf("another system has refusals")
	}
	if got := workspaceOf(home, func(string) string { return "/ws" }); got != "/ws" {
		t.Errorf("workspaceOf %s", got)
	}
	if requirementOf(Manifest{}, "x").Tool != "" {
		t.Errorf("requirementOf")
	}
}
