package api

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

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
