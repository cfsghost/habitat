package helper

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/coder/websocket"

	"github.com/cfsghost/habitat/internal/stream"
)

// maxReply bounds what is read from the helper: two output streams of
// MaxOutput bytes, base64-encoded, with room to spare. The other end is not
// trusted to keep to its own limits.
const maxReply = 4 * MaxOutput

// Client talks to the helper of one Environment. It keeps no connection open
// between calls: the container behind the socket may be replaced at any time.
type Client struct {
	socket string
	http   *http.Client
}

// NewClient returns a client for the helper listening on socket.
func NewClient(socket string) *Client {
	return &Client{socket: socket, http: &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialSocket(ctx, socket)
		},
	}}}
}

// Info asks the helper who it is.
func (c *Client) Info(ctx context.Context) (Info, error) {
	var info Info
	err := c.do(ctx, http.MethodGet, "/info", nil, &info)
	return info, err
}

// Exec runs a command in the Environment and returns its output.
func (c *Client) Exec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	var res ExecResult
	v, err := c.negotiate(ctx)
	if err != nil {
		return res, err
	}
	err = c.do(ctx, http.MethodPost, fmt.Sprintf("/v%d/exec", v), req, &res)
	return res, err
}

// StartSession starts a session in the Environment.
func (c *Client) StartSession(ctx context.Context, req SessionRequest) (Session, error) {
	var res Session
	v, err := c.negotiate(ctx)
	if err != nil {
		return res, err
	}
	err = c.do(ctx, http.MethodPost, fmt.Sprintf("/v%d/sessions", v), req, &res)
	return res, err
}

// Sessions lists the Environment's sessions, oldest first.
func (c *Client) Sessions(ctx context.Context) ([]Session, error) {
	var res []Session
	v, err := c.negotiate(ctx)
	if err != nil {
		return nil, err
	}
	err = c.do(ctx, http.MethodGet, fmt.Sprintf("/v%d/sessions", v), nil, &res)
	return res, err
}

// statusText names an HTTP status in words of this program's own. The words
// that came with it are not used: whoever answers on the socket chose them.
func statusText(code int) string {
	if t := http.StatusText(code); t != "" {
		return fmt.Sprintf("%d %s", code, t)
	}
	return fmt.Sprintf("status %d", code)
}

// clean makes the words of a refusal safe to show. They come from inside the
// Environment, where a program can take the helper's place, and they end up
// on the user's terminal: what a terminal would act on instead of showing is
// replaced, and the length is limited.
func clean(s string) string {
	const most = 300
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n == most {
			b.WriteString("...")
			break
		}
		if !unicode.IsPrint(r) {
			r = '?'
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// RemoveSession ends a session if it runs and forgets it. The answer's
// Outcome says which it was.
func (c *Client) RemoveSession(ctx context.Context, ref string) (Session, error) {
	var res Session
	v, err := c.negotiate(ctx)
	if err != nil {
		return res, err
	}
	err = c.do(ctx, http.MethodDelete, fmt.Sprintf("/v%d/sessions/%s", v, url.PathEscape(ref)), nil, &res)
	return res, err
}

// Attach connects to a session's terminal. ctx bounds only the connecting.
func (c *Client) Attach(ctx context.Context, ref string) (stream.Conn, error) {
	v, err := c.negotiate(ctx)
	if err != nil {
		return nil, err
	}
	ws, resp, err := websocket.Dial(ctx, fmt.Sprintf("ws://helper/v%d/sessions/%s/attach", v, url.PathEscape(ref)),
		&websocket.DialOptions{HTTPClient: c.http})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			var e Error
			if resp.Body != nil {
				json.NewDecoder(io.LimitReader(resp.Body, 1024)).Decode(&e)
			}
			if e.Message == "" {
				// The status line has words chosen by whoever answers.
				e.Message = statusText(resp.StatusCode)
			}
			return nil, fmt.Errorf("%w: %s", ErrRefused, clean(e.Message))
		}
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	return stream.WS(ws), nil
}

// negotiate returns the highest protocol version both sides know.
func (c *Client) negotiate(ctx context.Context) (int, error) {
	info, err := c.Info(ctx)
	if err != nil {
		return 0, err
	}
	return Common(Protocols, info.Protocols, info.Version)
}

// Common returns the highest version present in both lists.
func Common(ours, theirs []int, theirVersion string) (int, error) {
	best := 0
	for _, v := range theirs {
		if v > best && slices.Contains(ours, v) {
			best = v
		}
	}
	if best == 0 {
		return 0, fmt.Errorf("%w: the helper (version %q) speaks %v, this Habitat speaks %v. Rebuild the environment to give it the current helper",
			ErrProtocol, theirVersion, theirs, ours)
	}
	return best, nil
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
	req, err := http.NewRequestWithContext(ctx, method, "http://helper"+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil {
		return fmt.Errorf("%w: reading the reply: %v", ErrUnreachable, err)
	}
	if len(data) > maxReply {
		return fmt.Errorf("the helper's reply is larger than %d bytes", maxReply)
	}
	if resp.StatusCode/100 != 2 {
		var e Error
		if json.Unmarshal(data, &e) == nil && e.Message != "" {
			return fmt.Errorf("%w: %s", ErrRefused, clean(e.Message))
		}
		return fmt.Errorf("%w: %s", ErrRefused, statusText(resp.StatusCode))
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("the helper's reply is not valid: %v", err)
	}
	return nil
}

// Sockets reaches helpers by socket path. It is what the Environment Manager
// uses.
type Sockets struct{}

// Info asks the helper on socket who it is.
func (Sockets) Info(ctx context.Context, socket string) (Info, error) {
	return NewClient(socket).Info(ctx)
}

// Exec runs a command through the helper on socket.
func (Sockets) Exec(ctx context.Context, socket string, req ExecRequest) (ExecResult, error) {
	return NewClient(socket).Exec(ctx, req)
}

// StartSession starts a session through the helper on socket.
func (Sockets) StartSession(ctx context.Context, socket string, req SessionRequest) (Session, error) {
	return NewClient(socket).StartSession(ctx, req)
}

// Sessions lists the sessions of the helper on socket.
func (Sockets) Sessions(ctx context.Context, socket string) ([]Session, error) {
	return NewClient(socket).Sessions(ctx)
}

// RemoveSession ends or forgets a session of the helper on socket.
func (Sockets) RemoveSession(ctx context.Context, socket, ref string) (Session, error) {
	return NewClient(socket).RemoveSession(ctx, ref)
}

// Attach connects to a session of the helper on socket.
func (Sockets) Attach(ctx context.Context, socket, ref string) (stream.Conn, error) {
	return NewClient(socket).Attach(ctx, ref)
}
