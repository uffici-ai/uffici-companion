package app

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The workspace's owner (#3426 requirement 20): `<workspace>/.uffici/owner`
// holds the real path of the home that serves it, so a second agent's home on
// the machine pointed at the same folder refuses to start rather than read and
// write another agent's files.
const (
	ownerDir  = ".uffici"
	ownerFile = "owner"
)

// checkWorkspaceOwner refuses a workspace another home owns. A workspace that
// does not exist yet, or holds no owner, is this home's to claim.
func checkWorkspaceOwner(workspace, home string) error {
	if workspace == "" {
		return nil
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()
	raw, err := root.ReadFile(filepath.Join(ownerDir, ownerFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("the workspace's owner cannot be read (%s); this agent's home does not serve it", errorKind(err))
	}
	owner := strings.TrimSpace(string(raw))
	if owner == "" || owner == realHome(home) {
		return nil
	}
	// A home moved or deleted by hand serves nothing any more: its workspace is
	// this home's to claim, never "another agent's" forever.
	if filepath.IsAbs(owner) {
		if _, err := os.Stat(owner); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
	}
	// 🔴 Never either path in the sentence's log form: the error reaches stderr.
	return errors.New("the workspace is another agent's on this machine; give this agent its own (unset UFFICI_WORKSPACE, or point it inside this agent's home)")
}

// claimWorkspace records this home as the workspace's owner, through the
// workspace's own root (the fence holds at the act).
func claimWorkspace(workspace, home string) error {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.Mkdir(ownerDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	want := realHome(home) + "\n"
	if raw, err := root.ReadFile(filepath.Join(ownerDir, ownerFile)); err == nil && string(raw) == want {
		return nil
	}
	return root.WriteFile(filepath.Join(ownerDir, ownerFile), []byte(want), 0o600)
}

func realHome(home string) string {
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		return resolved
	}
	return filepath.Clean(home)
}

// insideHome reports whether workspace resolves inside home.
func insideHome(workspace, home string) bool {
	if !filepath.IsAbs(workspace) {
		return false
	}
	ws, h := filepath.Clean(workspace), realHome(home)
	if resolved, err := filepath.EvalSymlinks(ws); err == nil {
		ws = resolved
	}
	return insideDir(ws, h) || insideDir(filepath.Clean(workspace), filepath.Clean(home))
}
