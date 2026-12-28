package setup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// PluginRepoPrefix is the one spelling of a plugin repository's prefix (#3254
// requirement 32): a plugin `<p>` is released from `<prefix><p>`.
const PluginRepoPrefix = "uffici-for-"

// PluginProcessSince is the first companion release that knows manifest
// version 2, a plugin that is its own process (#3254 requirement 21): a machine
// running one never moves its companion below it.
const PluginProcessSince = "0.25.0"

// ProfilesSince is the first companion release that knows several homes on one
// machine (#3426 requirement 18): a machine with more than one home never moves
// its program below it. The release this layout ships in; moved with the train
// if that release slips.
const ProfilesSince = "0.28.0"

// NoticesFile is the third-party notices every version 2 asset carries at its
// top, beside the manifest (#3254 requirement 2). Setup checks it is there and
// not empty, and reads nothing more of it.
const NoticesFile = "THIRD-PARTY-NOTICES.txt"

// PluginStep is one step a version 2 manifest runs: an argv and, per exit
// code, the sentence a failure prints.
type PluginStep struct {
	Command  []string          `json:"command"`
	Env      map[string]string `json:"env,omitempty"`
	Failures map[string]string `json:"failures,omitempty"`
}

// Requirement is a program a version 2 plugin needs on the machine.
type Requirement struct {
	Tool        string   `json:"tool"`
	MinVersion  string   `json:"minVersion"`
	VersionArgv []string `json:"versionArgv"`
}

// RunSpec is the plugin process.
type RunSpec struct {
	Command []string          `json:"command"`
	Env     map[string]string `json:"env"`
	PassEnv []string          `json:"passEnv"`
}

// HomeRefusals lists, per operating system, directories a home must not sit
// under (#3254 requirement 43).
type HomeRefusals struct {
	Linux  []string `json:"linux,omitempty"`
	Darwin []string `json:"darwin,omitempty"`
}

// For is the list for goos.
func (h *HomeRefusals) For(goos string) []string {
	if h == nil {
		return nil
	}
	switch goos {
	case "linux":
		return h.Linux
	case "darwin":
		return h.Darwin
	}
	return nil
}

// Setting is one harness setting a version 2 manifest declares (#3254
// requirement 45). The companion validates the declaration and interprets none.
type Setting struct {
	Key      string   `json:"key"`
	Type     string   `json:"type"`
	Values   []string `json:"values,omitempty"`
	MaxItems int      `json:"maxItems,omitempty"`
	Default  any      `json:"default"`
	Group    string   `json:"group"`
	Restart  bool     `json:"restart"`
}

// PermittedPassEnv is the companion's list of variables a manifest may pass
// through to its steps (#3254 requirement 11). Nothing else of the person's
// environment reaches a plugin.
var PermittedPassEnv = []string{
	"HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "LC_CTYPE", "TZ", "TMPDIR", "TERM",
	"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS",
}

// The placeholders a version 2 step may carry.
const (
	phPluginDir    = "pluginDir"
	phDataDir      = "dataDir"
	phInstanceHome = "instanceHome"
	phWorkspace    = "workspace"
)

var allPlaceholders = []string{phPluginDir, phDataDir, phInstanceHome, phWorkspace}

// Limits of the settings block — the schema states them too; the byte bound of
// a path is checked here, because the schema counts characters.
const (
	maxSettingPathBytes = 512
)

// validateV2 is what a version 2 manifest must hold beyond its schema: the
// placeholders each field may carry, the first word of each step, the settings'
// cross-field rules, and the run step's environment names.
func validateV2(m Manifest) error {
	if m.Run == nil {
		return fmt.Errorf("%s has no run step", ManifestFile)
	}
	tools := map[string]bool{}
	for _, r := range m.Requires {
		if tools[r.Tool] {
			return fmt.Errorf("%s requires %s twice", ManifestFile, r.Tool)
		}
		tools[r.Tool] = true
	}
	check := func(label string, argv []string, allowed []string) error {
		for _, arg := range argv {
			if err := placeholdersIn(label, arg, allowed); err != nil {
				return err
			}
		}
		return checkFirstWord(label, argv, tools)
	}
	if m.Preflight != nil {
		if err := check("preflight", m.Preflight.Command, []string{phPluginDir}); err != nil {
			return err
		}
	}
	for i, step := range m.Install {
		if err := check(fmt.Sprintf("install[%d]", i), step.Command, allPlaceholders); err != nil {
			return err
		}
	}
	for label, step := range map[string]*PluginStep{"signIn": m.SignIn, "doctor": m.Doctor, "uninstall": m.Uninstall} {
		if step != nil {
			if err := check(label, step.Command, allPlaceholders); err != nil {
				return err
			}
		}
	}
	if err := check("run", m.Run.Command, allPlaceholders); err != nil {
		return err
	}
	for name, value := range m.Run.Env {
		if name == "PATH" || slices.Contains(PermittedPassEnv, name) || strings.HasPrefix(name, "UFFICI_") {
			return fmt.Errorf("%s sets %s in run.env, which is the companion's to set or pass", ManifestFile, name)
		}
		if err := placeholdersIn("run.env "+name, value, allPlaceholders); err != nil {
			return err
		}
	}
	for _, name := range m.Run.PassEnv {
		if !slices.Contains(PermittedPassEnv, name) {
			return fmt.Errorf("%s passes %s, which is not on the companion's list (%s)", ManifestFile, name, strings.Join(PermittedPassEnv, ", "))
		}
	}
	for i, line := range m.SignInCommandHint {
		if err := placeholdersIn(fmt.Sprintf("signInCommandHint[%d]", i), line, allPlaceholders); err != nil {
			return err
		}
	}
	return validateSettings(m.Settings)
}

// placeholdersIn refuses a `${name}` in text that allowed does not hold.
func placeholdersIn(label, text string, allowed []string) error {
	for _, match := range placeholder.FindAllStringSubmatch(text, -1) {
		if !slices.Contains(allowed, match[1]) {
			return fmt.Errorf("%s uses ${%s} in %s, which this companion does not provide there (allowed: ${%s})",
				ManifestFile, match[1], label, strings.Join(allowed, "}, ${"))
		}
	}
	return nil
}

// checkFirstWord holds a step's command[0] to a `requires` tool's bare name or
// a path inside the plugin directory (#3254 requirement 8).
func checkFirstWord(label string, argv []string, tools map[string]bool) error {
	if len(argv) == 0 {
		return fmt.Errorf("%s has an empty command in %s", ManifestFile, label)
	}
	first := argv[0]
	if tools[first] {
		return nil
	}
	if rest, ok := strings.CutPrefix(first, "${"+phPluginDir+"}/"); ok && rest != "" {
		for _, segment := range strings.Split(rest, "/") {
			if segment == "" || segment == "." || segment == ".." || strings.Contains(segment, "${") {
				return fmt.Errorf("%s's %s runs %q, which is not a path inside the plugin directory", ManifestFile, label, first)
			}
		}
		return nil
	}
	return fmt.Errorf("%s's %s runs %q — a step runs a tool it requires, by its bare name, or a program under ${pluginDir}/", ManifestFile, label, first)
}

// validateSettings is the settings block's rules the schema cannot state: a key
// once, a default among the values, a path list within its own bound and every
// path within 512 bytes.
func validateSettings(settings []Setting) error {
	seen := map[string]bool{}
	for _, s := range settings {
		if seen[s.Key] {
			return fmt.Errorf("%s declares the setting %s twice", ManifestFile, s.Key)
		}
		seen[s.Key] = true
		switch s.Type {
		case "enum":
			value, ok := s.Default.(string)
			if !ok || !slices.Contains(s.Values, value) {
				return fmt.Errorf("%s gives the setting %s a default outside its values", ManifestFile, s.Key)
			}
		case "pathList":
			paths, ok := s.Default.([]any)
			if !ok || len(paths) > s.MaxItems {
				return fmt.Errorf("%s gives the setting %s a default of more than %d paths", ManifestFile, s.Key, s.MaxItems)
			}
			for _, p := range paths {
				path, _ := p.(string)
				if len(path) > maxSettingPathBytes {
					return fmt.Errorf("%s gives the setting %s a path longer than %d bytes", ManifestFile, s.Key, maxSettingPathBytes)
				}
			}
		default:
			return fmt.Errorf("%s gives the setting %s the type %q", ManifestFile, s.Key, s.Type)
		}
	}
	return nil
}

// render substitutes the placeholders of one string; validateV2 has already
// refused any other.
func render(text string, vars map[string]string) string {
	return placeholder.ReplaceAllStringFunc(text, func(match string) string {
		if v, ok := vars[placeholder.FindStringSubmatch(match)[1]]; ok {
			return v
		}
		return match
	})
}

// renderAll renders every element of argv.
func renderAll(argv []string, vars map[string]string) []string {
	out := make([]string, len(argv))
	for i, arg := range argv {
		out[i] = render(arg, vars)
	}
	return out
}

// renderStep renders a step for the record: its command and, for run, its env.
func renderStep(step *PluginStep, vars map[string]string) *PluginStep {
	if step == nil {
		return nil
	}
	return &PluginStep{Command: renderAll(step.Command, vars), Failures: step.Failures}
}

// readAssetText reads a text file the manifest names inside the asset: a
// regular file, never a link, inside the directory.
func readAssetText(dir, rel string) (string, error) {
	path := filepath.Join(dir, filepath.FromSlash(rel))
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("the plugin names %s, which is not a file in it", rel)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// checkNotices refuses a plugin directory without its third-party notices: a
// missing, empty or irregular THIRD-PARTY-NOTICES.txt (#3254 requirement 2).
func checkNotices(dir, what string) error {
	info, err := os.Lstat(filepath.Join(dir, NoticesFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("%s carries no %s at its top — a plugin states the licences of what it carries; refusing it", what, NoticesFile)
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return fmt.Errorf("%s's %s is not a regular file — refusing it", what, NoticesFile)
	case info.Size() == 0:
		return fmt.Errorf("%s's %s is empty — a plugin states the licences of what it carries, or that it carries none; refusing it", what, NoticesFile)
	}
	return nil
}
