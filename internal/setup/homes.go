package setup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/uffici-ai/uffici-companion/internal/created"
)

// The directories a version 2 plugin lives in, under the companion's home
// (#3254 requirement 7).
const (
	PluginsDir    = "plugins"
	PluginDataDir = "plugin-data"
	// DevPluginVersion names the directory of a plugin set up from a local
	// folder by a development build.
	DevPluginVersion = "dev"
	// PluginSourceRelease and PluginSourceDir are where a plugin came from.
	PluginSourceRelease = "release"
	PluginSourceDir     = "dir"
)

// PluginHomes are a version 2 plugin's directories.
type PluginHomes struct {
	ID           string
	Root         string // plugins/<id>
	DataDir      string // plugin-data/<id>
	InstanceHome string
	Workspace    string
}

// PluginID is `<manifest name>-<kind>`.
func PluginID(name, kind string) string { return name + "-" + kind }

// pluginHomes lays out a plugin's directories under home.
func pluginHomes(home, name, kind, instanceHome, workspace string) PluginHomes {
	id := PluginID(name, kind)
	return PluginHomes{
		ID: id, Root: filepath.Join(home, PluginsDir, id), DataDir: filepath.Join(home, PluginDataDir, id),
		InstanceHome: filepath.Join(home, filepath.FromSlash(instanceHome)), Workspace: workspace,
	}
}

// Version is the directory of one version.
func (h PluginHomes) Version(version string) string { return filepath.Join(h.Root, version) }

// checkInstanceHome holds the instance home inside the companion's home and
// outside the plugins, the plugins' data and the workspace — through links
// (#3254 requirement 7).
func checkInstanceHome(home string, h PluginHomes) error {
	realHome, err := realPath(home)
	if err != nil {
		return err
	}
	instance, err := realPath(h.InstanceHome)
	if err != nil {
		return err
	}
	if !under(instance, realHome) || instance == realHome {
		return fmt.Errorf("the plugin's instanceHome resolves to %s, outside the companion's home %s — refusing it", instance, realHome)
	}
	for _, reserved := range []string{filepath.Join(home, PluginsDir), filepath.Join(home, PluginDataDir), h.Workspace} {
		if reserved == "" {
			continue
		}
		resolved, err := realPath(reserved)
		if err != nil {
			return err
		}
		if under(instance, resolved) || under(resolved, instance) {
			return fmt.Errorf("the plugin's instanceHome %s overlaps %s — refusing it", instance, resolved)
		}
	}
	return nil
}

// checkRefusedHomes refuses when any of paths, through links, equals or sits
// under any listed directory, through links (#3254 requirement 43). The
// companion knows no reason for a path: the list is the plugin's statement.
func checkRefusedHomes(listed []string, paths map[string]string) error {
	for _, dir := range listed {
		realDir, err := realPath(dir)
		if err != nil {
			return err
		}
		for _, label := range sortedKeys(paths) {
			resolved, err := realPath(paths[label])
			if err != nil {
				return err
			}
			if under(resolved, realDir) {
				return fmt.Errorf("the %s %s sits under %s, where this plugin's harness must not keep its files — choose another home (--home)", label, paths[label], dir)
			}
		}
	}
	return nil
}

// under reports whether path equals dir or sits beneath it.
func under(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// realPath resolves path through links, also when it does not exist yet: its
// nearest existing ancestor is resolved and the rest appended.
func realPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var rest []string
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			return filepath.Join(append([]string{resolved}, rest...)...), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("resolving %s: %w", path, err)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", fmt.Errorf("resolving %s: %w", path, err)
		}
		rest = append([]string{filepath.Base(path)}, rest...)
		path = parent
	}
}

// mkdirPrivate creates dir and its parents, marking what it created for the
// companion's home (#3427), and holds dir itself to 0700.
func mkdirPrivate(dir, home string) error {
	if err := created.MkdirAll(dir, 0o700, home); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}
