// Package created marks the directories the companion creates (#3427): each
// holds a `.uffici-created` file naming the real path of the home it was
// created for, and `uffici uninstall` removes a directory only when its marker
// names the home being removed. A directory without one is a person's, and is
// left.
package created

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Marker is the file's name.
const Marker = ".uffici-created"

// maxMarkerBytes bounds a marker's read: a path, never more.
const maxMarkerBytes = 4096

// HomeID is what a marker holds for home: its real path, or its clean absolute
// path when it does not resolve.
func HomeID(home string) string {
	abs, err := filepath.Abs(home)
	if err != nil {
		abs = home
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return filepath.Clean(abs)
}

// Mark writes dir's marker for home: a temporary file renamed into place, mode
// 0600, so a marker is never half written.
func Mark(dir, home string) error {
	temp, err := os.CreateTemp(dir, Marker+".*")
	if err != nil {
		return err
	}
	name := temp.Name()
	_, werr := temp.WriteString(HomeID(home) + "\n")
	cerr := temp.Close()
	if err := errors.Join(werr, cerr, os.Chmod(name, 0o600)); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, filepath.Join(dir, Marker)); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// MkdirAll creates dir and its missing parents, and marks every directory it
// created that is the home, inside the home, or dir itself — never a parent it
// created outside the home. An empty home marks nothing.
func MkdirAll(dir string, perm fs.FileMode, home string) error {
	if home == "" {
		return os.MkdirAll(dir, perm)
	}
	missing, err := missingFrom(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, perm); err != nil {
		return err
	}
	homeAbs := filepath.Clean(absolute(home))
	target := filepath.Clean(absolute(dir))
	for _, path := range missing {
		if path != target && !Within(path, homeAbs) {
			continue
		}
		if err := Mark(path, home); err != nil {
			return err
		}
	}
	return nil
}

// Names reports whether dir is a real directory, not a link, whose marker names
// home.
func Names(dir, home string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	marker := filepath.Join(dir, Marker)
	minfo, err := os.Lstat(marker)
	if err != nil || !minfo.Mode().IsRegular() || minfo.Size() > maxMarkerBytes {
		return false
	}
	raw, err := os.ReadFile(marker)
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(raw)) == HomeID(home)
}

// Backfill marks dir for home when it has no marker and holds nothing but the
// marker and the names allowed says the companion itself puts there (#3427
// requirement 5). It answers whether dir is marked for home afterwards. A link,
// a missing directory or a directory holding anything else is never marked.
func Backfill(dir, home string, allowed func(name string) bool) bool {
	if Names(dir, home) {
		return true
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	if _, err := os.Lstat(filepath.Join(dir, Marker)); err == nil {
		// Another home's marker: never taken over.
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !allowed(entry.Name()) {
			return false
		}
	}
	return Mark(dir, home) == nil
}

// missingFrom is every directory on dir's path that does not exist yet, the
// outermost first.
func missingFrom(dir string) ([]string, error) {
	var missing []string
	path := filepath.Clean(absolute(dir))
	for {
		_, err := os.Lstat(path)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		missing = append([]string{path}, missing...)
		parent := filepath.Dir(path)
		if parent == path {
			break
		}
		path = parent
	}
	return missing, nil
}

// Within reports whether path is base or lies under it, lexically — the one
// containment test of the companion's homes and workspaces.
func Within(path, base string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func absolute(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}
