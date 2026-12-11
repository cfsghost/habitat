package api

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cfsghost/habitat/internal/stream"

	"github.com/cfsghost/habitat/internal/version"
)

type fakeStore struct{}

func (fakeStore) Versions(context.Context) (int, int, error) { return 3, 7, nil }

type fakeDocker struct{}

func (fakeDocker) Info(context.Context) Docker { return Docker{Reachable: true, Version: "1.2.3"} }

func TestVersionOverUnixSocket(t *testing.T) {
	// Unix socket paths are short-limited, so do not use t.TempDir here.
	dir, err := os.MkdirTemp("/tmp", "hbt")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "sub", "h.sock")

	ctx, cancel := context.WithCancel(context.Background())
	srv := &Server{Store: fakeStore{}, Docker: fakeDocker{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, sock) }()

	c := NewClient(sock)
	var v VersionInfo
	for i := 0; ; i++ {
		if v, err = c.Version(ctx); err == nil {
			break
		}
		if i > 100 {
			t.Fatalf("server did not answer: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if v.APIVersion != version.APIVersion || v.DataVersion != 3 || v.SchemaVersion != 7 || v.Docker.Version != "1.2.3" {
		t.Fatalf("unexpected response: %+v", v)
	}
	if fi, err := os.Stat(sock); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode: %v %v", fi.Mode().Perm(), err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

type fakeEnvs struct {
	Environments
	far stream.Conn
}

func (f *fakeEnvs) SessionAttach(_ context.Context, name, session string) (stream.Conn, error) {
	if session != "1" {
		return nil, fmt.Errorf("%w: no such session: %q", ErrInvalid, session)
	}
	near, far := stream.Pair()
	f.far = far
	return near, nil
}

// A terminal stream passes through the API in both directions, and only the
// frames that belong to each direction.
func TestSessionAttachOverTheAPI(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "hbt")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "h.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	envs := &fakeEnvs{}
	srv := &Server{Store: fakeStore{}, Docker: fakeDocker{}, Environments: envs, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	done := make(chan error, 1)
	serveCtx, stop := context.WithCancel(ctx)
	go func() { done <- srv.Serve(serveCtx, sock) }()
	c := NewClient(sock)
	for i := 0; ; i++ {
		if _, err = c.Version(ctx); err == nil {
			break
		}
		if i > 100 {
			t.Fatalf("server did not answer: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := c.Attach(ctx, "web", "2"); err == nil || !strings.Contains(err.Error(), "no such session") {
		t.Errorf("a refusal did not arrive as one: %v", err)
	}

	conn, err := c.Attach(ctx, "web", "1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	far := envs.far
	conn.Send(ctx, stream.Frame{Type: stream.Input, Data: []byte("typed")})
	conn.Send(ctx, stream.ResizeFrame(50, 160))
	if f, err := far.Recv(ctx); err != nil || f.Type != stream.Input || string(f.Data) != "typed" {
		t.Fatalf("%+v, %v", f, err)
	}
	if f, _ := far.Recv(ctx); f.Type != stream.Resize {
		t.Fatalf("%+v", f)
	} else if rows, cols, ok := f.Size(); !ok || rows != 50 || cols != 160 {
		t.Errorf("size %d x %d", rows, cols)
	}
	far.Send(ctx, stream.Frame{Type: stream.Output, Data: []byte("shown")})
	if f, err := conn.Recv(ctx); err != nil || f.Type != stream.Output || string(f.Data) != "shown" {
		t.Fatalf("%+v, %v", f, err)
	}
	// The session's side may not send what only the user's side may.
	far.Send(ctx, stream.Frame{Type: stream.Input, Data: []byte("forged")})
	if f, err := conn.Recv(ctx); err == nil {
		t.Errorf("a frame of the wrong direction was passed on: %+v", f)
	}

	// The end of the session is the last thing passed on.
	conn2, err := c.Attach(ctx, "web", "1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	envs.far.Send(ctx, stream.ExitFrame(stream.Status{Ended: true, ExitCode: 4}))
	f, err := conn2.Recv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := f.Status(); err != nil || !st.Ended || st.ExitCode != 4 {
		t.Errorf("%+v, %v", st, err)
	}

	// Stopping the server ends open streams instead of waiting for them.
	conn3, err := c.Attach(ctx, "web", "1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn3.Close()
	stop()
	if err := <-done; err != nil {
		t.Errorf("shutdown: %v", err)
	}
	if _, err := conn3.Recv(ctx); err == nil {
		t.Error("the stream outlived the server")
	}
}

type fakeLogin struct {
	Environments
	far      stream.Conn
	asked    LoginRequest
	loggedIn bool
}

func (f *fakeLogin) AgentLogin(_ context.Context, agent string, req LoginRequest) (stream.Conn, error) {
	if agent != "claude-code" {
		return nil, fmt.Errorf("%w: no such agent: %q", ErrInvalid, agent)
	}
	near, far := stream.Pair()
	f.far, f.asked = far, req
	return near, nil
}

func (f *fakeLogin) AgentLoginStatus(context.Context, string) (Login, error) {
	return Login{Agent: "claude-code", LoggedIn: f.loggedIn, Method: "claude.ai"}, nil
}

func (f *fakeLogin) AgentLogout(context.Context, string) error {
	f.loggedIn = false
	return nil
}

// The login is a terminal stream like a session's, and the two questions
// beside it are plain requests.
func TestLoginOverTheAPI(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "hbt")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "h.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	envs := &fakeLogin{loggedIn: true}
	srv := &Server{Store: fakeStore{}, Docker: fakeDocker{}, Environments: envs, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	go srv.Serve(ctx, sock)
	c := NewClient(sock)
	for i := 0; ; i++ {
		if _, err = c.Version(ctx); err == nil {
			break
		}
		if i > 100 {
			t.Fatalf("server did not answer: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := c.AgentLogin(ctx, "codex", LoginRequest{}); err == nil || !strings.Contains(err.Error(), "no such agent") {
		t.Errorf("a refusal did not arrive as one: %v", err)
	}
	conn, err := c.AgentLogin(ctx, "claude-code", LoginRequest{Term: "xterm-256color", Rows: 40, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if envs.asked != (LoginRequest{Term: "xterm-256color", Rows: 40, Cols: 120}) {
		t.Errorf("asked with %+v", envs.asked)
	}
	conn.Send(ctx, stream.Frame{Type: stream.Input, Data: []byte("code")})
	if f, err := envs.far.Recv(ctx); err != nil || string(f.Data) != "code" {
		t.Fatalf("%+v, %v", f, err)
	}
	envs.far.Send(ctx, stream.Frame{Type: stream.Output, Data: []byte("Login successful")})
	if f, err := conn.Recv(ctx); err != nil || string(f.Data) != "Login successful" {
		t.Fatalf("%+v, %v", f, err)
	}

	if l, err := c.AgentLoginStatus(ctx, "claude-code"); err != nil || !l.LoggedIn || l.Method != "claude.ai" {
		t.Fatalf("%+v, %v", l, err)
	}
	if err := c.AgentLogout(ctx, "claude-code"); err != nil {
		t.Fatal(err)
	}
	if l, err := c.AgentLoginStatus(ctx, "claude-code"); err != nil || l.LoggedIn {
		t.Fatalf("%+v, %v", l, err)
	}
}
