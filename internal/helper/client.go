package helper

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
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
			return fmt.Errorf("%w: %s", ErrRefused, e.Message)
		}
		return fmt.Errorf("%w: %s", ErrRefused, resp.Status)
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
