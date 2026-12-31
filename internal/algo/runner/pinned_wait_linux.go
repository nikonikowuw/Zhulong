//go:build linux

package algorunner

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

// waitExitWithoutReap blocks until pid has exited while leaving it unreaped in
// the zombie state, so callers can mark the process reaped under lock before
// cmd.Wait releases the PID for reuse.
func waitExitWithoutReap(pid int) {
	for {
		err := unix.Waitid(unix.P_PID, pid, nil, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return
	}
}
