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
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/cfsghost/habitat/internal/stream"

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

// Environments is the Environment Manager as the API uses it.
type Environments interface {
	Create(ctx context.Context, manifest []byte) (Environment, error)
	List(ctx context.Context) ([]Environment, error)
	Get(ctx context.Context, name string) (Environment, error)
	Start(ctx context.Context, name string) (Environment, error)
	Stop(ctx context.Context, name string) (Environment, error)
	Rebuild(ctx context.Context, name string) (Environment, error)
	Delete(ctx context.Context, name string) error
	Exec(ctx context.Context, name string, req ExecRequest) (ExecResult, error)

	// Shares: folders of the host opened to an Environment.
	Shares(ctx context.Context, name string) (Shares, error)
	ShareAdd(ctx context.Context, name string, req AddShare) (Share, error)
	// ShareRemove removes the share at a path in the Environment.
	ShareRemove(ctx context.Context, name, target string) (Share, error)

	// Sessions lists the sessions of one Environment, or of every running
	// one when name is empty.
	Sessions(ctx context.Context, name string) ([]Session, error)
	SessionStart(ctx context.Context, name string, req SessionRequest) (Session, error)
	// SessionRemove ends a session if it runs and takes it off the list.
	SessionRemove(ctx context.Context, name, session string) (Session, error)
	// SessionUpgrade moves an agent session to the version it should run.
	SessionUpgrade(ctx context.Context, name, session string) (Session, error)
	// SessionAttach connects to a session's terminal. ctx bounds only the
	// connecting.
	SessionAttach(ctx context.Context, name, session string) (stream.Conn, error)

	// Profiles: files and variables kept to be copied into Environments.
	Profiles(ctx context.Context) ([]ProfileInfo, error)
	Profile(ctx context.Context, name string) (Profile, error)
	ProfileChange(ctx context.Context, name string, req ProfileChange) (Profile, error)
	ProfileCapture(ctx context.Context, name string, req CaptureProfile) (CaptureResult, error)
	ProfileDelete(ctx context.Context, name string) error
	// ProfileApply copies a Profile into an Environment.
	ProfileApply(ctx context.Context, name string, req ApplyProfile) (ApplyResult, error)

	// The variables an Environment's sessions and commands start with.
	Vars(ctx context.Context, name string) (Vars, error)
	VarsChange(ctx context.Context, name string, req ChangeVars) (Vars, error)

	// Agents: the installed versions of an agent type, newest first.
	AgentVersions(ctx context.Context, agent string) ([]AgentVersion, error)
	AgentInstall(ctx context.Context, agent string, req InstallAgent) (AgentVersion, error)
	AgentSetDefault(ctx context.Context, agent, version string) (AgentVersion, error)
	AgentRemove(ctx context.Context, agent, version string) error

	// The agent's login, shared by every Environment.
	AgentLoginStatus(ctx context.Context, agent string) (Login, error)
	AgentLogout(ctx context.Context, agent string) error
	// AgentLogin starts the agent's own login command on a terminal. ctx
	// bounds only the starting; closing the connection ends the command.
	AgentLogin(ctx context.Context, agent string, req LoginRequest) (stream.Conn, error)
}

// Server serves the Habitat API.
type Server struct {
	Store        VersionSource
	Docker       DockerInfo
	Environments Environments
	Log          *slog.Logger

	mu  sync.Mutex
	ctx context.Context // set by Serve
}

// base is the context that lasts as long as the server serves.
func (s *Server) base() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

// Handler returns the HTTP handler for the API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/version", s.handleVersion)
	mux.HandleFunc("GET /v1/environments", s.handleEnvList)
	mux.HandleFunc("POST /v1/environments", s.handleEnvCreate)
	mux.HandleFunc("GET /v1/environments/{name}", s.handleEnvGet)
	mux.HandleFunc("DELETE /v1/environments/{name}", s.handleEnvDelete)
	mux.HandleFunc("POST /v1/environments/{name}/exec", s.handleEnvExec)
	mux.HandleFunc("GET /v1/environments/{name}/shares", s.handleShareList)
	mux.HandleFunc("POST /v1/environments/{name}/shares", s.handleShareAdd)
	mux.HandleFunc("DELETE /v1/environments/{name}/shares", s.handleShareRemove)
	mux.HandleFunc("GET /v1/sessions", s.handleSessionList)
	mux.HandleFunc("GET /v1/environments/{name}/sessions", s.handleSessionList)
	mux.HandleFunc("POST /v1/environments/{name}/sessions", s.handleSessionStart)
	mux.HandleFunc("DELETE /v1/environments/{name}/sessions/{session}", s.handleSessionRemove)
	mux.HandleFunc("GET /v1/environments/{name}/sessions/{session}/attach", s.handleSessionAttach)
	mux.HandleFunc("POST /v1/environments/{name}/sessions/{session}/upgrade", s.handleSessionUpgrade)
	mux.HandleFunc("POST /v1/environments/{name}/profiles", s.handleProfileApply)
	mux.HandleFunc("GET /v1/environments/{name}/vars", s.handleVars)
	mux.HandleFunc("POST /v1/environments/{name}/vars", s.handleVarsChange)
	mux.HandleFunc("POST /v1/environments/{name}/{action}", s.handleEnvAction)
	mux.HandleFunc("GET /v1/profiles", s.handleProfileList)
	mux.HandleFunc("GET /v1/profiles/{name}", s.handleProfileGet)
	mux.HandleFunc("POST /v1/profiles/{name}", s.handleProfileChange)
	mux.HandleFunc("DELETE /v1/profiles/{name}", s.handleProfileDelete)
	mux.HandleFunc("POST /v1/profiles/{name}/capture", s.handleProfileCapture)
	mux.HandleFunc("GET /v1/agents/{agent}/versions", s.handleAgentVersions)
	mux.HandleFunc("POST /v1/agents/{agent}/versions", s.handleAgentInstall)
	mux.HandleFunc("DELETE /v1/agents/{agent}/versions/{version}", s.handleAgentRemove)
	mux.HandleFunc("PUT /v1/agents/{agent}/default", s.handleAgentDefault)
	mux.HandleFunc("GET /v1/agents/{agent}/login", s.handleAgentLoginStatus)
	mux.HandleFunc("DELETE /v1/agents/{agent}/login", s.handleAgentLogout)
	mux.HandleFunc("GET /v1/agents/{agent}/login/attach", s.handleAgentLogin)
	return mux
}

// maxBody bounds a request body. A manifest is the largest thing sent.
const maxBody = 2 << 20

func (s *Server) handleEnvList(w http.ResponseWriter, r *http.Request) {
	envs, err := s.Environments.List(r.Context())
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusOK, envs)
}

func (s *Server) handleEnvCreate(w http.ResponseWriter, r *http.Request) {
	var req CreateEnvironment
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request body: %w", err))
		return
	}
	env, err := s.Environments.Create(r.Context(), []byte(req.Manifest))
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusCreated, env)
}

func (s *Server) handleEnvGet(w http.ResponseWriter, r *http.Request) {
	env, err := s.Environments.Get(r.Context(), r.PathValue("name"))
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusOK, env)
}

func (s *Server) handleEnvDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Environments.Delete(r.Context(), r.PathValue("name")); err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleShareList(w http.ResponseWriter, r *http.Request) {
	shares, err := s.Environments.Shares(r.Context(), r.PathValue("name"))
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusOK, shares)
}

func (s *Server) handleShareAdd(w http.ResponseWriter, r *http.Request) {
	var req AddShare
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request body: %w", err))
		return
	}
	share, err := s.Environments.ShareAdd(r.Context(), r.PathValue("name"), req)
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusCreated, share)
}

// The share is named by its path in the Environment, in the query: a path
// has slashes of its own.
func (s *Server) handleShareRemove(w http.ResponseWriter, r *http.Request) {
	share, err := s.Environments.ShareRemove(r.Context(), r.PathValue("name"), r.URL.Query().Get("target"))
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusOK, share)
}

func (s *Server) handleEnvAction(w http.ResponseWriter, r *http.Request) {
	var op func(context.Context, string) (Environment, error)
	switch r.PathValue("action") {
	case "start":
		op = s.Environments.Start
	case "stop":
		op = s.Environments.Stop
	case "rebuild":
		op = s.Environments.Rebuild
	default:
		writeError(w, http.StatusNotFound, fmt.Errorf("unknown action %q", r.PathValue("action")))
		return
	}
	env, err := op(r.Context(), r.PathValue("name"))
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusOK, env)
}

func (s *Server) handleSessionList(w http.ResponseWriter, r *http.Request) {
	list, err := s.Environments.Sessions(r.Context(), r.PathValue("name"))
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleSessionStart(w http.ResponseWriter, r *http.Request) {
	var req SessionRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request body: %w", err))
		return
	}
	sess, err := s.Environments.SessionStart(r.Context(), r.PathValue("name"), req)
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusCreated, sess)
}

func (s *Server) handleSessionUpgrade(w http.ResponseWriter, r *http.Request) {
	sess, err := s.Environments.SessionUpgrade(r.Context(), r.PathValue("name"), r.PathValue("session"))
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) handleSessionRemove(w http.ResponseWriter, r *http.Request) {
	sess, err := s.Environments.SessionRemove(r.Context(), r.PathValue("name"), r.PathValue("session"))
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

// handleSessionAttach joins the caller's WebSocket to the session's terminal
// in the Environment and passes frames between them.
func (s *Server) handleSessionAttach(w http.ResponseWriter, r *http.Request) {
	// First, so that a refusal is an ordinary error response.
	session, err := s.Environments.SessionAttach(r.Context(), r.PathValue("name"), r.PathValue("session"))
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		session.Close()
		return
	}
	// The session itself is in the Environment and is not affected when this
	// ends, for whatever reason.
	stream.Pipe(s.base(), stream.WS(ws), session)
}

func (s *Server) handleEnvExec(w http.ResponseWriter, r *http.Request) {
	var req ExecRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request body: %w", err))
		return
	}
	res, err := s.Environments.Exec(r.Context(), r.PathValue("name"), req)
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAgentVersions(w http.ResponseWriter, r *http.Request) {
	list, err := s.Environments.AgentVersions(r.Context(), r.PathValue("agent"))
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleAgentInstall(w http.ResponseWriter, r *http.Request) {
	var req InstallAgent
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request body: %w", err))
		return
	}
	// The download stops when whoever asked for it goes away.
	v, err := s.Environments.AgentInstall(r.Context(), r.PathValue("agent"), req)
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleAgentDefault(w http.ResponseWriter, r *http.Request) {
	var req SetAgentDefault
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request body: %w", err))
		return
	}
	v, err := s.Environments.AgentSetDefault(r.Context(), r.PathValue("agent"), req.Version)
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleAgentRemove(w http.ResponseWriter, r *http.Request) {
	if err := s.Environments.AgentRemove(r.Context(), r.PathValue("agent"), r.PathValue("version")); err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAgentLoginStatus(w http.ResponseWriter, r *http.Request) {
	l, err := s.Environments.AgentLoginStatus(r.Context(), r.PathValue("agent"))
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, http.StatusOK, l)
}

func (s *Server) handleAgentLogout(w http.ResponseWriter, r *http.Request) {
	if err := s.Environments.AgentLogout(r.Context(), r.PathValue("agent")); err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAgentLogin joins the caller's WebSocket to the terminal of the
// agent's login command. When either side goes away the command is ended.
func (s *Server) handleAgentLogin(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	size := func(key string) uint16 {
		n, _ := strconv.ParseUint(q.Get(key), 10, 16)
		return uint16(n)
	}
	login, err := s.Environments.AgentLogin(r.Context(), r.PathValue("agent"), LoginRequest{Term: q.Get("term"), Rows: size("rows"), Cols: size("cols")})
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		login.Close()
		return
	}
	stream.Pipe(s.base(), stream.WS(ws), login)
}

// statusOf maps an error to an HTTP status.
func statusOf(err error) int {
	switch {
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrConflict):
		return http.StatusConflict
	case errors.Is(err, ErrInvalid):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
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
	s.mu.Lock()
	s.ctx = ctx
	s.mu.Unlock()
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

// maxProfileBody bounds a change of a Profile: its files, as JSON encodes
// them, and its variables.
const maxProfileBody = MaxProfileSize*4/3 + MaxVarsSize + 2<<20

// decode reads a JSON request body of at most limit bytes into v. It writes
// the error response and returns false if it cannot.
func decode(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request body: %w", err))
		return false
	}
	return true
}

// answer writes v, or the error.
func answer(w http.ResponseWriter, status int, v any, err error) {
	if err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	writeJSON(w, status, v)
}

func (s *Server) handleProfileList(w http.ResponseWriter, r *http.Request) {
	list, err := s.Environments.Profiles(r.Context())
	answer(w, http.StatusOK, list, err)
}

func (s *Server) handleProfileGet(w http.ResponseWriter, r *http.Request) {
	p, err := s.Environments.Profile(r.Context(), r.PathValue("name"))
	answer(w, http.StatusOK, p, err)
}

func (s *Server) handleProfileChange(w http.ResponseWriter, r *http.Request) {
	var req ProfileChange
	if !decode(w, r, maxProfileBody, &req) {
		return
	}
	p, err := s.Environments.ProfileChange(r.Context(), r.PathValue("name"), req)
	answer(w, http.StatusOK, p, err)
}

func (s *Server) handleProfileCapture(w http.ResponseWriter, r *http.Request) {
	var req CaptureProfile
	if !decode(w, r, maxBody, &req) {
		return
	}
	res, err := s.Environments.ProfileCapture(r.Context(), r.PathValue("name"), req)
	answer(w, http.StatusOK, res, err)
}

func (s *Server) handleProfileDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Environments.ProfileDelete(r.Context(), r.PathValue("name")); err != nil {
		writeError(w, statusOf(err), err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleProfileApply(w http.ResponseWriter, r *http.Request) {
	var req ApplyProfile
	if !decode(w, r, maxBody, &req) {
		return
	}
	res, err := s.Environments.ProfileApply(r.Context(), r.PathValue("name"), req)
	answer(w, http.StatusOK, res, err)
}

func (s *Server) handleVars(w http.ResponseWriter, r *http.Request) {
	v, err := s.Environments.Vars(r.Context(), r.PathValue("name"))
	answer(w, http.StatusOK, v, err)
}

func (s *Server) handleVarsChange(w http.ResponseWriter, r *http.Request) {
	var req ChangeVars
	if !decode(w, r, MaxVarsSize+2<<20, &req) {
		return
	}
	v, err := s.Environments.VarsChange(r.Context(), r.PathValue("name"), req)
	answer(w, http.StatusOK, v, err)
}
