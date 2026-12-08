// Package statedir is the companion's ONE place for its own small, non-secret
// state (#3254 requirement 39): `$UFFICI_HOME/state/`, mode 0700, every file
// 0600 and written whole — to a temporary file in the same directory, then
// renamed over the old one — so a reader never sees half a file.
//
// The plugin's last status report (#3255), the plugin process's state and the
// platform's feature list (#3420) live here; the organization marker joins
// them with the companion's reconcile (#3427).
package statedir

import (
	"errors"
	"os"
	"path/filepath"
)

// Dir is the state directory's name under `$UFFICI_HOME`.
const Dir = "state"

// Path is the state directory of a companion home.
func Path(home string) string { return filepath.Join(home, Dir) }

// WriteFile writes raw to dir/name: the directory created 0700, the file 0600,
// through a temporary file renamed into place.
func WriteFile(dir, name string, raw []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	if err := temp.Chmod(0o600); err != nil {
		_ = temp.Close()
		return err
	}
	if _, err := temp.Write(raw); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), filepath.Join(dir, name))
}

// ReadFile reads dir/name; absent answers (nil, false, nil).
func ReadFile(dir, name string) ([]byte, bool, error) {
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

// Remove deletes dir/name; absent is no error.
func Remove(dir, name string) error {
	if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
