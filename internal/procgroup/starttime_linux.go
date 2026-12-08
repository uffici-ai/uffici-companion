//go:build linux

package procgroup

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// StartTime is when the process pid started, as an opaque string: the
// `starttime` field of /proc/<pid>/stat, in clock ticks since boot.
func StartTime(pid int) (string, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", err
	}
	// The command name may hold spaces and parentheses; the fields after the
	// LAST ')' are fixed: state is the first, starttime the twentieth.
	end := strings.LastIndexByte(string(raw), ')')
	if end < 0 {
		return "", fmt.Errorf("unreadable stat for %d", pid)
	}
	fields := strings.Fields(string(raw[end+1:]))
	if len(fields) < 20 {
		return "", fmt.Errorf("unreadable stat for %d", pid)
	}
	return fields[19], nil
}
