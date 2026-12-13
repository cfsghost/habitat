package helper

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"time"
)

// clockTicks is the unit of a process's start time in /proc: USER_HZ, which
// is 100 on every architecture Linux runs containers on.
const clockTicks = 100

// startedSince counts the processes of a session, other than its program,
// that started after a moment and still run. They are found by the marker in
// their environment, which also finds those that left the session's process
// group (see killMarked).
func startedSince(marker string, program int, since time.Time) (int, error) {
	boot, err := bootTime()
	if err != nil {
		return 0, err
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}
	needle, self, n := []byte(marker), os.Getpid(), 0
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self || pid == program {
			continue
		}
		env, err := os.ReadFile("/proc/" + e.Name() + "/environ")
		if err != nil || !hasEntry(env, needle) {
			continue
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue // gone
		}
		// The name in parentheses may hold anything; the fields follow the
		// last parenthesis. The state is the third field, the start time
		// the twenty-second.
		i := bytes.LastIndexByte(stat, ')')
		if i < 0 {
			continue
		}
		fields := strings.Fields(string(stat[i+1:]))
		if len(fields) < 20 || fields[0] == "Z" {
			continue
		}
		ticks, err := strconv.ParseInt(fields[19], 10, 64)
		if err != nil {
			continue
		}
		started := boot.Add(time.Duration(ticks) * time.Second / clockTicks)
		if !started.Before(since) {
			n++
		}
	}
	return n, nil
}

func hasEntry(env, needle []byte) bool {
	for _, kv := range bytes.Split(env, []byte{0}) {
		if bytes.Equal(kv, needle) {
			return true
		}
	}
	return false
}

// bootTime is when the system started, to a hundredth of a second: the
// btime of /proc/stat is cut to the second, which could put a process that
// started just after a moment before it.
func bootTime() (time.Time, error) {
	now := time.Now()
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return time.Time{}, err
	}
	f := strings.Fields(string(data))
	if len(f) == 0 {
		return time.Time{}, os.ErrInvalid
	}
	up, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return time.Time{}, err
	}
	return now.Add(-time.Duration(up * float64(time.Second))), nil
}
