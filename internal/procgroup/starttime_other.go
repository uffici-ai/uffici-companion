//go:build !windows && !darwin && !linux

package procgroup

import "errors"

// StartTime is unsupported on this system.
func StartTime(int) (string, error) { return "", errors.New("unsupported") }
