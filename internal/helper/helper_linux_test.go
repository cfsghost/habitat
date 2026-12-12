package helper

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The name of the socket is changed after it was checked and before the
// connection is made. The connection must still go to the socket that was
// checked, and never to what the name points at now.
func TestConnectionGoesToTheSocketThatWasChecked(t *testing.T) {
	// Stands for a socket only Habitat should reach.
	dir, _ := os.MkdirTemp("", "hp")
	defer os.RemoveAll(dir)
	forbidden := filepath.Join(dir, "forbidden.sock")
	ln, err := net.Listen("unix", forbidden)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var reached atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			reached.Add(1)
			c.Close()
		}
	}()

	for name, swap := range map[string]func(socket string){
		"symbolic link": func(socket string) {
			os.Remove(socket)
			if err := os.Symlink(forbidden, socket); err != nil {
				t.Fatal(err)
			}
		},
		"link renamed over it": func(socket string) {
			tmp := socket + ".new"
			os.Symlink(forbidden, tmp)
			if err := os.Rename(tmp, socket); err != nil {
				t.Fatal(err)
			}
		},
		"hard link to the other socket": func(socket string) {
			os.Remove(socket)
			if err := os.Link(forbidden, socket); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			socket := serve(t)
			afterVerify = func() { swap(socket) }
			defer func() { afterVerify = nil }()
			info, err := NewClient(socket).Info(bg)
			if err != nil || info.PID != os.Getpid() {
				t.Errorf("the checked socket was not the one reached: %+v, %v", info, err)
			}
			afterVerify = nil
			// From now on the name leads elsewhere, and is refused or reaches
			// only what really sits there.
			_, err = NewClient(socket).Info(bg)
			if strings.Contains(name, "hard link") {
				// A hard link is the other socket itself, not a pointer to
				// it. It cannot be made from inside an Environment, which
				// cannot name a socket outside its own directories.
				if err == nil {
					t.Error("the stand-in answered like a helper")
				}
			} else if !errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), "not a socket") {
				t.Errorf("a link was followed: %v", err)
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	// Only the hard-link case may reach it: one connection, after the swap.
	if n := reached.Load(); n > 1 {
		t.Errorf("the forbidden socket was reached %d times", n)
	}
}

// A process that leaves the command's process group and session must still
// end with the command.
func TestExecEndsProcessesThatDetached(t *testing.T) {
	c := NewClient(serve(t))
	for name, tc := range map[string]struct {
		script  string
		timeout int
	}{
		"command ends":      {`setsid sleep 300 & echo $! > "$PIDFILE"; echo done`, 0},
		"command times out": {`setsid sleep 300 & echo $! > "$PIDFILE"; sleep 300`, 1},
		"double fork":       {`(setsid sh -c 'sleep 300 & echo $! > "$PIDFILE"; wait' &) ; sleep 0.3; echo done`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			req := sh(tc.script)
			req.Env, req.TimeoutSeconds = map[string]string{"PIDFILE": pidFile}, tc.timeout
			res, err := c.Exec(bg, req)
			if err != nil || res.TimedOut != (tc.timeout != 0) {
				t.Fatalf("%+v, %v", res, err)
			}
			waitGone(t, "the detached process", readPID(t, pidFile))
		})
	}
}

// Ending what one command started must not touch what another started.
func TestExecCleanupLeavesOtherCommandsAlone(t *testing.T) {
	c := NewClient(serve(t))
	slow := make(chan ExecResult, 1)
	go func() {
		res, _ := c.Exec(bg, sh(`setsid sh -c 'sleep 1; echo survived' ; echo end`))
		slow <- res
	}()
	time.Sleep(200 * time.Millisecond)
	if _, err := c.Exec(bg, sh(`setsid sleep 300 & echo quick`)); err != nil {
		t.Fatal(err)
	}
	if res := <-slow; string(res.Stdout) != "survived\nend\n" || res.ExitCode != 0 {
		t.Errorf("the other command was disturbed: %q, exit %d, signal %q", res.Stdout, res.ExitCode, res.Signal)
	}
}

// What a session started ends with it, however it ends, including what moved
// to a session of its own.
func TestSessionEndTakesItsProcessesAlong(t *testing.T) {
	c := NewClient(serve(t))
	for name, last := range map[string]string{"program exits": "exit 0", "removed": "sleep 300"} {
		t.Run(name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			s, err := c.StartSession(bg, SessionRequest{Kind: "command", Env: map[string]string{"PIDFILE": pidFile},
				Argv: []string{"sh", "-c", `setsid sleep 300 & echo $! > "$PIDFILE"; sleep 0.2; ` + last}})
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(400 * time.Millisecond)
			if last != "exit 0" {
				// The answer comes once it has ended, and it is no longer
				// listed after that.
				if got, err := c.RemoveSession(bg, s.ID); err != nil || got.State != SessionEnded || got.Outcome != OutcomeStopped {
					t.Fatalf("%+v, %v", got, err)
				}
			} else {
				waitState(t, c, s.ID, SessionEnded)
			}
			waitGone(t, "the detached process", readPID(t, pidFile))
		})
	}
}
