package helper

import (
	"bytes"
	"os"
	"strconv"
	"syscall"
	"time"
)

// killMarked ends every process whose environment carries the marker, which
// is a NAME=value pair given to one command. A process the command started
// inherits it, also when it has moved itself to a new session or process
// group and so is out of reach of a signal to the command's group.
//
// A process that replaces its whole environment is not found. That takes
// intent, and a program in an Environment that wants to keep running has
// plenty of other ways to.
func killMarked(marker string) {
	needle := []byte(marker)
	self := os.Getpid()
	// New processes can appear while the list is read, so look again until a
	// pass finds nothing.
	for pass := 0; pass < 20; pass++ {
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return
		}
		found := false
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid == self {
				continue
			}
			env, err := os.ReadFile("/proc/" + e.Name() + "/environ")
			if err != nil {
				continue // gone, or not ours
			}
			for _, kv := range bytes.Split(env, []byte{0}) {
				if bytes.Equal(kv, needle) {
					if syscall.Kill(pid, syscall.SIGKILL) == nil {
						found = true
					}
					break
				}
			}
		}
		if !found {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
