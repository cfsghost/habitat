// Package runtime talks to the container runtime. Only Docker is supported.
package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/cfsghost/habitat/internal/api"
)

// DefaultDockerSocket is where the host's Docker socket is mounted in the Habitat container.
const DefaultDockerSocket = "/var/run/docker.sock"

// Docker is a connection to a Docker engine over its Unix socket.
type Docker struct {
	http *http.Client
}

// NewDocker returns a Docker connection for the socket at path.
func NewDocker(path string) *Docker {
	return &Docker{http: &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", path)
			},
		},
	}}
}

// Info reports whether the engine is reachable and what it is.
func (d *Docker) Info(ctx context.Context) api.Docker {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/version", nil)
	if err != nil {
		return api.Docker{Error: err.Error()}
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return api.Docker{Error: err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return api.Docker{Error: fmt.Sprintf("docker returned %s", resp.Status)}
	}
	var v struct{ Version, Os, Arch string }
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return api.Docker{Error: err.Error()}
	}
	return api.Docker{Reachable: true, Version: v.Version, OS: v.Os, Arch: v.Arch}
}
