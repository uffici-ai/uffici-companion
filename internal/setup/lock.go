package setup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// LockWait is how long a second setup or upgrade waits for the machine's lock
// (#3426 requirement 19).
const LockWait = 120 * time.Second

// MachineLock is the one lock every setup and upgrade of this user's homes
// holds: `~/.uffici-profiles/upgrade.lock`. It is released when the process
// ends, an exec included — the new program takes it again.
type MachineLock struct{ file *os.File }

// AcquireMachineLock takes the lock, waiting up to wait for another holder.
func AcquireMachineLock(ctx context.Context, userHome string, wait time.Duration) (*MachineLock, error) {
	root := ProfilesRoot(userHome)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("creating %s: %w", root, err)
	}
	path := filepath.Join(root, LockFile)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the user's own lock file
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	deadline := time.Now().Add(wait)
	for {
		held, err := tryLock(file)
		if err != nil {
			_ = file.Close()
			return nil, fmt.Errorf("locking %s: %w", path, err)
		}
		if held {
			return &MachineLock{file: file}, nil
		}
		if time.Now().After(deadline) {
			_ = file.Close()
			return nil, fmt.Errorf("another uffici setup or upgrade is running on this machine and did not finish within %s — nothing was changed; run this again once it has", wait)
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// Release gives the lock back.
func (l *MachineLock) Release() {
	if l != nil && l.file != nil {
		_ = l.file.Close()
	}
}
