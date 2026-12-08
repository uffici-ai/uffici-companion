//go:build windows

package procgroup

import (
	"errors"
	"os/exec"
)

// Supported reports whether this system has process groups: not this one, and
// no release of the companion runs on it.
const Supported = false

var errUnsupported = errors.New("process groups are not supported on this system")

// Prepare does nothing here.
func Prepare(*exec.Cmd) {}

// Terminate is unsupported here.
func Terminate(int) error { return errUnsupported }

// Kill is unsupported here.
func Kill(int) error { return errUnsupported }

// Alive is false here.
func Alive(int) bool { return false }

// StartTime is unsupported here.
func StartTime(int) (string, error) { return "", errUnsupported }
