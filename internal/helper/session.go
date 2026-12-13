package helper

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/cfsghost/habitat/internal/stream"
	"github.com/cfsghost/habitat/internal/termstate"
)

var (
	sessionName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	sessionKind = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	termName    = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)
)

var errNoSession = errors.New("no such session")

// sessions is every session of one helper. The zero value is ready to use.
type sessions struct {
	mu   sync.Mutex
	next int
	all  []*session // oldest first
	// dir holds one file for each session, in which an agent's hooks write
	// what it is doing. It is made when the first session starts.
	dir string
}

// session is one program on a terminal of its own.
type session struct {
	marker   string
	activity string // the file the session's activity is written to, or ""
	cmd      *exec.Cmd
	tty      *os.File // the helper's end of the terminal
	ended    chan struct{}

	// sig is held to send a signal to the session's processes. over is set,
	// under it, once the program has been collected: from then on its PID
	// may belong to something else and nothing is sent any more.
	sig  sync.Mutex
	over bool

	mu     sync.Mutex
	info   Session
	recent []byte // the last output, at most ReplaySize
	cut    bool   // output older than recent was dropped
	// What the dropped output asked of a terminal: the alternate screen,
	// how keys are reported. A terminal that attaches does not see it.
	before  termstate.Tracker
	clients map[*terminal]struct{}
	keys    keys // what is sent to the terminal, as far as it is typing
}

// terminal is one attached user.
type terminal struct {
	out  chan []byte
	gone chan struct{} // closed when it detached
	drop func()        // ends its connection, also when a write to it is stuck
}

// stallLimit is how long a terminal may fail to take output before it is
// disconnected. Until then the program waits for it, as it would for a real
// terminal that is slow to draw.
var stallLimit = 5 * time.Second

func (ss *sessions) start(req SessionRequest) (Session, error) {
	switch {
	case req.Name != "" && !sessionName.MatchString(req.Name):
		return Session{}, errors.New("a session name is 1 to 32 lower-case letters, digits and hyphens, and starts with a letter")
	case !sessionKind.MatchString(req.Kind):
		return Session{}, fmt.Errorf("invalid session kind %q", req.Kind)
	case req.Term != "" && !termName.MatchString(req.Term):
		return Session{}, fmt.Errorf("invalid terminal type %q", req.Term)
	case len(req.Argv) > 0 && req.Argv[0] == "":
		return Session{}, errors.New("no command given")
	}
	argv := req.Argv
	if len(argv) == 0 {
		argv = loginShell()
	}
	term := req.Term
	if term == "" {
		term = DefaultTerm
	}
	size := &pty.Winsize{Rows: req.Rows, Cols: req.Cols}
	if size.Rows == 0 || size.Cols == 0 {
		size.Rows, size.Cols = 24, 80
	}
	mark := make([]byte, 8)
	if _, err := rand.Read(mark); err != nil {
		return Session{}, err
	}

	ss.mu.Lock()
	defer ss.mu.Unlock()
	running := 0
	for _, s := range ss.all {
		if info := s.snapshot(); info.State == SessionRunning {
			running++
			if req.Name != "" && info.Name == req.Name {
				return Session{}, fmt.Errorf("a running session is already named %q", req.Name)
			}
		}
	}
	if running >= MaxSessions {
		return Session{}, fmt.Errorf("%d sessions are already running in this environment, which is the most allowed", running)
	}
	id := strconv.Itoa(ss.next + 1)

	s := &session{
		marker:  SessionIDVar + "=" + hex.EncodeToString(mark),
		ended:   make(chan struct{}),
		clients: map[*terminal]struct{}{},
	}
	s.cmd = exec.Command(argv[0], argv[1:]...)
	s.cmd.Dir = req.Dir
	for _, kv := range os.Environ() {
		if !bytes.HasPrefix([]byte(kv), []byte("TERM=")) {
			s.cmd.Env = append(s.cmd.Env, kv)
		}
	}
	for k, v := range req.Env {
		s.cmd.Env = append(s.cmd.Env, k+"="+v)
	}
	s.cmd.Env = append(s.cmd.Env, "TERM="+term, s.marker)
	// Without the directory the session runs all the same, and says nothing
	// about what it does.
	if ss.dir == "" {
		ss.dir, _ = os.MkdirTemp("", "habitat-sessions-")
	}
	if ss.dir != "" {
		s.activity = filepath.Join(ss.dir, id)
		os.Remove(s.activity) // of an earlier helper in this container
		s.cmd.Env = append(s.cmd.Env, ActivityVar+"="+s.activity)
	}
	// The program becomes the leader of a new session with this terminal as
	// its controlling terminal, as under a terminal emulator.
	tty, err := pty.StartWithSize(s.cmd, size)
	if err != nil {
		return Session{}, err
	}
	s.tty = tty
	s.info = Session{
		ID: id, Name: req.Name, Kind: req.Kind, Argv: argv, Term: term, State: SessionRunning,
		PID: s.cmd.Process.Pid, StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
	ss.next++
	ss.all = append(ss.all, s)
	ss.forget()
	// Taken before run starts: a program that ends at once has run writing
	// the same fields.
	info := s.info
	go s.run()
	return info, nil
}

// forget drops the oldest ended sessions beyond KeptSessions. ss.mu is held.
func (ss *sessions) forget() {
	ended := 0
	for _, s := range ss.all {
		if s.snapshot().State == SessionEnded {
			ended++
		}
	}
	kept := ss.all[:0]
	for _, s := range ss.all {
		if ended > KeptSessions && s.snapshot().State == SessionEnded {
			ended--
			continue
		}
		kept = append(kept, s)
	}
	ss.all = kept
}

func (ss *sessions) list() []Session {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	out := make([]Session, 0, len(ss.all))
	for _, s := range ss.all {
		out = append(out, s.report())
	}
	return out
}

// find returns the session with this ID, or else the newest one with this
// name, a running one first.
func (ss *sessions) find(ref string) (*session, error) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	var named *session
	for _, s := range ss.all {
		info := s.snapshot()
		if info.ID == ref {
			return s, nil
		}
		if info.Name == ref && (named == nil || info.State == SessionRunning || named.snapshot().State == SessionEnded) {
			named = s
		}
	}
	if named == nil {
		return nil, fmt.Errorf("%w: %q", errNoSession, ref)
	}
	return named, nil
}

// remove ends a session if it runs and takes it off the list.
func (ss *sessions) remove(ref string) (Session, error) {
	s, err := ss.find(ref)
	if err != nil {
		return Session{}, err
	}
	// Both steps are taken here, for the session found here. Whoever asks
	// could not take the second one itself: by then this helper may be
	// gone, and the same ID may be another session of the next one.
	outcome := OutcomeRemoved
	if s.snapshot().State != SessionEnded {
		s.end()
		outcome = OutcomeStopped
	}
	ss.mu.Lock()
	for i, x := range ss.all {
		if x == s {
			ss.all = append(ss.all[:i], ss.all[i+1:]...)
			break
		}
	}
	ss.mu.Unlock()
	info := s.snapshot()
	info.Outcome = outcome
	return info, nil
}

// endAll ends every running session. It is for the helper's own shutdown.
func (ss *sessions) endAll() {
	ss.mu.Lock()
	all := append([]*session(nil), ss.all...)
	ss.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range all {
		select {
		case <-s.ended:
			continue
		default:
		}
		wg.Add(1)
		go func() { defer wg.Done(); s.end() }()
	}
	wg.Wait()
}

func (s *session) snapshot() Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	info := s.info
	info.Attached = len(s.clients)
	return info
}

// report is snapshot with what the agent in the session says about itself,
// and what is needed to judge that, for the list of sessions.
func (s *session) report() Session {
	info := s.snapshot()
	if s.activity == "" || info.State != SessionRunning {
		return info
	}
	info.Activity = readActivity(s.activity)
	if a := info.Activity; a != nil && a.State == ActivityInterrupted && a.Prompted != "" {
		since, _ := time.Parse(time.RFC3339Nano, a.Prompted)
		if n, err := startedSince(s.marker, s.cmd.Process.Pid, since); err == nil {
			info.Late = &n
		}
	}
	return info
}

// run follows the session to its end.
func (s *session) run() {
	read := make(chan struct{})
	go func() {
		defer close(read)
		buf := make([]byte, 16<<10)
		for {
			n, err := s.tty.Read(buf)
			if n > 0 {
				s.output(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	// The program is collected only after the last signal was sent, so that
	// its PID still means this session for every signal (see waitExited).
	held := waitExited(s.cmd.Process.Pid)
	if !held {
		s.cmd.Wait()
	}
	// What the program wrote last is still read. Something it left behind
	// that keeps the terminal open must not keep the session open.
	select {
	case <-read:
	case <-time.After(500 * time.Millisecond):
	}
	// What the session started ends with it.
	s.sig.Lock()
	syscall.Kill(-s.cmd.Process.Pid, syscall.SIGHUP)
	syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
	s.over = true
	s.sig.Unlock()
	if held {
		s.cmd.Wait()
	}
	killMarked(s.marker)
	if s.activity != "" {
		os.Remove(s.activity)
	}
	s.tty.Close()
	select {
	case <-read:
	case <-time.After(time.Second):
	}

	s.mu.Lock()
	s.info.State = SessionEnded
	s.info.EndedAt = time.Now().UTC().Format(time.RFC3339)
	s.info.ExitCode = s.cmd.ProcessState.ExitCode()
	if ws, ok := s.cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		s.info.Signal = ws.Signal().String()
		s.info.ExitCode = 128 + int(ws.Signal())
	}
	s.mu.Unlock()
	close(s.ended)
}

// output keeps what the program wrote and passes it to whoever is attached.
// It is called from one goroutine only.
func (s *session) output(p []byte) {
	chunk := bytes.Clone(p)
	s.mu.Lock()
	s.info.Output = time.Now().UTC().Format(time.RFC3339Nano)
	s.recent = append(s.recent, chunk...)
	if over := len(s.recent) - ReplaySize; over > 0 {
		s.before.Write(s.recent[:over])
		s.recent = append(s.recent[:0], s.recent[over:]...)
		s.cut = true
	}
	clients := make([]*terminal, 0, len(s.clients))
	for t := range s.clients {
		clients = append(clients, t)
	}
	s.mu.Unlock()

	for _, t := range clients {
		select {
		case t.out <- chunk:
			continue
		default:
		}
		stall := time.NewTimer(stallLimit)
		select {
		case t.out <- chunk:
		case <-t.gone:
		case <-stall.C:
			// A terminal that does not read must not hold up the program and
			// the other terminals for good. It can attach again.
			// Its connection is closed from here: whoever serves it is most
			// likely stuck writing to it, and would not notice anything else.
			s.mu.Lock()
			delete(s.clients, t)
			s.mu.Unlock()
			t.drop()
		}
		stall.Stop()
	}
}

// replay returns the recent output for a terminal that attaches. s.mu is held.
func (s *session) replay() []byte {
	out := s.recent
	// The cut may have fallen in the middle of a line or of a control
	// sequence. Start at the next line instead.
	if s.cut {
		asked := s.before.Clone()
		if i := bytes.IndexByte(out, '\n'); i >= 0 {
			asked.Write(out[:i+1])
			out = out[i+1:]
		}
		// The terminal is first put the way the program left it, or a
		// program that draws on the whole screen would be shown on the
		// wrong screen and get its keys in another form.
		return append(asked.Enter(), out...)
	}
	return bytes.Clone(out)
}

// signal sends a signal to the session's process group, and to the group
// that has its terminal if that is another one. Nothing is sent once the
// program is over: its PID may have been given to something unrelated.
func (s *session) signal(sig syscall.Signal, foreground bool) {
	s.sig.Lock()
	defer s.sig.Unlock()
	if s.over {
		return
	}
	pid := s.cmd.Process.Pid
	syscall.Kill(-pid, sig)
	if foreground {
		if fg, err := s.foreground(); err == nil && fg != pid {
			syscall.Kill(-fg, sig)
		}
	}
}

// end stops a session and waits until it is over. One that is already over
// is left alone.
func (s *session) end() {
	// As when a terminal window is closed.
	s.signal(syscall.SIGHUP, true)
	select {
	case <-s.ended:
		return
	case <-time.After(killGrace):
	}
	s.signal(syscall.SIGKILL, false)
	<-s.ended
}

// foreground returns the process group that currently has the terminal.
func (s *session) foreground() (int, error) {
	sc, err := s.tty.SyscallConn()
	if err != nil {
		return 0, err
	}
	var pgrp int
	var ierr error
	if err := sc.Control(func(fd uintptr) { pgrp, ierr = unix.IoctlGetInt(int(fd), unix.TIOCGPGRP) }); err != nil {
		return 0, err
	}
	if ierr != nil || pgrp <= 0 {
		return 0, fmt.Errorf("no foreground process group: %v", ierr)
	}
	return pgrp, nil
}

// resize sets the terminal's size. With redraw, the program in front is told
// that the size changed even if it did not, which makes a full-screen program
// draw its screen again for a terminal that has just attached.
func (s *session) resize(rows, cols uint16, redraw bool) {
	if rows == 0 || cols == 0 {
		return
	}
	pty.Setsize(s.tty, &pty.Winsize{Rows: rows, Cols: cols})
	if redraw {
		s.sig.Lock()
		if fg, err := s.foreground(); err == nil && !s.over {
			syscall.Kill(-fg, syscall.SIGWINCH)
		}
		s.sig.Unlock()
	}
}

// attach connects one terminal until it goes away or the session ends.
func (s *session) attach(ctx context.Context, conn stream.Conn) {
	defer conn.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	t := &terminal{out: make(chan []byte, 64), gone: make(chan struct{})}
	// Ending the context interrupts a write that is under way, and closing
	// the connection covers a connection that does not heed its context.
	t.drop = func() { cancel(); conn.Close() }
	defer close(t.gone)
	s.mu.Lock()
	past := s.replay()
	s.clients[t] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.clients, t)
		s.mu.Unlock()
	}()

	// Every write to the terminal has the same limit, whatever it carries:
	// the earlier output, what the program writes now, or the last frame. A
	// terminal that takes nothing is let go of even when the session is
	// quiet or over and no new output would ever show that it is stuck.
	write := func(f stream.Frame) error {
		stall := time.AfterFunc(stallLimit, t.drop)
		defer stall.Stop()
		return conn.Send(ctx, f)
	}
	send := func(p []byte) error {
		for len(p) > 0 {
			n := min(len(p), stream.MaxData)
			if err := write(stream.Frame{Type: stream.Output, Data: p[:n]}); err != nil {
				return err
			}
			p = p[n:]
		}
		return nil
	}
	if send(past) != nil {
		return
	}

	gone := make(chan struct{})
	go func() {
		defer close(gone)
		first := true
		for {
			f, err := conn.Recv(ctx)
			if err != nil {
				return
			}
			switch f.Type {
			case stream.Input:
				select {
				case <-s.ended:
				default:
					s.mu.Lock()
					s.keys.feed(f.Data)
					s.info.Draft = s.keys.draft
					s.mu.Unlock()
					s.tty.Write(f.Data)
				}
			case stream.Resize:
				if rows, cols, ok := f.Size(); ok {
					s.resize(rows, cols, first)
					first = false
				}
			}
		}
	}()

	for {
		select {
		case p := <-t.out:
			if send(p) != nil {
				return
			}
		case <-s.ended:
			// Everything was queued before the session was marked ended.
			for {
				select {
				case p := <-t.out:
					if send(p) != nil {
						return
					}
					continue
				default:
				}
				break
			}
			info := s.snapshot()
			write(stream.ExitFrame(stream.Status{Ended: true, ExitCode: info.ExitCode, Signal: info.Signal}))
			return
		case <-gone:
			return
		case <-ctx.Done():
			return
		}
	}
}

// loginShell is what a session runs when no program is named.
func loginShell() []string {
	for _, sh := range []string{"/bin/bash", "/usr/bin/bash"} {
		if _, err := os.Stat(sh); err == nil {
			return []string{sh, "-l"}
		}
	}
	return []string{"/bin/sh"}
}

func (s *Server) handleSessionStart(w http.ResponseWriter, r *http.Request) {
	var req SessionRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request body: %w", err))
		return
	}
	info, err := s.sess.start(req)
	if err != nil {
		s.Log.Info("session refused", "error", err)
		writeError(w, http.StatusUnprocessableEntity, err)
		return
	}
	s.Log.Info("session started", "id", info.ID, "kind", info.Kind, "command", info.Argv[0])
	writeJSON(w, http.StatusCreated, info)
}

func (s *Server) handleSessionList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.sess.list())
}

func (s *Server) handleSessionRemove(w http.ResponseWriter, r *http.Request) {
	info, err := s.sess.remove(r.PathValue("ref"))
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	s.Log.Info("session removed", "id", info.ID, "exitCode", info.ExitCode)
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleSessionAttach(w http.ResponseWriter, r *http.Request) {
	sess, err := s.sess.find(r.PathValue("ref"))
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	// Not the request's context: that one ends when this function returns,
	// and the helper's own ends the stream when the helper stops.
	sess.attach(s.base(), stream.WS(ws))
}
