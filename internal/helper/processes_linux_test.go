package helper

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

// The processes of a session that started after a moment are counted; the
// program itself, those started before and those of others are not.
func TestStartedSince(t *testing.T) {
	marker := "HABITAT_SESSION_ID=startedsince"
	run := func(env ...string) *exec.Cmd {
		cmd := exec.Command("sleep", "60")
		cmd.Env = append(os.Environ(), env...)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		return cmd
	}
	program := run(marker)
	run(marker)                        // before
	time.Sleep(100 * time.Millisecond) // start times are kept in 1/100 s
	since := time.Now()
	if n, err := startedSince(marker, program.Process.Pid, since); err != nil || n != 0 {
		t.Fatalf("before: %d, %v", n, err)
	}
	run(marker)
	run(marker + "x")
	run()
	if n, err := startedSince(marker, program.Process.Pid, since); err != nil || n != 1 {
		t.Fatalf("after: %d, %v", n, err)
	}
}
