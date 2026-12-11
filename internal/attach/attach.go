// Package attach is the user's end of a session: it connects a terminal to a
// stream until the user leaves, the session ends, or the stream is lost.
package attach

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/cfsghost/habitat/internal/stream"
)

// Keys that leave a session without ending it.
const (
	detachPrefix = 0x1d // Ctrl-]
	detachKey    = 'd'
)

// detacher looks for the detach keys in what the user types. The prefix is
// held back until the next key shows what was meant.
type detacher struct{ pending bool }

// feed returns what is to be sent on to the session, and whether the user
// asked to leave. Input after the detach keys is dropped.
func (d *detacher) feed(in []byte) (out []byte, detach bool) {
	out = make([]byte, 0, len(in)+1)
	for _, b := range in {
		switch {
		case d.pending && b == detachKey:
			d.pending = false
			return out, true
		case d.pending && b == detachPrefix:
			d.pending = false
			out = append(out, detachPrefix)
		case d.pending:
			d.pending = false
			out = append(out, detachPrefix, b)
		case b == detachPrefix:
			d.pending = true
		default:
			out = append(out, b)
		}
	}
	return out, false
}

// Login, in place of an Environment's name, says that the stream is not a
// session but Claude Code's login command. Nothing of it stays behind when
// the user leaves.
const Login = "-"

// Ending describes how a session's program ended.
func Ending(st stream.Status) string {
	if st.Signal != "" {
		return "ended by signal " + st.Signal
	}
	return fmt.Sprintf("ended with exit code %d", st.ExitCode)
}

// Run connects this process's standard input and output to a session. When
// the input is a terminal it is put in raw mode, its size is passed on, and
// Ctrl-] d leaves; otherwise the end of the input leaves. A ping, if not
// zero, is how often to tell the other side that this one is still there.
//
// A signal that would end this process (SIGTERM, SIGHUP, SIGINT, SIGQUIT)
// leaves the session in the same way, with the terminal restored.
//
// The session is not affected by how this ends, except when it is the session
// that ended: the result is then its exit code.
func Run(conn stream.Conn, env, session string, ping time.Duration) (int, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer conn.Close()

	fd := int(os.Stdin.Fd())
	interactive := term.IsTerminal(fd)
	restore := func() {}
	if interactive {
		old, err := term.MakeRaw(fd)
		if err != nil {
			return 1, fmt.Errorf("cannot prepare the terminal: %w", err)
		}
		restore = func() { term.Restore(fd, old) }
		defer restore()
		size := func() {
			if w, h, err := term.GetSize(fd); err == nil {
				conn.Send(ctx, stream.ResizeFrame(uint16(h), uint16(w)))
			}
		}
		size()
		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
		go func() {
			for range winch {
				size()
			}
		}()
	}
	if ping > 0 {
		go func() {
			t := time.NewTicker(ping)
			defer t.Stop()
			for {
				select {
				case <-t.C:
					conn.Send(ctx, stream.Frame{Type: stream.Ping})
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	type outcome struct {
		status   stream.Status
		detached bool
		signal   syscall.Signal
		err      error
	}
	done := make(chan outcome, 3)
	// Being told to end, or losing the terminal, is a way of leaving: the
	// terminal is put back as it was, which would not happen if the signal
	// simply ended this process, and the session stays.
	ending := make(chan os.Signal, 1)
	signal.Notify(ending, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT)
	defer signal.Stop(ending)
	go func() {
		select {
		case sig := <-ending:
			done <- outcome{detached: true, signal: sig.(syscall.Signal)}
		case <-ctx.Done():
		}
	}()
	go func() {
		var keys detacher
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			data, leave := buf[:n], false
			if interactive {
				data, leave = keys.feed(data)
			}
			if len(data) > 0 {
				if conn.Send(ctx, stream.Frame{Type: stream.Input, Data: data}) != nil {
					return // the other goroutine reports it
				}
			}
			// The end of the input is the terminal going away, or the end of
			// what was piped in. Either way the session stays.
			if leave || err != nil {
				done <- outcome{detached: true}
				return
			}
		}
	}()
	go func() {
		for {
			f, err := conn.Recv(ctx)
			if err != nil {
				done <- outcome{err: err}
				return
			}
			switch f.Type {
			case stream.Output:
				os.Stdout.Write(f.Data)
			case stream.Exit:
				st, err := f.Status()
				done <- outcome{status: st, err: err}
				return
			}
		}
	}()

	res := <-done
	cancel()
	conn.Close()
	restore()
	nl := ""
	if interactive {
		nl = "\r\n"
	}
	if env == Login {
		switch {
		case res.detached:
			fmt.Fprintf(os.Stderr, "%s[the login was cancelled]\n", nl)
			if res.signal != 0 {
				return 128 + int(res.signal), nil
			}
			return 1, nil
		case res.err != nil || !res.status.Ended:
			return 1, fmt.Errorf("the connection was lost and the login was cancelled. Start again with: habitat agent login")
		}
		if res.status.ExitCode != 0 || res.status.Signal != "" {
			fmt.Fprintf(os.Stderr, "%s[Claude Code's login %s]\n", nl, Ending(res.status))
			return min(max(res.status.ExitCode, 1), 255), nil
		}
		return 0, nil
	}
	back := fmt.Sprintf("Return with: habitat session attach %s %s", env, session)
	switch {
	case res.detached:
		fmt.Fprintf(os.Stderr, "%s[left session %s running. %s]\n", nl, session, back)
		if res.signal != 0 {
			return 128 + int(res.signal), nil // as a shell reports it
		}
		return 0, nil
	case res.err != nil:
		return 1, fmt.Errorf("the connection to session %s was lost; the session itself is not affected. %s", session, back)
	case !res.status.Ended:
		return 1, fmt.Errorf("disconnected from session %s: %s. %s", session, res.status.Reason, back)
	}
	fmt.Fprintf(os.Stderr, "%s[session %s %s]\n", nl, session, Ending(res.status))
	if res.status.ExitCode != 0 {
		return min(max(res.status.ExitCode, 1), 255), nil
	}
	return 0, nil
}
