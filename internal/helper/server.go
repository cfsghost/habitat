package helper

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/cfsghost/habitat/internal/version"
)

// Server is the helper's side of the protocol.
type Server struct {
	Log *slog.Logger

	sess sessions
	mu   sync.Mutex
	ctx  context.Context // set by Serve
}

// base is the context that lasts as long as the helper serves.
func (s *Server) base() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /info", s.handleInfo)
	mux.HandleFunc("POST /v1/exec", s.handleExec)
	mux.HandleFunc("GET /v1/sessions", s.handleSessionList)
	mux.HandleFunc("POST /v1/sessions", s.handleSessionStart)
	mux.HandleFunc("DELETE /v1/sessions/{ref}", s.handleSessionRemove)
	mux.HandleFunc("GET /v1/sessions/{ref}/attach", s.handleSessionAttach)
	return mux
}

// Serve listens on the socket until ctx is cancelled. Commands and sessions
// still running then are ended. A socket file left by an earlier run is replaced.
func (s *Server) Serve(ctx context.Context, socket string) error {
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove old socket: %w", err)
	}
	// Only this user may connect, from the moment the socket exists.
	old := syscall.Umask(0o177)
	ln, err := net.Listen("unix", socket)
	syscall.Umask(old)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", socket, err)
	}
	s.mu.Lock()
	s.ctx = ctx
	s.mu.Unlock()
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// Requests inherit ctx, so shutting down ends running commands.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	s.Log.Info("helper listening", "socket", socket, "version", version.Version, "uid", os.Getuid())
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.Shutdown(shut)
	s.sess.endAll()
	os.Remove(socket)
	return nil
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	dir, _ := os.Getwd()
	writeJSON(w, http.StatusOK, Info{
		Version:   version.Version,
		Commit:    version.Commit,
		Protocols: Protocols,
		PID:       os.Getpid(),
		UID:       os.Getuid(),
		GID:       os.Getgid(),
		Home:      os.Getenv("HOME"),
		Dir:       dir,
	})
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	var req ExecRequest
	// Stdin travels base64-encoded, which is a third larger.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2*MaxStdin+(1<<20))).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request body: %w", err))
		return
	}
	res, err := run(r.Context(), req)
	if err != nil {
		s.Log.Info("exec refused", "error", err)
		writeError(w, http.StatusUnprocessableEntity, err)
		return
	}
	s.Log.Info("exec", "command", req.Argv[0], "exitCode", res.ExitCode, "timedOut", res.TimedOut)
	writeJSON(w, http.StatusOK, res)
}

// killGrace is how long a command gets to end after SIGTERM before SIGKILL.
const killGrace = 2 * time.Second

// run runs the command to completion. An error means the command was not run.
func run(ctx context.Context, req ExecRequest) (ExecResult, error) {
	var res ExecResult
	switch {
	case len(req.Argv) == 0 || req.Argv[0] == "":
		return res, errors.New("no command given")
	case len(req.Stdin) > MaxStdin:
		return res, fmt.Errorf("input is larger than %d bytes", MaxStdin)
	case req.TimeoutSeconds < 0 || req.TimeoutSeconds > MaxExecTimeout:
		return res, fmt.Errorf("timeout must be between 0 and %d seconds", MaxExecTimeout)
	}
	timeout := req.TimeoutSeconds
	if timeout == 0 {
		timeout = DefaultExecTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	cmd := exec.Command(req.Argv[0], req.Argv[1:]...)
	cmd.Dir = req.Dir
	cmd.Env = os.Environ()
	for k, v := range req.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	// The marker lets everything the command starts be found afterwards.
	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return res, err
	}
	marker := ExecIDVar + "=" + hex.EncodeToString(id)
	cmd.Env = append(cmd.Env, marker)
	if len(req.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(req.Stdin)
	}
	stdout, stderr := &capped{max: MaxOutput}, &capped{max: MaxOutput}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// Its own process group, so that everything it starts can be ended with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A background child that keeps the output open must not hold the reply.
	cmd.WaitDelay = killGrace
	if err := cmd.Start(); err != nil {
		return res, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-ctx.Done():
		res.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(killGrace):
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
		}
	}
	// What the command started ends with it: first its process group, then
	// whatever left the group but still carries the command's marker.
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	killMarked(marker)

	res.ExitCode = cmd.ProcessState.ExitCode()
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		res.Signal = ws.Signal().String()
		res.ExitCode = 128 + int(ws.Signal())
	}
	res.Stdout, res.StdoutTruncated = stdout.result()
	res.Stderr, res.StderrTruncated = stderr.result()
	return res, nil
}

// capped keeps the first max bytes written to it and drops the rest, so a
// command that prints without end cannot fill the helper's memory.
type capped struct {
	mu        sync.Mutex
	max       int
	buf       []byte
	truncated bool
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if room := c.max - len(c.buf); room < len(p) {
		c.buf = append(c.buf, p[:room]...)
		c.truncated = true
	} else {
		c.buf = append(c.buf, p...)
	}
	return len(p), nil
}

func (c *capped) result() ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf, c.truncated
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, Error{Message: err.Error()})
}
