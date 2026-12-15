package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"github.com/coder/websocket"

	"github.com/cfsghost/habitat/internal/stream"
)

// Client calls the Habitat API over a Unix socket.
type Client struct {
	http *http.Client
}

// NewClient returns a client for the socket at path.
func NewClient(path string) *Client {
	return &Client{http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}}}
}

// Version returns the server's version information.
func (c *Client) Version(ctx context.Context) (VersionInfo, error) {
	var v VersionInfo
	return v, c.get(ctx, "/v1/version", &v)
}

// Environments lists every Environment.
func (c *Client) Environments(ctx context.Context) ([]Environment, error) {
	var v []Environment
	return v, c.do(ctx, http.MethodGet, "/v1/environments", nil, &v)
}

// Environment returns one Environment by name.
func (c *Client) Environment(ctx context.Context, name string) (Environment, error) {
	var v Environment
	return v, c.do(ctx, http.MethodGet, "/v1/environments/"+url.PathEscape(name), nil, &v)
}

// CreateEnvironment creates and starts an Environment from manifest text.
func (c *Client) CreateEnvironment(ctx context.Context, manifest string) (Environment, error) {
	var v Environment
	return v, c.do(ctx, http.MethodPost, "/v1/environments", CreateEnvironment{Manifest: manifest}, &v)
}

// EnvironmentAction runs start, stop or rebuild on an Environment.
func (c *Client) EnvironmentAction(ctx context.Context, name, action string) (Environment, error) {
	var v Environment
	return v, c.do(ctx, http.MethodPost, "/v1/environments/"+url.PathEscape(name)+"/"+action, nil, &v)
}

// DeleteEnvironment deletes an Environment and its data.
func (c *Client) DeleteEnvironment(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/v1/environments/"+url.PathEscape(name), nil, nil)
}

// Exec runs a command in an Environment and returns its output.
func (c *Client) Shares(ctx context.Context, name string) (Shares, error) {
	var out Shares
	err := c.get(ctx, "/v1/environments/"+url.PathEscape(name)+"/shares", &out)
	return out, err
}

func (c *Client) AddShare(ctx context.Context, name string, req AddShare) (Share, error) {
	var out Share
	err := c.do(ctx, http.MethodPost, "/v1/environments/"+url.PathEscape(name)+"/shares", req, &out)
	return out, err
}

func (c *Client) RemoveShare(ctx context.Context, name, target string) (Share, error) {
	var out Share
	err := c.do(ctx, http.MethodDelete, "/v1/environments/"+url.PathEscape(name)+"/shares?target="+url.QueryEscape(target), nil, &out)
	return out, err
}

func (c *Client) Exec(ctx context.Context, name string, req ExecRequest) (ExecResult, error) {
	var res ExecResult
	err := c.do(ctx, http.MethodPost, "/v1/environments/"+url.PathEscape(name)+"/exec", req, &res)
	return res, err
}

// Sessions lists the sessions of one Environment, or of every running one
// when name is empty.
func (c *Client) Sessions(ctx context.Context, name string) ([]Session, error) {
	var v []Session
	path := "/v1/sessions"
	if name != "" {
		path = "/v1/environments/" + url.PathEscape(name) + "/sessions"
	}
	return v, c.do(ctx, http.MethodGet, path, nil, &v)
}

// StartSession starts a session in an Environment.
func (c *Client) StartSession(ctx context.Context, name string, req SessionRequest) (Session, error) {
	var v Session
	return v, c.do(ctx, http.MethodPost, "/v1/environments/"+url.PathEscape(name)+"/sessions", req, &v)
}

// RemoveSession ends a session if it runs and takes it off the list. The
// answer's Outcome says which it was.
func (c *Client) RemoveSession(ctx context.Context, name, session string) (Session, error) {
	var v Session
	return v, c.do(ctx, http.MethodDelete, "/v1/environments/"+url.PathEscape(name)+"/sessions/"+url.PathEscape(session), nil, &v)
}

// UpgradeSession moves an agent session to the version it should run, and
// returns the session that replaced it.
func (c *Client) UpgradeSession(ctx context.Context, name, session string) (Session, error) {
	var v Session
	return v, c.do(ctx, http.MethodPost, "/v1/environments/"+url.PathEscape(name)+"/sessions/"+url.PathEscape(session)+"/upgrade", nil, &v)
}

// Attach connects to a session's terminal. ctx bounds only the connecting.
func (c *Client) Attach(ctx context.Context, name, session string) (stream.Conn, error) {
	return c.stream(ctx, "/v1/environments/"+url.PathEscape(name)+"/sessions/"+url.PathEscape(session)+"/attach")
}

// AgentLogin starts the agent's own login command and connects to its
// terminal. ctx bounds only the connecting. Closing the connection ends it.
func (c *Client) AgentLogin(ctx context.Context, agent string, req LoginRequest) (stream.Conn, error) {
	q := url.Values{"term": {req.Term}, "rows": {strconv.Itoa(int(req.Rows))}, "cols": {strconv.Itoa(int(req.Cols))}}
	return c.stream(ctx, "/v1/agents/"+url.PathEscape(agent)+"/login/attach?"+q.Encode())
}

// AgentLoginStatus asks the agent whether it is signed in.
func (c *Client) AgentLoginStatus(ctx context.Context, agent string) (Login, error) {
	var v Login
	return v, c.do(ctx, http.MethodGet, "/v1/agents/"+url.PathEscape(agent)+"/login", nil, &v)
}

// AgentLogout ends the agent's login, for every Environment.
func (c *Client) AgentLogout(ctx context.Context, agent string) error {
	return c.do(ctx, http.MethodDelete, "/v1/agents/"+url.PathEscape(agent)+"/login", nil, nil)
}

func (c *Client) stream(ctx context.Context, path string) (stream.Conn, error) {
	ws, resp, err := websocket.Dial(ctx, "ws://habitat"+path, &websocket.DialOptions{HTTPClient: c.http})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			var e Error
			if resp.Body != nil {
				json.NewDecoder(io.LimitReader(resp.Body, 1024)).Decode(&e)
			}
			if e.Message != "" {
				return nil, fmt.Errorf("%s", e.Message)
			}
			return nil, fmt.Errorf("habitatd returned %s", resp.Status)
		}
		return nil, fmt.Errorf("cannot reach habitatd: %w", err)
	}
	return stream.WS(ws), nil
}

// AgentVersions lists the installed versions of an agent, newest first.
func (c *Client) AgentVersions(ctx context.Context, agent string) ([]AgentVersion, error) {
	var v []AgentVersion
	return v, c.do(ctx, http.MethodGet, "/v1/agents/"+url.PathEscape(agent)+"/versions", nil, &v)
}

// InstallAgent downloads and verifies a version of an agent.
func (c *Client) InstallAgent(ctx context.Context, agent string, req InstallAgent) (AgentVersion, error) {
	var v AgentVersion
	return v, c.do(ctx, http.MethodPost, "/v1/agents/"+url.PathEscape(agent)+"/versions", req, &v)
}

// SetAgentDefault makes an installed version the default one.
func (c *Client) SetAgentDefault(ctx context.Context, agent, version string) (AgentVersion, error) {
	var v AgentVersion
	return v, c.do(ctx, http.MethodPut, "/v1/agents/"+url.PathEscape(agent)+"/default", SetAgentDefault{Version: version}, &v)
}

// RemoveAgentVersion deletes an installed version.
func (c *Client) RemoveAgentVersion(ctx context.Context, agent, version string) error {
	return c.do(ctx, http.MethodDelete, "/v1/agents/"+url.PathEscape(agent)+"/versions/"+url.PathEscape(version), nil, nil)
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	return c.do(ctx, http.MethodGet, path, nil, out)
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	// The host part is ignored: the transport always dials the socket.
	req, err := http.NewRequestWithContext(ctx, method, "http://habitat"+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach habitatd: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var e Error
		if json.NewDecoder(resp.Body).Decode(&e) == nil && e.Message != "" {
			return fmt.Errorf("%s", e.Message)
		}
		return fmt.Errorf("habitatd returned %s", resp.Status)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Profiles lists every Profile.
func (c *Client) Profiles(ctx context.Context) ([]ProfileInfo, error) {
	var v []ProfileInfo
	return v, c.get(ctx, "/v1/profiles", &v)
}

// Profile returns one Profile, without file contents or variable values.
func (c *Client) Profile(ctx context.Context, name string) (Profile, error) {
	var v Profile
	return v, c.get(ctx, "/v1/profiles/"+url.PathEscape(name), &v)
}

// ChangeProfile makes or changes a Profile.
func (c *Client) ChangeProfile(ctx context.Context, name string, req ProfileChange) (Profile, error) {
	var v Profile
	return v, c.do(ctx, http.MethodPost, "/v1/profiles/"+url.PathEscape(name), req, &v)
}

// CaptureProfile copies files and variables of an Environment into a Profile.
func (c *Client) CaptureProfile(ctx context.Context, name string, req CaptureProfile) (CaptureResult, error) {
	var v CaptureResult
	return v, c.do(ctx, http.MethodPost, "/v1/profiles/"+url.PathEscape(name)+"/capture", req, &v)
}

// DeleteProfile deletes a Profile. Environments it was applied to keep
// what they got.
func (c *Client) DeleteProfile(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/v1/profiles/"+url.PathEscape(name), nil, nil)
}

// ApplyProfile copies a Profile into an Environment.
func (c *Client) ApplyProfile(ctx context.Context, name string, req ApplyProfile) (ApplyResult, error) {
	var v ApplyResult
	return v, c.do(ctx, http.MethodPost, "/v1/environments/"+url.PathEscape(name)+"/profiles", req, &v)
}

// Vars returns the names of an Environment's variables.
func (c *Client) Vars(ctx context.Context, name string) (Vars, error) {
	var v Vars
	return v, c.get(ctx, "/v1/environments/"+url.PathEscape(name)+"/vars", &v)
}

// ChangeVars sets and unsets variables of an Environment.
func (c *Client) ChangeVars(ctx context.Context, name string, req ChangeVars) (Vars, error) {
	var v Vars
	return v, c.do(ctx, http.MethodPost, "/v1/environments/"+url.PathEscape(name)+"/vars", req, &v)
}
