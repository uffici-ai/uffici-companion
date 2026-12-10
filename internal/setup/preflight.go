package setup

import (
	"fmt"
	"os"
	"path/filepath"
)

// harnessHome resolves where a version 1 plugin goes: the explicit home, else
// the manifest's home variable, else its default. installPlugin and the
// preflight resolve it the same way.
func harnessHome(m Manifest, explicit string, env func(string) string, userHome string) (string, error) {
	home := explicit
	if home == "" {
		home = env(m.HomeEnv)
	}
	if home == "" {
		home = expandHome(m.DefaultHome, userHome)
	}
	if !filepath.IsAbs(home) {
		return "", fmt.Errorf("the harness home %q is not an absolute path — set --harness-home or %s to one", home, m.HomeEnv)
	}
	return home, nil
}

// harnessToolsOnPath checks every harness tool a version 1 manifest runs is on
// the PATH, so a missing tool fails before anything is removed or written.
func harnessToolsOnPath(m Manifest, lookPath func(string) (string, error), harness string) error {
	for _, argv := range [][]string{m.Enable, m.ConfigSet, m.EnvPath} {
		if len(argv) == 0 {
			continue
		}
		if _, err := lookPath(argv[0]); err != nil {
			return fmt.Errorf("%s is not on the PATH — install %s first, or run this from the environment that has it", argv[0], harness)
		}
	}
	return nil
}

// installedManifest reads the manifest of the version 1 plugin the record
// points at; false when there is none, or it no longer parses.
func installedManifest(record Record) (Manifest, bool) {
	if record.HarnessHome == "" || record.PluginDir == "" {
		return Manifest{}, false
	}
	raw, err := os.ReadFile(filepath.Join(record.HarnessHome, filepath.FromSlash(record.PluginDir), ManifestFile))
	if err != nil {
		return Manifest{}, false
	}
	m, err := ParseManifest(raw)
	if err != nil {
		return Manifest{}, false
	}
	return m, true
}

// pluginPreflight checks, BEFORE the companion moves or the machine pairs, what
// the plugin step will need and the running binary can read safely (#3542):
// for a version 1 plugin, the harness home and every harness tool of the
// INSTALLED plugin's manifest; for a plugin that is its own process, that every
// recorded tool is still where setup found it. The plugin step still makes the
// authoritative check against the target release's manifest — this one only
// keeps a refusal there from arriving after the companion was swapped. No
// installed plugin to read is no refusal: there is nothing to go by.
func pluginPreflight(record Record, explicitHome string, env func(string) string, userHome string, lookPath func(string) (string, error)) error {
	if record.IsPluginProcess() {
		for _, tool := range record.Requires {
			if _, err := os.Lstat(tool.Path); err != nil {
				return fmt.Errorf("%s is gone from %s — run uffici setup again", tool.Tool, tool.Path)
			}
		}
		return nil
	}
	m, ok := installedManifest(record)
	if !ok {
		return nil
	}
	if _, err := harnessHome(m, NonEmpty(explicitHome, record.HarnessHome), env, userHome); err != nil {
		return err
	}
	return harnessToolsOnPath(m, lookPath, record.Harness)
}
