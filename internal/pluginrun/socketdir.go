package pluginrun

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// MaxSocketDirBytes bounds the socket directory's path: a Unix socket's path
// must fit in sun_path, and the plugin adds a name of its own (#3254
// requirement 37).
const MaxSocketDirBytes = 60

// SocketDir makes the short directory a plugin opens its own sockets in:
// `$XDG_RUNTIME_DIR/uffici/<8 hex>` when that variable is set, absolute and
// short enough, else `<tempBase>/uffici-<uid>/<8 hex>`, where the hex is the
// start of the SHA-256 of the home's resolved path. The parent is made 0700; a
// parent or directory that is a link, or not this user's, is a refusal.
func SocketDir(home string, env func(string) string, uid int, tempBase string) (string, error) {
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil {
		resolved = home
	}
	sum := sha256.Sum256([]byte(resolved))
	name := hex.EncodeToString(sum[:])[:8]
	var parent string
	if env != nil {
		if runtime := env("XDG_RUNTIME_DIR"); filepath.IsAbs(runtime) {
			candidate := filepath.Join(runtime, "uffici")
			if len(filepath.Join(candidate, name)) <= MaxSocketDirBytes {
				parent = candidate
			}
		}
	}
	if parent == "" {
		parent = filepath.Join(tempBase, "uffici-"+strconv.Itoa(uid))
	}
	dir := filepath.Join(parent, name)
	if len(dir) > MaxSocketDirBytes {
		return "", fmt.Errorf("the plugin's socket directory %s is longer than %d bytes", dir, MaxSocketDirBytes)
	}
	for _, path := range []string{parent, dir} {
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("making the plugin's socket directory: %w", err)
		}
		info, err := os.Lstat(path)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", fmt.Errorf("%s is a link or not a directory — refusing to start the plugin there", path)
		}
		if !ownedBy(info, uid) {
			return "", fmt.Errorf("%s is not this user's — refusing to start the plugin there", path)
		}
		if err := os.Chmod(path, 0o700); err != nil {
			return "", err
		}
	}
	return dir, nil
}
