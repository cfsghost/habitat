package helper

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// serve runs a helper on a socket in a short temporary directory (socket
// paths have a small length limit) and returns the socket's path.
func serve(t *testing.T) string {
	t.Helper()
	socket, _ := serveStop(t)
	return socket
}

// serveStop is serve, and also returns a function that stops the helper and
// waits for it. It may be called more than once.
func serveStop(t *testing.T) (string, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "hp")
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, SocketName)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- (&Server{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}).Serve(ctx, socket)
	}()
	var once sync.Once
	stop := func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(func() {
		stop()
		os.RemoveAll(dir)
	})
	for i := 0; ; i++ {
		if _, err := NewClient(socket).Info(context.Background()); err == nil {
			return socket, stop
		}
		if i > 200 {
			t.Fatal("the helper did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

var bg = context.Background()

func sh(script string) ExecRequest { return ExecRequest{Argv: []string{"sh", "-c", script}} }

func TestInfo(t *testing.T) {
	socket := serve(t)
	info, err := NewClient(socket).Info(bg)
	if err != nil {
		t.Fatal(err)
	}
	if info.UID != os.Getuid() || info.GID != os.Getgid() || info.PID != os.Getpid() || !slices.Equal(info.Protocols, Protocols) {
		t.Errorf("info = %+v", info)
	}
	// Only the owner may connect.
	fi, err := os.Stat(socket)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("socket mode = %v, %v", fi.Mode(), err)
	}
}

func TestExec(t *testing.T) {
	c := NewClient(serve(t))
	dir := t.TempDir()

	res, err := c.Exec(bg, sh("echo out; echo err >&2; exit 7"))
	if err != nil || res.ExitCode != 7 || string(res.Stdout) != "out\n" || string(res.Stderr) != "err\n" || res.TimedOut || res.Signal != "" {
		t.Errorf("plain: %+v, %v", res, err)
	}

	req := sh(`pwd -P; echo "$GREETING"; cat`)
	req.Dir, req.Env, req.Stdin = dir, map[string]string{"GREETING": "hello"}, []byte("from stdin")
	res, err = c.Exec(bg, req)
	real, _ := filepath.EvalSymlinks(dir)
	if err != nil || string(res.Stdout) != real+"\nhello\nfrom stdin" {
		t.Errorf("dir, env, stdin: %q, %v", res.Stdout, err)
	}

	// Without input the command reads end of file at once and does not hang.
	if res, err = c.Exec(bg, sh("cat; echo done")); err != nil || string(res.Stdout) != "done\n" {
		t.Errorf("no stdin: %+v, %v", res, err)
	}

	// Bytes that are not text come back unchanged.
	if res, err = c.Exec(bg, sh(`printf '\377\000\001'`)); err != nil || !bytes.Equal(res.Stdout, []byte{0xff, 0, 1}) {
		t.Errorf("binary output: %v, %v", res.Stdout, err)
	}

	res, err = c.Exec(bg, sh("kill -TERM $$"))
	if err != nil || res.ExitCode != 128+int(syscall.SIGTERM) || res.Signal == "" {
		t.Errorf("signal: %+v, %v", res, err)
	}
}

func TestExecRefusals(t *testing.T) {
	c := NewClient(serve(t))
	for name, req := range map[string]ExecRequest{
		"no command":       {},
		"empty command":    {Argv: []string{""}},
		"missing program":  {Argv: []string{"habitat-no-such-program"}},
		"missing dir":      {Argv: []string{"true"}, Dir: "/habitat/no/such/dir"},
		"negative timeout": {Argv: []string{"true"}, TimeoutSeconds: -1},
		"timeout too long": {Argv: []string{"true"}, TimeoutSeconds: MaxExecTimeout + 1},
		"stdin too large":  {Argv: []string{"true"}, Stdin: make([]byte, MaxStdin+1)},
	} {
		if _, err := c.Exec(bg, req); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestExecOutputIsCapped(t *testing.T) {
	c := NewClient(serve(t))
	res, err := c.Exec(bg, sh("head -c 3000000 /dev/zero; echo small >&2"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stdout) != MaxOutput || !res.StdoutTruncated || string(res.Stderr) != "small\n" || res.StderrTruncated || res.ExitCode != 0 {
		t.Errorf("stdout %d bytes, truncated %v, stderr %q, truncated %v, exit %d",
			len(res.Stdout), res.StdoutTruncated, res.Stderr, res.StderrTruncated, res.ExitCode)
	}
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// waitGone waits for a process to disappear.
func waitGone(t *testing.T, what string, pid int) {
	t.Helper()
	for i := 0; alive(pid); i++ {
		if i > 500 {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("%s (pid %d) is still running", what, pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	for i := 0; ; i++ {
		b, _ := os.ReadFile(path)
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			return pid
		}
		if i > 500 {
			t.Fatalf("no pid in %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestExecTimeoutEndsEverythingTheCommandStarted(t *testing.T) {
	c := NewClient(serve(t))
	pidFile := filepath.Join(t.TempDir(), "pid")
	// The inner sleep ignores SIGTERM's default only by being a separate
	// process: it must be ended along with the shell that started it.
	req := sh(`sleep 300 & echo $! > ` + pidFile + `; echo started; wait`)
	req.TimeoutSeconds = 1
	start := time.Now()
	res, err := c.Exec(bg, req)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || res.ExitCode == 0 || string(res.Stdout) != "started\n" {
		t.Errorf("result = %+v", res)
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Errorf("took %s", took)
	}
	waitGone(t, "the command's child", readPID(t, pidFile))
}

func TestExecEndsWhenTheCallerGoesAway(t *testing.T) {
	c := NewClient(serve(t))
	pidFile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancel(bg)
	errc := make(chan error, 1)
	go func() {
		_, err := c.Exec(ctx, sh(`echo $$ > `+pidFile+`; exec sleep 300`))
		errc <- err
	}()
	pid := readPID(t, pidFile)
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	waitGone(t, "the command", pid)
}

// A child left in the background must neither hold the reply nor survive it.
func TestExecDoesNotWaitForBackgroundChildren(t *testing.T) {
	c := NewClient(serve(t))
	pidFile := filepath.Join(t.TempDir(), "pid")
	start := time.Now()
	res, err := c.Exec(bg, sh(`sleep 300 & echo $! > `+pidFile+`; echo done`))
	if err != nil || string(res.Stdout) != "done\n" || res.ExitCode != 0 {
		t.Fatalf("%+v, %v", res, err)
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Errorf("took %s", took)
	}
	waitGone(t, "the background child", readPID(t, pidFile))
}

func TestServeReplacesAStaleSocketAndRemovesItsOwn(t *testing.T) {
	dir, _ := os.MkdirTemp("", "hp")
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, SocketName)
	os.WriteFile(socket, []byte("stale"), 0o644)
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)
	go func() { done <- (&Server{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}).Serve(ctx, socket) }()
	for i := 0; ; i++ {
		if _, err := NewClient(socket).Info(bg); err == nil {
			break
		}
		if i > 200 {
			t.Fatal("the helper did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Serve: %v", err)
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket left behind: %v", err)
	}
}

func TestClientAcceptsOnlyARealSocket(t *testing.T) {
	real := serve(t)
	dir, _ := os.MkdirTemp("", "hp")
	defer os.RemoveAll(dir)

	link := filepath.Join(dir, "link.sock")
	os.Symlink(real, link)
	if _, err := NewClient(link).Info(bg); !errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("symbolic link to a working socket: %v", err)
	}
	file := filepath.Join(dir, "file.sock")
	os.WriteFile(file, nil, 0o644)
	if _, err := NewClient(file).Info(bg); !errors.Is(err, ErrUnreachable) {
		t.Errorf("regular file: %v", err)
	}
	if _, err := NewClient(filepath.Join(dir, "missing.sock")).Info(bg); !errors.Is(err, ErrUnreachable) {
		t.Errorf("missing: %v", err)
	}
	// A socket file nobody listens on.
	dead := filepath.Join(dir, "dead.sock")
	ln, err := net.Listen("unix", dead)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
	if _, err := NewClient(dead).Info(bg); !errors.Is(err, ErrUnreachable) {
		t.Errorf("dead socket: %v", err)
	}
}

func TestCommonProtocol(t *testing.T) {
	for _, c := range []struct {
		ours, theirs []int
		want         int
	}{
		{[]int{1}, []int{1}, 1},
		{[]int{1, 2}, []int{1}, 1},
		{[]int{1, 2, 3}, []int{2, 3, 4}, 3},
		{[]int{1}, []int{2}, 0},
		{[]int{1}, nil, 0},
		{[]int{1}, []int{0}, 0},
	} {
		got, err := Common(c.ours, c.theirs, "x")
		if got != c.want || (c.want == 0) != errors.Is(err, ErrProtocol) {
			t.Errorf("Common(%v, %v) = %d, %v", c.ours, c.theirs, got, err)
		}
	}
}

func TestInstall(t *testing.T) {
	root := t.TempDir()
	os.Mkdir(filepath.Join(root, StoreDir), 0o755)
	src := filepath.Join(t.TempDir(), "prog")
	os.WriteFile(src, []byte("build one"), 0o600)

	id, err := Install(root, src)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, StoreDir, id, BinaryName)
	fi, err := os.Stat(bin)
	if err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("installed program: %v, %v", fi, err)
	}
	if !Installed(root, id) || Installed(root, "0000000000000000") || Installed(root, "../"+id) || Installed(root, "") {
		t.Error("Installed gives wrong answers")
	}
	if again, err := Install(root, src); err != nil || again != id {
		t.Errorf("second install: %q, %v", again, err)
	}

	// A damaged copy is replaced.
	os.WriteFile(bin, []byte("damaged"), 0o755)
	if _, err := Install(root, src); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(bin); string(b) != "build one" {
		t.Errorf("content after repair: %q", b)
	}

	// Another build gets another directory and leaves the first alone.
	os.WriteFile(src, []byte("build two"), 0o600)
	id2, err := Install(root, src)
	if err != nil || id2 == id || !Installed(root, id) || !Installed(root, id2) {
		t.Fatalf("second build: %q, %v", id2, err)
	}

	if err := Prune(root, map[string]bool{id2: true}); err != nil {
		t.Fatal(err)
	}
	if Installed(root, id) || !Installed(root, id2) {
		t.Error("Prune removed the wrong build")
	}
	if left, _ := os.ReadDir(filepath.Join(root, StoreDir)); len(left) != 1 {
		t.Errorf("left: %v", left)
	}
	if _, err := Install(root, filepath.Join(root, "missing")); err == nil {
		t.Error("installing a missing program succeeded")
	}
}
