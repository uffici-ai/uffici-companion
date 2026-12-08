//go:build darwin

package procgroup

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// StartTime is when the process pid started, as an opaque string: two reads of
// one process agree, and a reused pid reads differently.
func StartTime(pid int) (string, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return "", err
	}
	if info.Proc.P_pid != int32(pid) {
		return "", fmt.Errorf("no process %d", pid)
	}
	started := info.Proc.P_starttime
	return fmt.Sprintf("%d.%06d", started.Sec, started.Usec), nil
}
