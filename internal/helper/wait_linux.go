package helper

import (
	"errors"

	"golang.org/x/sys/unix"
)

// waitExited waits until the process is over without collecting it, and
// reports that it did. Until it is collected its PID, and the process group
// of that number, cannot come to mean anything else, so signals sent in the
// meantime reach what they were meant for or nothing.
func waitExited(pid int) bool {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err == nil
	}
}
