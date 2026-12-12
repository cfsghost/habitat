package runtime

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/cfsghost/habitat/internal/api"
)

// DefaultDockerSocket is where the host's Docker socket is mounted in the Habitat container.
const DefaultDockerSocket = "/var/run/docker.sock"

// Docker is a connection to a Docker engine over its Unix socket.
type Docker struct {
	c *client.Client
}

// NewDocker returns a Docker connection for the socket at path. It does not
// contact the engine; the first call does.
func NewDocker(path string) (*Docker, error) {
	c, err := client.New(client.WithHost("unix://" + path))
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	return &Docker{c: c}, nil
}

// Info reports whether the engine is reachable and what it is.
func (d *Docker) Info(ctx context.Context) api.Docker {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	v, err := d.c.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return api.Docker{Error: err.Error()}
	}
	return api.Docker{Reachable: true, Version: v.Version, OS: v.Os, Arch: v.Arch}
}

// HostCPUs returns how many CPUs the Docker host has. A container cannot be
// given a CPU limit above it.
func (d *Docker) HostCPUs(ctx context.Context) (int, error) {
	res, err := d.c.Info(ctx, client.InfoOptions{})
	if err != nil {
		return 0, fmt.Errorf("ask Docker how many CPUs the host has: %w", err)
	}
	return res.Info.NCPU, nil
}

// Self inspects the container this process runs in and finds the volume
// mounted at dataRoot. Docker sets a container's hostname to its ID unless
// told otherwise, which is how the container is found.
func (d *Docker) Self(ctx context.Context, dataRoot string) (Self, error) {
	host, err := os.Hostname()
	if err != nil {
		return Self{}, err
	}
	res, err := d.c.ContainerInspect(ctx, host, client.ContainerInspectOptions{})
	if err != nil {
		return Self{}, fmt.Errorf("cannot inspect Habitat's own container %q: %w", host, err)
	}
	s := Self{Name: strings.TrimPrefix(res.Container.Name, "/")}
	for _, m := range res.Container.Mounts {
		if m.Destination == dataRoot && m.Type == mount.TypeVolume {
			s.DataVolume = m.Name
		}
	}
	if s.DataVolume == "" {
		return Self{}, fmt.Errorf("Habitat's container has no Docker volume mounted at %s", dataRoot)
	}
	return s, nil
}

// EnsureNetwork creates the bridge network if it does not exist.
func (d *Docker) EnsureNetwork(ctx context.Context, name string, labels map[string]string) error {
	_, err := d.c.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err == nil {
		return nil
	}
	if !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("inspect network %s: %w", name, err)
	}
	_, err = d.c.NetworkCreate(ctx, name, client.NetworkCreateOptions{Driver: "bridge", Labels: labels})
	if err != nil && !cerrdefs.IsConflict(err) {
		return fmt.Errorf("create network %s: %w", name, err)
	}
	return nil
}

// ImageLabels returns the labels of a local image, or ErrNotFound.
func (d *Docker) ImageLabels(ctx context.Context, ref string) (map[string]string, error) {
	res, err := d.c.ImageInspect(ctx, ref)
	if cerrdefs.IsNotFound(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("inspect image %s: %w", ref, err)
	}
	if res.Config == nil {
		return nil, nil
	}
	return res.Config.Labels, nil
}

// CreateContainer creates a container and returns its ID. It is not started.
func (d *Docker) CreateContainer(ctx context.Context, s ContainerSpec) (string, error) {
	env := make([]string, 0, len(s.Env))
	for k, v := range s.Env {
		env = append(env, k+"="+v)
	}
	mounts := make([]mount.Mount, 0, len(s.Mounts))
	for _, m := range s.Mounts {
		if m.Host != "" {
			// A bind mount given this way, unlike one given as a "bind",
			// is refused when its source does not exist.
			mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: m.Host, Target: m.Target, ReadOnly: m.ReadOnly})
			continue
		}
		mounts = append(mounts, mount.Mount{
			Type:          mount.TypeVolume,
			Source:        m.Volume,
			Target:        m.Target,
			ReadOnly:      m.ReadOnly,
			VolumeOptions: &mount.VolumeOptions{Subpath: m.Subpath, NoCopy: m.NoCopy},
		})
	}
	// With an entrypoint of our own the image's CMD must not be appended to
	// it. Docker keeps the image's CMD only when none is given at all.
	cmd := s.Command
	if len(s.Entrypoint) > 0 && cmd == nil {
		cmd = []string{}
	}
	init := s.Init
	host := &container.HostConfig{
		Mounts:      mounts,
		NetworkMode: container.NetworkMode(s.Network),
		Init:        &init,
	}
	nano, err := NanoCPUs(s.CPUs)
	if err != nil {
		return "", err
	}
	host.NanoCPUs = nano
	host.Memory = s.Memory
	res, err := d.c.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: s.Name,
		Config: &container.Config{
			Hostname:   s.Hostname,
			Image:      s.Image,
			Entrypoint: s.Entrypoint,
			Cmd:        cmd,
			User:       s.User,
			WorkingDir: s.WorkingDir,
			Env:        env,
			Labels:     s.Labels,
		},
		HostConfig: host,
		NetworkingConfig: &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{s.Network: {}},
		},
	})
	if err != nil {
		return "", fmt.Errorf("create container %s: %w", s.Name, err)
	}
	return res.ID, nil
}

// StartContainer starts a created container.
func (d *Docker) StartContainer(ctx context.Context, id string) error {
	if _, err := d.c.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start container: %w", err)
	}
	return nil
}

// RemoveContainer stops the container, giving it timeout to exit, and removes
// it. A container that no longer exists is not an error.
func (d *Docker) RemoveContainer(ctx context.Context, id string, timeout time.Duration) error {
	secs := int(timeout / time.Second)
	if _, err := d.c.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &secs}); err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("stop container: %w", err)
	}
	_, err := d.c.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove container: %w", err)
	}
	return nil
}

// ContainerState returns the container's state, or ErrNotFound.
func (d *Docker) ContainerState(ctx context.Context, id string) (ContainerState, error) {
	res, err := d.c.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return ContainerState{}, ErrNotFound
	}
	if err != nil {
		return ContainerState{}, fmt.Errorf("inspect container: %w", err)
	}
	st := res.Container.State
	if st == nil {
		return ContainerState{}, nil
	}
	return ContainerState{Running: st.Running, Status: string(st.Status), ExitCode: st.ExitCode, Error: st.Error}, nil
}

// ContainersByLabel lists containers, running or not, that carry every given label.
func (d *Docker) ContainersByLabel(ctx context.Context, labels map[string]string) ([]Container, error) {
	f := make(client.Filters)
	for k, v := range labels {
		f = f.Add("label", k+"="+v)
	}
	res, err := d.c.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: f})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	out := make([]Container, 0, len(res.Items))
	for _, c := range res.Items {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		out = append(out, Container{ID: c.ID, Name: name, Labels: c.Labels})
	}
	return out, nil
}
