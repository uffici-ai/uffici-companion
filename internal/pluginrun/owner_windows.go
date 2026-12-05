//go:build windows

package pluginrun

import "os"

// ownedBy is always true where there are no Unix owners.
func ownedBy(os.FileInfo, int) bool { return true }
