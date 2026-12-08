package setup

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// openPTY opens a pseudo-terminal pair: the controlling side and the terminal
// side a step is attached to.
func openPTY() (control, terminal *os.File, err error) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	control = os.NewFile(uintptr(fd), "/dev/ptmx")
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYGRANT, 0); err != nil {
		_ = control.Close()
		return nil, nil, err
	}
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYUNLK, 0); err != nil {
		_ = control.Close()
		return nil, nil, err
	}
	// The terminal side of a clone of /dev/ptmx is the /dev/ttys device with the
	// same minor number — what ptsname(3) answers, read without a raw ioctl.
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = control.Close()
		return nil, nil, err
	}
	path := fmt.Sprintf("/dev/ttys%03d", unix.Minor(uint64(st.Rdev))) //nolint:gosec // a device number is never negative
	terminal, err = os.OpenFile(path, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		_ = control.Close()
		return nil, nil, err
	}
	return control, terminal, nil
}
