package helper

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cfsghost/habitat/internal/stream"
)

// screen reads a session's stream in the background.
type screen struct {
	t    *testing.T
	conn stream.Conn
	got  chan stream.Frame
	text strings.Builder
}

func attach(t *testing.T, c *Client, ref string) *screen {
	t.Helper()
	conn, err := c.Attach(bg, ref)
	if err != nil {
		t.Fatalf("attach %s: %v", ref, err)
	}
	s := &screen{t: t, conn: conn, got: make(chan stream.Frame, 1024)}
	go func() {
		defer close(s.got)
		for {
			f, err := conn.Recv(bg)
			if err != nil {
				return
			}
			s.got <- f
		}
	}()
	t.Cleanup(func() { conn.Close() })
	return s
}

func (s *screen) typeIn(text string) {
	s.t.Helper()
	if err := s.conn.Send(bg, stream.Frame{Type: stream.Input, Data: []byte(text)}); err != nil {
		s.t.Fatalf("send: %v", err)
	}
}

// waitFor reads until the output so far contains want.
func (s *screen) waitFor(want string) {
	s.t.Helper()
	deadline := time.After(10 * time.Second)
	for !strings.Contains(s.text.String(), want) {
		select {
		case f, ok := <-s.got:
			if !ok || f.Type == stream.Exit {
				s.t.Fatalf("the stream ended before %q appeared. Output: %q", want, tail(s.text.String()))
			}
			s.text.Write(f.Data)
		case <-deadline:
			s.t.Fatalf("%q did not appear. Output: %q", want, tail(s.text.String()))
		}
	}
}

// waitExit reads until the stream's last frame.
func (s *screen) waitExit() stream.Status {
	s.t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case f, ok := <-s.got:
			if !ok {
				s.t.Fatalf("the stream ended without saying why. Output: %q", s.text.String())
			}
			if f.Type == stream.Exit {
				st, err := f.Status()
				if err != nil {
					s.t.Fatal(err)
				}
				return st
			}
			s.text.Write(f.Data)
		case <-deadline:
			s.t.Fatalf("the stream did not end. Output: %q", s.text.String())
		}
	}
}

// tail keeps a failure message readable.
func tail(s string) string {
	if len(s) > 400 {
		return "..." + s[len(s)-400:]
	}
	return s
}

func shell(name string) SessionRequest {
	return SessionRequest{Name: name, Kind: "shell", Argv: []string{"sh"}, Env: map[string]string{"PS1": "$ "}}
}

func stateOf(t *testing.T, c *Client, id string) Session {
	t.Helper()
	all, err := c.Sessions(bg)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range all {
		if s.ID == id {
			return s
		}
	}
	return Session{}
}

func waitState(t *testing.T, c *Client, id, state string) Session {
	t.Helper()
	for i := 0; i < 500; i++ {
		if s := stateOf(t, c, id); s.State == state {
			return s
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("session %s did not become %s: %+v", id, state, stateOf(t, c, id))
	return Session{}
}

// The whole point: a session outlives the terminals attached to it, and a
// terminal that attaches later sees what was on the screen.
func TestSessionOutlivesItsTerminals(t *testing.T) {
	c := NewClient(serve(t))
	s, err := c.StartSession(bg, shell("work"))
	if err != nil || s.ID != "1" || s.State != SessionRunning || s.PID == 0 || s.Kind != "shell" {
		t.Fatalf("%+v, %v", s, err)
	}

	first := attach(t, c, "1")
	first.typeIn("echo one-$((40+2)); KEPT=in-memory\n")
	first.waitFor("one-42")
	if got := waitAttached(t, c, "1", 1); got.Attached != 1 {
		t.Errorf("attached = %d", got.Attached)
	}
	first.conn.Close()
	waitAttached(t, c, "1", 0)
	if got := stateOf(t, c, "1"); got.State != SessionRunning || !alive(s.PID) {
		t.Fatalf("the session ended with its terminal: %+v", got)
	}

	// By name this time. The earlier screen comes first, and the shell is the
	// same process, with what it had in memory.
	second := attach(t, c, "work")
	second.waitFor("one-42")
	second.typeIn("echo $KEPT; exit 3\n")
	second.waitFor("in-memory")
	if st := second.waitExit(); !st.Ended || st.ExitCode != 3 {
		t.Errorf("exit = %+v", st)
	}
	if got := waitState(t, c, "1", SessionEnded); got.ExitCode != 3 || got.EndedAt == "" {
		t.Errorf("%+v", got)
	}

	// An ended session can still be looked at, then forgotten.
	third := attach(t, c, "1")
	if st := third.waitExit(); !st.Ended || st.ExitCode != 3 || !strings.Contains(third.text.String(), "one-42") {
		t.Errorf("exit = %+v, output %q", st, third.text.String())
	}
	if got, err := c.RemoveSession(bg, "1"); err != nil || got.Outcome != OutcomeRemoved || got.ExitCode != 3 {
		t.Fatalf("%+v, %v", got, err)
	}
	if all, _ := c.Sessions(bg); len(all) != 0 {
		t.Errorf("still listed: %+v", all)
	}
}

func waitAttached(t *testing.T, c *Client, id string, n int) Session {
	t.Helper()
	for i := 0; i < 500; i++ {
		if s := stateOf(t, c, id); s.Attached == n {
			return s
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("session %s: attached never became %d", id, n)
	return Session{}
}

func TestSessionHasARealTerminal(t *testing.T) {
	c := NewClient(serve(t))
	dir := t.TempDir()
	req := shell("")
	req.Dir, req.Term, req.Rows, req.Cols = dir, "vt100", 30, 100
	req.Env["EXTRA"] = "given"
	if _, err := c.StartSession(bg, req); err != nil {
		t.Fatal(err)
	}
	s := attach(t, c, "1")
	s.typeIn("test -t 0 && test -t 1 && echo tty-$TERM-$EXTRA; stty size; pwd -P\n")
	s.waitFor("tty-vt100-given")
	s.waitFor("30 100")
	s.waitFor(strings.TrimPrefix(dir, "/private"))

	// The terminal follows the size of the user's.
	if err := s.conn.Send(bg, stream.ResizeFrame(41, 132)); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		s.typeIn("stty size\n")
		time.Sleep(50 * time.Millisecond)
		select {
		case f := <-s.got:
			s.text.Write(f.Data)
		default:
		}
		if strings.Contains(s.text.String(), "41 132") {
			break
		}
		if i > 100 {
			t.Fatalf("the size did not change: %q", s.text.String())
		}
	}

	// Ctrl-C reaches the program in front, not the shell.
	s.typeIn(`sh -c 'trap "echo interrupted-$((6*7))" INT; sleep 300'; echo shell-still-here` + "\n")
	time.Sleep(300 * time.Millisecond)
	s.typeIn("\x03")
	s.waitFor("interrupted-42")
	s.typeIn("echo alive-$((2+3))\n")
	s.waitFor("alive-5")
}

func TestSessionsShareOneScreen(t *testing.T) {
	c := NewClient(serve(t))
	if _, err := c.StartSession(bg, shell("")); err != nil {
		t.Fatal(err)
	}
	a, b := attach(t, c, "1"), attach(t, c, "1")
	waitAttached(t, c, "1", 2)
	a.typeIn("echo both-$((1+1))\n")
	a.waitFor("both-2")
	b.waitFor("both-2")
}

func TestRemoveEndsARunningSession(t *testing.T) {
	c := NewClient(serve(t))
	// A program that ignores the polite request is ended anyway.
	for i, script := range []string{`sleep 300`, `trap "" HUP TERM INT; while :; do sleep 1; done`} {
		id := fmt.Sprint(i + 1)
		s, err := c.StartSession(bg, SessionRequest{Kind: "command", Argv: []string{"sh", "-c", script}})
		if err != nil {
			t.Fatal(err)
		}
		scr := attach(t, c, id)
		time.Sleep(200 * time.Millisecond)
		got, err := c.RemoveSession(bg, id)
		if err != nil || got.State != SessionEnded || got.Signal == "" || got.Outcome != OutcomeStopped {
			t.Errorf("%s: %+v, %v", script, got, err)
		}
		// The one request ended it and took it off the list: nobody has to
		// ask again by an ID that may mean another session by then.
		if all, _ := c.Sessions(bg); len(all) != 0 {
			t.Errorf("%s: still listed: %+v", script, all)
		}
		if _, err := c.RemoveSession(bg, id); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: a second removal: %v", script, err)
		}
		if st := scr.waitExit(); !st.Ended || st.Signal == "" {
			t.Errorf("%s: the terminal was told %+v", script, st)
		}
		waitGone(t, "the session's program", s.PID)
	}
}

func TestSessionRefusals(t *testing.T) {
	c := NewClient(serve(t))
	if _, err := c.StartSession(bg, shell("dup")); err != nil {
		t.Fatal(err)
	}
	for name, req := range map[string]SessionRequest{
		"a running session is already named": shell("dup"),
		"a session name is":                  shell("Not Valid"),
		"invalid session kind":               {Argv: []string{"sh"}},
		"invalid terminal type":              {Kind: "shell", Argv: []string{"sh"}, Term: "x;rm"},
		"executable file not found":          {Kind: "command", Argv: []string{"habitat-no-such-program"}},
		"no command given":                   {Kind: "command", Argv: []string{""}},
	} {
		if _, err := c.StartSession(bg, req); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := c.Attach(bg, "nope"); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "no such session") {
		t.Errorf("attach: %v", err)
	}
	if _, err := c.RemoveSession(bg, "9"); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "no such session") {
		t.Errorf("remove: %v", err)
	}
	// The words of a refusal reach the user's terminal, and whoever answers
	// on the socket chooses them: here the name asked for comes back in
	// them. Nothing a terminal would act on is passed along.
	if _, err := c.RemoveSession(bg, "a\x1b]0;x\x07b"); err == nil || strings.ContainsAny(err.Error(), "\x1b\x07") {
		t.Errorf("a refusal is passed on as it came: %q", err)
	}
	if got := clean(strings.Repeat("x", 1000) + "\n"); len(got) != 303 {
		t.Errorf("a refusal of %d characters is passed on", len(got))
	}
	// A failed start uses no ID.
	if s, err := c.StartSession(bg, shell("")); err != nil || s.ID != "2" {
		t.Errorf("%+v, %v", s, err)
	}
}

// A name can be used again once its session has ended, and then means the
// running one.
func TestSessionNamePrefersTheRunningOne(t *testing.T) {
	c := NewClient(serve(t))
	c.StartSession(bg, SessionRequest{Name: "job", Kind: "command", Argv: []string{"true"}})
	waitState(t, c, "1", SessionEnded)
	if _, err := c.StartSession(bg, SessionRequest{Name: "job", Kind: "command", Argv: []string{"sleep", "300"}}); err != nil {
		t.Fatal(err)
	}
	if got, err := c.RemoveSession(bg, "job"); err != nil || got.ID != "2" {
		t.Errorf("%+v, %v", got, err)
	}
}

func TestOnlySoManySessions(t *testing.T) {
	c := NewClient(serve(t))
	for i := 0; i < MaxSessions; i++ {
		if _, err := c.StartSession(bg, SessionRequest{Kind: "command", Argv: []string{"sleep", "300"}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.StartSession(bg, shell("")); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "most allowed") {
		t.Errorf("%v", err)
	}
	// Stopped sessions are gone.
	for i := 1; i <= MaxSessions; i++ {
		if _, err := c.RemoveSession(bg, fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	if all, _ := c.Sessions(bg); len(all) != 0 {
		t.Fatalf("%d still listed", len(all))
	}
	// Sessions that ended by themselves do not count, and only the newest
	// of them stay listed.
	for i := 1; i <= KeptSessions+3; i++ {
		s, err := c.StartSession(bg, SessionRequest{Kind: "command", Argv: []string{"true"}})
		if err != nil {
			t.Fatal(err)
		}
		waitState(t, c, s.ID, SessionEnded)
	}
	if _, err := c.StartSession(bg, shell("")); err != nil {
		t.Fatal(err)
	}
	all, _ := c.Sessions(bg)
	if len(all) != KeptSessions+1 || all[0].ID != fmt.Sprint(MaxSessions+3+1) {
		t.Errorf("%d listed, the oldest is %s", len(all), all[0].ID)
	}
}

// Only the most recent output is kept, and the replay starts on a whole line.
// A program that took the whole screen long ago still has it for a terminal
// that attaches after that output was dropped.
func TestReplayKeepsWhatTheProgramAskedOfTheTerminal(t *testing.T) {
	c := NewClient(serve(t))
	_, err := c.StartSession(bg, SessionRequest{Kind: "command", Argv: []string{"sh", "-c",
		`printf '\033[?1049h\033[>1u\033[?2004h'; i=0; while [ $i -lt 40000 ]; do echo "line-$i-xxxxxxxxxxxxxxxx"; i=$((i+1)); done; echo last-line; sleep 300`}})
	if err != nil {
		t.Fatal(err)
	}
	probe := attach(t, c, "1")
	probe.waitFor("last-line")
	probe.conn.Close()

	conn, err := c.Attach(bg, "1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var text strings.Builder
	ctx, cancel := context.WithTimeout(bg, 10*time.Second)
	defer cancel()
	for !strings.Contains(text.String(), "last-line") {
		f, err := conn.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		text.Write(f.Data)
	}
	if want := "\x1b[?1049h\x1b[>1u\x1b[?2004hline-"; !strings.HasPrefix(text.String(), want) {
		t.Errorf("the replay starts with %q", text.String()[:min(60, text.Len())])
	}
}

func TestReplayIsBounded(t *testing.T) {
	c := NewClient(serve(t))
	_, err := c.StartSession(bg, SessionRequest{Kind: "command", Argv: []string{"sh", "-c",
		`i=0; while [ $i -lt 40000 ]; do echo "line-$i-xxxxxxxxxxxxxxxx"; i=$((i+1)); done; echo last-line; sleep 300`}})
	if err != nil {
		t.Fatal(err)
	}
	probe := attach(t, c, "1")
	probe.waitFor("last-line")
	probe.conn.Close()

	conn, err := c.Attach(bg, "1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var text strings.Builder
	ctx, cancel := context.WithTimeout(bg, 10*time.Second)
	defer cancel()
	for !strings.Contains(text.String(), "last-line") {
		f, err := conn.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		text.Write(f.Data)
	}
	if n := text.Len(); n > ReplaySize || n < ReplaySize/2 {
		t.Errorf("replayed %d bytes", n)
	}
	if !strings.HasPrefix(text.String(), "line-") {
		t.Errorf("the replay starts in the middle of a line: %q", text.String()[:40])
	}
}

// A terminal that stops reading is dropped. The program and the other
// terminals are not held up.
func TestSlowTerminalIsDropped(t *testing.T) {
	old := stallLimit
	stallLimit = 300 * time.Millisecond
	defer func() { stallLimit = old }()
	c := NewClient(serve(t))
	if _, err := c.StartSession(bg, shell("")); err != nil {
		t.Fatal(err)
	}
	stuck, err := c.Attach(bg, "1") // never read from
	if err != nil {
		t.Fatal(err)
	}
	defer stuck.Close()
	waitAttached(t, c, "1", 1)
	ok := attach(t, c, "1")
	// One program writes the lines: a shell loop is slow enough on a busy
	// machine to outlast the wait below.
	ok.typeIn("yes fill-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx | head -n 100000; echo finished\n")
	ok.waitFor("\nfinished")
	if got := waitAttached(t, c, "1", 1); got.State != SessionRunning {
		t.Errorf("%+v", got)
	}
	// The stuck terminal's connection is closed, not left waiting for it to
	// read again: before long it can no longer send anything either.
	deadline := time.Now().Add(10 * time.Second)
	for stuck.Send(bg, stream.Frame{Type: stream.Resize, Data: []byte{0, 24, 0, 80}}) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the connection of a terminal that was dropped is still open")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// stuckConn is a terminal whose connection takes nothing more: a write to it
// returns only when the connection is closed.
type stuckConn struct {
	closed chan struct{}
	once   sync.Once
}

func (c *stuckConn) Send(context.Context, stream.Frame) error { <-c.closed; return io.ErrClosedPipe }
func (c *stuckConn) Recv(context.Context) (stream.Frame, error) {
	<-c.closed
	return stream.Frame{}, io.EOF
}
func (c *stuckConn) Close() error { c.once.Do(func() { close(c.closed) }); return nil }

// A terminal that stopped taking output is let go of even while a write to
// it is under way, which is when it happens.
func TestAttachDoesNotStayStuckInAWrite(t *testing.T) {
	old := stallLimit
	stallLimit = 200 * time.Millisecond
	defer func() { stallLimit = old }()
	var ss sessions
	defer ss.endAll()
	info, err := ss.start(SessionRequest{Kind: "command", Argv: []string{"sh", "-c", "while :; do echo xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx; done"}})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := ss.find(info.ID)
	conn := &stuckConn{closed: make(chan struct{})}
	done := make(chan struct{})
	go func() { defer close(done); s.attach(bg, conn) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("attach is still waiting for a terminal that takes nothing")
	}
	if got := s.snapshot(); got.Attached != 0 || got.State != SessionRunning {
		t.Errorf("%+v", got)
	}
}

// The same holds when nothing new is written: for the earlier output shown on
// attach, with the session quiet or already over, and for the last frame.
func TestAttachDoesNotStayStuckWithoutNewOutput(t *testing.T) {
	old := stallLimit
	stallLimit = 200 * time.Millisecond
	defer func() { stallLimit = old }()
	for name, script := range map[string]string{
		"earlier output of an ended session": "echo earlier",
		"earlier output of a quiet session":  "echo earlier; sleep 300",
		"the last frame, with nothing else":  "true",
	} {
		var ss sessions
		info, err := ss.start(SessionRequest{Kind: "command", Argv: []string{"sh", "-c", script}})
		if err != nil {
			t.Fatal(err)
		}
		s, _ := ss.find(info.ID)
		// Wait for the output to be there, and for the end where there is one.
		deadline := time.Now().Add(10 * time.Second)
		for {
			s.mu.Lock()
			have := len(s.recent) > 0
			s.mu.Unlock()
			over := false
			select {
			case <-s.ended:
				over = true
			default:
			}
			if script == "true" && over || strings.HasSuffix(script, "300") && have || script == "echo earlier" && have && over {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the session did not get there", name)
			}
			time.Sleep(10 * time.Millisecond)
		}
		conn := &stuckConn{closed: make(chan struct{})}
		done := make(chan struct{})
		go func() { defer close(done); s.attach(bg, conn) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("%s: attach is still waiting for a terminal that takes nothing", name)
			conn.Close()
		}
		if got := s.snapshot(); got.Attached != 0 {
			t.Errorf("%s: %+v", name, got)
		}
		ss.endAll()
	}
}

// Ending sessions must not signal the PID of one that is already over: by
// then it may belong to another process.
func TestEndedSessionsAreNotSignalled(t *testing.T) {
	var ss sessions
	info, err := ss.start(SessionRequest{Kind: "command", Argv: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := ss.find(info.ID)
	select {
	case <-s.ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end")
	}
	s.sig.Lock()
	over := s.over
	s.sig.Unlock()
	if !over {
		t.Fatal("an ended session can still be signalled")
	}
	// Stand in for a process that was given the old PID: this test's own
	// process group would get the signal if one were sent.
	s.cmd.Process.Pid = syscall.Getpgrp()
	got := make(chan os.Signal, 4)
	signal.Notify(got, syscall.SIGHUP, syscall.SIGWINCH)
	defer signal.Stop(got)
	s.end()
	ss.endAll()
	s.resize(30, 100, true)
	if _, err := ss.remove(info.ID); err != nil {
		t.Error(err)
	}
	select {
	case sig := <-got:
		t.Fatalf("%v was sent to the PID of a session that had ended", sig)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestStoppingTheHelperEndsItsSessions(t *testing.T) {
	socket, stop := serveStop(t)
	s, err := NewClient(socket).StartSession(bg, shell(""))
	if err != nil {
		t.Fatal(err)
	}
	stop()
	waitGone(t, "the session's shell", s.PID)
}

// A refusal that is not in the helper's own form is named by its number.
// The words of the status line come from whoever answers on the socket.
func TestStatusLineOfARefusalIsNotPassedOn(t *testing.T) {
	dir, err := os.MkdirTemp("", "h")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				bufio.NewReader(conn).ReadString('\n')
				fmt.Fprintf(conn, "HTTP/1.1 418 %s\x1b]0;x\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", strings.Repeat("y", 1000))
			}()
		}
	}()
	c := NewClient(socket)
	_, err = c.Sessions(bg)
	if !errors.Is(err, ErrRefused) || len(err.Error()) > 100 || strings.Contains(err.Error(), "\x1b") || strings.Contains(err.Error(), "yy") || !strings.Contains(err.Error(), "418") {
		t.Errorf("%d bytes: %q", len(fmt.Sprint(err)), err)
	}
	if _, err := c.Attach(bg, "1"); err == nil || len(err.Error()) > 100 || strings.Contains(err.Error(), "\x1b") || strings.Contains(err.Error(), "yy") {
		t.Errorf("attach: %d bytes: %q", len(fmt.Sprint(err)), err)
	}
}

// What Claude Code gives its hooks becomes the session's activity.
func TestRecordHook(t *testing.T) {
	file := filepath.Join(t.TempDir(), "1")
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	for i, tc := range []struct {
		in    string
		state string // "" when nothing is to change
		conv  string
		tasks int
	}{
		{`{"hook_event_name":"SessionStart","session_id":"abc-1","source":"startup"}`, ActivityIdle, "abc-1", 0},
		{`{"hook_event_name":"Notification","notification_type":"idle_prompt","session_id":"abc-1"}`, "", "", 0},
		{`{"hook_event_name":"UserPromptSubmit","session_id":"abc-1","prompt":"hi"}`, ActivityBusy, "abc-1", 0},
		{`{"hook_event_name":"PreToolUse","session_id":"abc-1"}`, "", "", 0},
		// Compacting is not the end of the work.
		{`{"hook_event_name":"SessionStart","session_id":"abc-1","source":"compact"}`, ActivityBusy, "abc-1", 0},
		{`{"hook_event_name":"Stop","session_id":"abc-1","background_tasks":[],"session_crons":[]}`, ActivityFinished, "abc-1", 0},
		{`{"hook_event_name":"Notification","notification_type":"permission_prompt","session_id":"abc-1"}`, "", "", 0},
		{`{"hook_event_name":"Notification","notification_type":"idle_prompt","session_id":"abc-1"}`, ActivityIdle, "abc-1", 0},
		{`{"hook_event_name":"UserPromptSubmit","session_id":"abc-1"}`, ActivityBusy, "abc-1", 0},
		{`{"hook_event_name":"Stop","session_id":"abc-1","last_assistant_message":"` + strings.Repeat("x", 200<<10) + `","background_tasks":[{"id":"b1","type":"shell","command":"npm test"},{"id":"b2"}],"session_crons":[{"id":"c1"}]}`, ActivityWaiting, "abc-1", 2},
		// It does not know about commands in the background.
		{`{"hook_event_name":"Notification","notification_type":"idle_prompt","session_id":"abc-1"}`, "", "", 0},
		{`{"hook_event_name":"Interrupt","session_id":"x y"}`, ActivityInterrupted, "abc-1", 0},
		{`{"hook_event_name":"Notification","notification_type":"idle_prompt"}`, "", "", 0},
		{`{"hook_event_name":"StopFailure","session_id":"DEF-2"}`, ActivityInterrupted, "DEF-2", 0},
		{`not json`, "", "", 0},
	} {
		before, _ := os.ReadFile(file)
		now := at.Add(time.Duration(i) * time.Second)
		err := RecordHook(strings.NewReader(tc.in), file, now)
		after, _ := os.ReadFile(file)
		if tc.state == "" {
			if string(before) != string(after) {
				t.Errorf("%.80s: changed the file", tc.in)
			}
			continue
		}
		a := readActivity(file)
		since := now
		if strings.Contains(tc.in, "compact") {
			since = at.Add(2 * time.Second) // when it began working
		}
		if err != nil || a == nil || a.State != tc.state || a.Conversation != tc.conv || a.Tasks != tc.tasks || a.At != since.Format(time.RFC3339Nano) {
			t.Errorf("%.80s: %+v, %v", tc.in, a, err)
			continue
		}
		// The first prompt is remembered, and the last.
		if i >= 2 && a.Prompted != at.Add(2*time.Second).Format(time.RFC3339Nano) || (i >= 8 && a.Submitted != at.Add(8*time.Second).Format(time.RFC3339Nano)) {
			t.Errorf("%.80s: prompts %+v", tc.in, a)
		}
		if tc.state == ActivityWaiting && a.Crons != 1 {
			t.Errorf("%+v", a)
		}
	}
	// Nothing of a command is kept.
	if data, _ := os.ReadFile(file); strings.Contains(string(data), "npm") {
		t.Errorf("kept a command: %s", data)
	}
	// A file that says something else says nothing.
	for _, content := range []string{"", "{", `{"state":"asleep","at":"2026-12-13T10:00:00Z"}`, `{"state":"idle","at":"soon"}`, `{"state":"idle","at":"2026-12-13T10:00:00Z"}` + strings.Repeat(" ", maxActivity)} {
		os.WriteFile(file, []byte(content), 0o600)
		if a := readActivity(file); a != nil && len(content) < maxActivity {
			t.Errorf("%q: %+v", content, a)
		}
	}
	if readActivity(filepath.Dir(file)) != nil || readActivity(file+"-missing") != nil {
		t.Error("read something that is not a file")
	}
	// Nor a link, nor a pipe, which would keep the list waiting.
	os.WriteFile(file, []byte(`{"state":"idle","at":"2026-12-13T10:00:00Z"}`), 0o600)
	link, pipe := file+"-link", file+"-pipe"
	os.Symlink(file, link)
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool)
	go func() { done <- readActivity(link) == nil && readActivity(pipe) == nil }()
	select {
	case ok := <-done:
		if !ok {
			t.Error("read through a link or a pipe")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waited for a pipe")
	}
}

// A session is told where to say what it does, and the list passes it on.
func TestSessionActivity(t *testing.T) {
	c := NewClient(serve(t))
	s, err := c.StartSession(bg, SessionRequest{Kind: "command", Argv: []string{"sh", "-c",
		`printf '{"state":"busy","conversation":"abc-1","at":"2026-12-13T10:00:00Z"}' > "$` + ActivityVar + `"; echo written; sleep 300`}})
	if err != nil || s.Activity != nil {
		t.Fatalf("%+v, %v", s, err)
	}
	attach(t, c, "1").waitFor("written")
	list, err := c.Sessions(bg)
	if err != nil || len(list) != 1 || list[0].Activity == nil || *list[0].Activity != (Activity{State: ActivityBusy, Conversation: "abc-1", At: "2026-12-13T10:00:00Z"}) {
		t.Fatalf("%+v, %v", list, err)
	}
	// A second session has a file of its own.
	if _, err := c.StartSession(bg, SessionRequest{Kind: "command", Argv: []string{"sleep", "300"}}); err != nil {
		t.Fatal(err)
	}
	if list, _ = c.Sessions(bg); len(list) != 2 || list[1].Activity != nil {
		t.Fatalf("%+v", list)
	}
}

// Text that Enter has not sent is a draft; the rest of what reaches a
// terminal is not.
func TestDraft(t *testing.T) {
	for _, tc := range []struct {
		in    []string // written one after another
		draft bool
	}{
		{[]string{"a"}, true},
		{[]string{"中"}, true},
		{[]string{"hello\r"}, false},
		{[]string{"hello", "\r"}, false},
		{[]string{"\rhello"}, true},
		{[]string{"hello\n"}, true},   // Ctrl+J: a new line
		{[]string{"hello\\\r"}, true}, // a backslash and Enter: a new line
		{[]string{"hello\\", "\r"}, true},
		{[]string{"a\\b\r"}, false},
		{[]string{"\r"}, false},
		{[]string{"\x7f\t\x03"}, false},
		{[]string{"\x1b"}, false},
		{[]string{"\x1b[A\x1b[B\x1bOP"}, false},         // arrows, F1
		{[]string{"\x1b[I\x1b[O"}, false},               // focus
		{[]string{"\x1b[<0;12;5M\x1b[<0;12;5m"}, false}, // SGR mouse
		{[]string{"\x1b[M !!"}, false},                  // X10 mouse
		{[]string{"\x1b[M", " a"}, false},               // split
		{[]string{"\x1b]11;rgb:0000/0000/0000\x1b\\"}, false},
		{[]string{"\x1b]11;rgb:00", "00/0000/0000\x07"}, false},
		{[]string{"\x1bP>|kitty(0.40)\x1b\\"}, false},
		{[]string{"\x1b[?1u\x1b[12;40R\x1b[?62;22c"}, false}, // answers
		{[]string{"\x1bf"}, false},                           // Alt+f
		{[]string{"\x1b[97u"}, true},                         // a
		{[]string{"\x1b[97;2u"}, true},                       // Shift+a
		{[]string{"\x1b[97;5u"}, false},                      // Ctrl+a
		{[]string{"\x1b[97;1:3u"}, true},                     // a released
		{[]string{"\x1b[27u\x1b[127u\x1b[57399u"}, false},
		{[]string{"\x1b[97u\x1b[13u"}, false},       // a, Enter
		{[]string{"\x1b[97u\x1b[13;65u"}, false},    // with Caps Lock
		{[]string{"\x1b[97u\x1b[13;2u"}, true},      // Shift+Enter: a new line
		{[]string{"a\x1b\r"}, true},                 // Alt+Enter: a new line
		{[]string{"\x1b[200~hello\x1b[201~"}, true}, // pasted
		{[]string{"\x1b[200~a\rb\x1b[201~"}, true},  // with a line break
		{[]string{"\x1b[200~a\x1b[201~\r"}, false},
		{[]string{"\x1b[", "A"}, false},
		{[]string{"\x1b[A", "b"}, true},
	} {
		var k keys
		for _, p := range tc.in {
			k.feed([]byte(p))
		}
		if k.draft != tc.draft {
			t.Errorf("%q: %v", tc.in, k.draft)
		}
	}
}

// A draft and what is shown are reported with the session.
func TestSessionDraftAndOutput(t *testing.T) {
	c := NewClient(serve(t))
	if _, err := c.StartSession(bg, SessionRequest{Kind: "command", Argv: []string{"cat"}}); err != nil {
		t.Fatal(err)
	}
	a := attach(t, c, "1")
	a.typeIn("\x1b[A")
	a.waitFor("^[[A") // echoed, so it was handled
	list, _ := c.Sessions(bg)
	if len(list) != 1 || list[0].Draft {
		t.Fatalf("%+v", list)
	}
	a.typeIn("hello")
	a.waitFor("hello")
	if list, _ = c.Sessions(bg); len(list) != 1 || !list[0].Draft || list[0].Output == "" {
		t.Fatalf("%+v", list)
	}
	a.typeIn("\r")
	a.waitFor("hello\r\n\x1b[Ahello") // and cat wrote the line back
	if list, _ = c.Sessions(bg); len(list) != 1 || list[0].Draft {
		t.Fatalf("%+v", list)
	}
}
