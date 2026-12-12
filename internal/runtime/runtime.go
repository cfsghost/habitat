// Package runtime is the Runtime Manager: it creates and controls containers.
// The types in this file describe what Habitat needs from a container runtime
// without naming Docker, so that another runtime can be added later. Docker is
// the only implementation.
package runtime

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// ErrNotFound means the container, image or network does not exist.
var ErrNotFound = errors.New("not found")

// Mount attaches a directory to a path in the container: a directory of a
// volume, or, when Host is set, a folder of the Docker host.
type Mount struct {
	// Host is an absolute path on the Docker host. It must exist: the
	// container is not created otherwise, and nothing is made there.
	// Volume, Subpath and NoCopy are not used with it.
	Host     string
	Volume   string // volume name
	Subpath  string // directory inside the volume; it must already exist
	Target   string // absolute path in the container
	ReadOnly bool
	// NoCopy stops Docker from filling an empty directory from the image when
	// it is first mounted. Docker also copies the owner and mode of the image's
	// directory at Target, which turns a directory the image does not have into
	// one owned by root.
	NoCopy bool
}

// ContainerSpec is everything needed to create a container.
type ContainerSpec struct {
	Name     string
	Hostname string
	Image    string
	// Entrypoint, when set, replaces the image's own, so the image has no say
	// in what the container's main process is. Command is its arguments.
	Entrypoint []string
	Command    []string
	User       string // "uid:gid"; empty means the image's own user
	WorkingDir string
	Env        map[string]string
	Labels     map[string]string
	Mounts     []Mount
	Network    string
	Init       bool    // run an init process as PID 1 to reap children
	CPUs       float64 // 0 means no limit
	Memory     int64   // bytes; 0 means no limit
}

// ContainerState is the observed state of a container.
type ContainerState struct {
	Running  bool
	Status   string // the runtime's own word, for example "exited"
	ExitCode int
	Error    string
}

// Container identifies a container found by label.
type Container struct {
	ID     string
	Name   string
	Labels map[string]string
}

// Self describes the container this process runs in.
type Self struct {
	Name       string // container name
	DataVolume string // name of the volume mounted at the data root
}

// DefaultStopTimeout is how long a container gets to stop before it is killed.
const DefaultStopTimeout = 10 * time.Second

// MinCPUs is the smallest CPU limit a container can be given: the kernel's
// scheduler does not accept a smaller share of a CPU.
const MinCPUs = 0.01

// NanoCPUs turns a CPU limit such as 0.5 or 2 into the unit the container
// runtime takes, billionths of a CPU. 0 means no limit. It refuses a value
// that no host could accept; whether this host has that many CPUs is a
// separate question, answered by the runtime's HostCPUs.
func NanoCPUs(cpus float64) (int64, error) {
	switch {
	case math.IsNaN(cpus) || math.IsInf(cpus, 0):
		return 0, errors.New("the CPU limit must be a number")
	case cpus == 0:
		return 0, nil
	case cpus < 0:
		return 0, errors.New("the CPU limit cannot be negative")
	case cpus < MinCPUs:
		return 0, fmt.Errorf("the CPU limit cannot be smaller than %v", MinCPUs)
	case cpus > 1e6:
		return 0, errors.New("the CPU limit is too large")
	}
	return int64(math.Round(cpus * 1e9)), nil
}
