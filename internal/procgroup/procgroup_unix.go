//go:build !windows

package procgroup

import (
	"errors"
	"os/exec"
	"syscall"
)

// Supported reports whether this system has process groups.
const Supported = true

// Prepare makes cmd start as the leader of a new process group, whose id is
// then its pid.
func Prepare(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// Terminate sends SIGTERM to every member of the group.
func Terminate(pgid int) error { return syscall.Kill(-pgid, syscall.SIGTERM) }

// Kill sends SIGKILL to every member of the group.
func Kill(pgid int) error { return syscall.Kill(-pgid, syscall.SIGKILL) }

// Alive reports whether any member of the group is still alive.
func Alive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
