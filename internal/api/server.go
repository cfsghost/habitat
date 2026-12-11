package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/cfsghost/habitat/internal/version"
)

// VersionSource reports the versions of the stored data.
type VersionSource interface {
	Versions(ctx context.Context) (data, schema int, err error)
}

// DockerInfo reports on the Docker engine.
type DockerInfo interface {
	Info(ctx context.Context) Docker
}

// Server serves the Habitat API.
type Server struct {
	Store  VersionSource
	Docker DockerInfo
	Log    *slog.Logger
}

// Handler returns the HTTP handler for the API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/version", s.handleVersion)
	return mux
}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	data, schema, err := s.Store.Versions(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, VersionInfo{
		Version:       version.Version,
		Commit:        version.Commit,
		APIVersion:    version.APIVersion,
		DataVersion:   data,
		SchemaVersion: schema,
		Docker:        s.Docker.Info(r.Context()),
	})
}

// Serve listens on the Unix socket at path until ctx is cancelled.
func (s *Server) Serve(ctx context.Context, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// A socket file left by a previous run must be removed before listening.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove old socket: %w", err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return err
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	s.Log.Info("listening", "socket", path)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, Error{Message: err.Error()})
}
