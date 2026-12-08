//go:build !windows

package pluginrun

import (
	"os"
	"syscall"
)

// ownedBy reports whether info's file belongs to uid.
func ownedBy(info os.FileInfo, uid int) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == uid
}
