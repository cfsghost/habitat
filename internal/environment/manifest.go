// Package environment is the Environment Manager: the manifest, the lifecycle
// states, and the operations that make an Environment's container match what
// the user asked for.
package environment

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/claudecode"
	"github.com/cfsghost/habitat/internal/runtime"
)

// MaxManifestSize is the largest manifest Habitat accepts.
const MaxManifestSize = 1 << 20

// Manifest is the content of an Environment's manifest.yaml (design 7.1).
// Only the fields this version acts on are present; the others are rejected
// by Parse so that a setting is never silently ignored.
type Manifest struct {
	Name        string    `yaml:"name"`
	Description string    `yaml:"description,omitempty"`
	Image       string    `yaml:"image,omitempty"`
	Agents      []Agent   `yaml:"agents,omitempty"`
	Resources   Resources `yaml:"resources,omitempty"`
	// Profiles are copied into the Environment when it is created, in
	// order, each replacing what the one before gave (design 6.4).
	Profiles []string `yaml:"profiles,omitempty"`
}

// Agent is one entry of the manifest's agent list.
type Agent struct {
	Type string `yaml:"type"`
	// Version pins the agent's version. Empty means the default version at
	// the time a session starts.
	Version string `yaml:"version,omitempty"`
	// PermissionMode, Model and Args are how the agent is launched: the
	// first two become its --permission-mode and --model options and Args
	// is added after them. Habitat passes them on and gives them no meaning,
	// so that a mode or model a newer agent version adds works unchanged.
	PermissionMode string   `yaml:"permissionMode,omitempty"`
	Model          string   `yaml:"model,omitempty"`
	Args           []string `yaml:"args,omitempty"`
}

// Limits of an agent's extra arguments.
const (
	MaxAgentArgs   = 64
	MaxAgentArgLen = 4096
)

// Resources are the container's limits. Zero values mean no limit.
type Resources struct {
	CPUs   float64 `yaml:"cpus,omitempty"`
	Memory string  `yaml:"memory,omitempty"`
}

// AgentClaudeCode is the only agent type supported at first.
const AgentClaudeCode = "claude-code"

// notYet lists manifest fields that the design defines but this version does
// not implement, so the error can say so instead of "unknown field".
var notYet = map[string]bool{
	"secrets": true, "ports": true, "network": true, "volumes": true,
	"environmentVariables": true, "toolchain": true, "metadata": true,
}

// ParseManifest reads and validates a manifest.
func ParseManifest(data []byte) (*Manifest, error) {
	if len(data) > MaxManifestSize {
		return nil, invalid("manifest is larger than %d bytes", MaxManifestSize)
	}
	var keys map[string]yaml.Node
	if err := yaml.Unmarshal(data, &keys); err != nil {
		return nil, invalid("manifest is not valid YAML: %v", err)
	}
	for k := range keys {
		if notYet[k] {
			return nil, invalid("manifest field %q is not supported by this version of Habitat yet", k)
		}
	}
	var m Manifest
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return nil, invalid("manifest: %v", err)
	}
	// A second YAML document would otherwise be dropped without a word.
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, invalid("manifest: %v", err)
		}
		return nil, invalid("manifest contains more than one YAML document")
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Validate checks the manifest's values.
func (m *Manifest) Validate() error {
	if err := ValidateName(m.Name); err != nil {
		return err
	}
	if strings.ContainsAny(m.Image, " \t\r\n") {
		return invalid("image %q contains whitespace", m.Image)
	}
	seen := map[string]bool{}
	for i, a := range m.Agents {
		if a.Type != AgentClaudeCode {
			return invalid("agents[%d]: type %q is not supported (only %q)", i, a.Type, AgentClaudeCode)
		}
		if seen[a.Type] {
			return invalid("agents[%d]: type %q is listed more than once", i, a.Type)
		}
		seen[a.Type] = true
		if a.Version != "" && !claudecode.ValidVersion(a.Version) {
			return invalid("agents[%d]: version %q is not valid: give a release number such as 2.1.345, or leave it out to follow the default version", i, a.Version)
		}
		if a.PermissionMode != "" && !permissionModeRE.MatchString(a.PermissionMode) {
			return invalid("agents[%d]: permissionMode %q is not valid", i, a.PermissionMode)
		}
		if a.Model != "" && !modelRE.MatchString(a.Model) {
			return invalid("agents[%d]: model %q is not valid", i, a.Model)
		}
		if err := ValidateAgentArgs(a.Args); err != nil {
			return invalid("agents[%d]: args: %v", i, err)
		}
	}
	if len(m.Profiles) > MaxManifestProfiles {
		return invalid("profiles: at most %d", MaxManifestProfiles)
	}
	seenProfile := map[string]bool{}
	for i, p := range m.Profiles {
		if err := validProfileName(p); err != nil {
			return invalid("profiles[%d]: %v", i, strings.TrimPrefix(err.Error(), api.ErrInvalid.Error()+": "))
		}
		if seenProfile[p] {
			return invalid("profiles[%d]: %q is listed more than once", i, p)
		}
		seenProfile[p] = true
	}
	if _, err := runtime.NanoCPUs(m.Resources.CPUs); err != nil {
		return invalid("resources.cpus: %v", err)
	}
	if _, err := ParseMemory(m.Resources.Memory); err != nil {
		return err
	}
	return nil
}

var (
	nameRE = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)
	// Neither starts with a hyphen, so neither can pass for an option.
	permissionModeRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,31}$`)
	modelRE          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@/\[\]-]{0,127}$`)
	memoryRE         = regexp.MustCompile(`^([0-9]+)([kmg]?)(i?b)?$`)
)

// ValidateAgentArgs checks arguments that are passed on to an agent.
func ValidateAgentArgs(args []string) error {
	if len(args) > MaxAgentArgs {
		return fmt.Errorf("more than %d arguments", MaxAgentArgs)
	}
	for _, a := range args {
		if len(a) > MaxAgentArgLen || strings.ContainsRune(a, 0) {
			return fmt.Errorf("an argument is longer than %d bytes or contains a NUL", MaxAgentArgLen)
		}
	}
	return nil
}

// MaxNameLength keeps the name usable as a hostname label.
const MaxNameLength = 63

// ValidateName checks an Environment name. The name becomes the container's
// hostname and part of the workspace path, hence the narrow character set.
func ValidateName(name string) error {
	switch {
	case name == "":
		return invalid("name is required")
	case len(name) > MaxNameLength:
		return invalid("name %q is longer than %d characters", name, MaxNameLength)
	case !nameRE.MatchString(name):
		return invalid("name %q is not valid: use lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen", name)
	}
	return nil
}

// minMemory is the smallest memory limit Docker accepts.
const minMemory = 6 << 20

// ParseMemory converts a size such as "512m" or "4g" to bytes. An empty
// string means no limit and returns 0. Units are binary (1g = 1024m).
func ParseMemory(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	m := memoryRE.FindStringSubmatch(strings.ToLower(strings.TrimSpace(s)))
	if m == nil {
		return 0, invalid("resources.memory %q is not valid: use a number with an optional unit k, m or g, for example 4g", s)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, invalid("resources.memory %q is too large", s)
	}
	shift := map[string]uint{"": 0, "k": 10, "m": 20, "g": 30}[m[2]]
	if n > (1<<62)>>shift {
		return 0, invalid("resources.memory %q is too large", s)
	}
	n <<= shift
	if n < minMemory {
		return 0, invalid("resources.memory %q is below the minimum of 6m", s)
	}
	return n, nil
}

// invalid returns an error that the API reports as a bad request.
func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", api.ErrInvalid, fmt.Sprintf(format, a...))
}

// IsInvalid reports whether err describes bad input from the user.
func IsInvalid(err error) bool { return errors.Is(err, api.ErrInvalid) }
