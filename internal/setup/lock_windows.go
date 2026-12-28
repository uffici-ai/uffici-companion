//go:build windows

package setup

import "os"

// tryLock: Windows is not a supported system; the lock always holds.
func tryLock(*os.File) (bool, error) { return true, nil }
