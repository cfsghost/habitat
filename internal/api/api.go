// Package api is the HTTP API that habitatd serves on a Unix domain socket,
// and the client for it.
package api

import "errors"

// DefaultSocket is where habitatd listens inside the Habitat container.
// It is not in the data volume, so no Environment can reach it.
const DefaultSocket = "/run/habitat/habitatd.sock"

// VersionInfo is the response of GET /v1/version.
type VersionInfo struct {
	Version       string `json:"version"`
	Commit        string `json:"commit"`
	APIVersion    int    `json:"apiVersion"`
	DataVersion   int    `json:"dataVersion"`
	SchemaVersion int    `json:"schemaVersion"`
	Docker        Docker `json:"docker"`
}

// Docker describes the Docker engine habitatd controls.
type Docker struct {
	Reachable bool   `json:"reachable"`
	Version   string `json:"version,omitempty"`
	OS        string `json:"os,omitempty"`
	Arch      string `json:"arch,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Error is the body of every non-2xx response.
type Error struct {
	Message string `json:"error"`
}

// Environment is one Environment as reported by the API: its local status
// (design 7.2) plus a few fields read from its manifest.
type Environment struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Description  string `json:"description,omitempty"`
	Image        string `json:"image,omitempty"`
	DesiredState string `json:"desiredState"`
	Phase        string `json:"phase"`
	ContainerID  string `json:"containerId,omitempty"`
	LastError    string `json:"lastError,omitempty"`
	// Profiles are those the manifest names, applied when it was created.
	Profiles  []string `json:"profiles,omitempty"`
	CreatedAt string   `json:"createdAt"`
	UpdatedAt string   `json:"updatedAt"`
	// Warnings are set by a create: what could not be done although the
	// Environment exists.
	Warnings []string `json:"warnings,omitempty"`
}

// CreateEnvironment is the body of POST /v1/environments.
type CreateEnvironment struct {
	// Manifest is the text of the Environment's manifest.yaml.
	Manifest string `json:"manifest"`
}

// Share is a folder of the host opened to one Environment.
type Share struct {
	// HostPath is the folder as the Docker host names it.
	HostPath string `json:"hostPath"`
	// Target is where it is in the Environment.
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly"`
	// Workspace marks the share used as the Environment's workspace.
	Workspace bool `json:"workspace,omitempty"`
	// Mounted says whether the Environment's running container has it.
	// A share is mounted when a container is made, never later.
	Mounted bool `json:"mounted"`
	// Unknown is set when Docker did not say what the Environment's
	// container has mounted. Mounted then means nothing.
	Unknown bool `json:"unknown,omitempty"`
}

// Shares is the answer of GET /v1/environments/{name}/shares.
type Shares struct {
	Shares []Share `json:"shares"`
	// Removed counts shares that were removed and that the running
	// container still has mounted.
	Removed int `json:"removed,omitempty"`
	// Unknown is set when Docker did not say what the Environment's
	// container has mounted: Removed and every Mounted then mean nothing.
	Unknown bool `json:"unknown,omitempty"`
}

// AddShare is the body of POST /v1/environments/{name}/shares.
type AddShare struct {
	// HostPath is an absolute path on the Docker host. Habitat cannot see
	// the host's files and does not check that it exists.
	HostPath string `json:"hostPath"`
	// Target is an absolute path in the Environment. Empty means a folder
	// of the host folder's name next to the workspace.
	Target string `json:"target,omitempty"`
	// Write lets the Environment change the folder. Without it the folder
	// is read-only, unless Workspace is set.
	Write bool `json:"write,omitempty"`
	// ReadOnly makes a workspace share read-only.
	ReadOnly bool `json:"readOnly,omitempty"`
	// Workspace uses the folder as the Environment's workspace, in place of
	// its own. Target must then be empty.
	Workspace bool `json:"workspace,omitempty"`
}

// ExecRequest is the body of POST /v1/environments/{name}/exec: run one
// command in the Environment, as its user, and wait for it to end.
type ExecRequest struct {
	Argv           []string `json:"argv"`
	TimeoutSeconds int      `json:"timeoutSeconds,omitempty"`
}

// ExecResult is what the command left behind.
type ExecResult struct {
	ExitCode        int    `json:"exitCode"`
	Signal          string `json:"signal,omitempty"`
	TimedOut        bool   `json:"timedOut,omitempty"`
	Stdout          []byte `json:"stdout,omitempty"`
	Stderr          []byte `json:"stderr,omitempty"`
	StdoutTruncated bool   `json:"stdoutTruncated,omitempty"`
	StderrTruncated bool   `json:"stderrTruncated,omitempty"`
}

// SessionRequest is the body of POST /v1/environments/{name}/sessions: start
// a program on a terminal of its own in the Environment. It keeps running
// whether or not a terminal is attached.
type SessionRequest struct {
	// Name is optional. A session can be referred to by it instead of its ID.
	Name string `json:"name,omitempty"`
	// Agent, when set, starts that agent instead of a program: "claude-code".
	// Its version and launch settings come from the Environment's manifest,
	// and Argv is then added to its arguments.
	Agent string `json:"agent,omitempty"`
	// Argv is the program. Empty means a shell.
	Argv []string `json:"argv,omitempty"`
	// Term, Rows and Cols describe the terminal of whoever starts it.
	Term string `json:"term,omitempty"`
	Rows uint16 `json:"rows,omitempty"`
	Cols uint16 `json:"cols,omitempty"`
}

// Session is one session. Sessions end with their Environment's container.
type Session struct {
	Environment string `json:"environment"`
	// ID is a number counted from 1 for each start of the container.
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	// Kind is "shell", "command" or an agent's type.
	Kind    string `json:"kind"`
	Command string `json:"command"`
	// State is "running" or "ended".
	State     string `json:"state"`
	ExitCode  int    `json:"exitCode"`
	Signal    string `json:"signal,omitempty"`
	StartedAt string `json:"startedAt"`
	EndedAt   string `json:"endedAt,omitempty"`
	// Attached is how many terminals are connected right now.
	Attached int `json:"attached"`
	// Conversation is the ID of the agent's conversation the session was
	// started as, and AgentVersion the version of the agent that runs it.
	// They are set for agent sessions, and are empty when the session's
	// command line does not say.
	Conversation string `json:"conversation,omitempty"`
	AgentVersion string `json:"agentVersion,omitempty"`
	// Activity is what a running agent last said it is doing: "idle"
	// (waiting for the user), "busy" or "finished" (a turn just ended), and
	// ActivitySince when it said so. Empty when it has said nothing.
	Activity      string `json:"activity,omitempty"`
	ActivitySince string `json:"activitySince,omitempty"`
	// UpgradeTo is, for an agent session that runs another version than
	// it should, the version it is to be moved to, and UpgradeWait why it
	// has not been yet; empty when it is moved at the next look.
	UpgradeTo   string `json:"upgradeTo,omitempty"`
	UpgradeWait string `json:"upgradeWait,omitempty"`
	// UpgradeNever says that the session cannot be moved, not even by hand:
	// it would come back as another session. It keeps its version until it
	// ends.
	UpgradeNever bool `json:"upgradeNever,omitempty"`
	// Outcome is set in the answer to a removal: "stopped" when the session
	// ran, was ended and is no longer listed, "removed" when it had ended
	// and is no longer listed. It is empty when the Environment's helper is
	// an older one that does not say; a session that ran is then ended but
	// still listed.
	Outcome string `json:"outcome,omitempty"`
}

// A session's terminal is reached with a WebSocket on
// GET /v1/environments/{name}/sessions/{session}/attach, which carries the
// frames of package stream.

// AgentVersion is one installed version of an agent.
type AgentVersion struct {
	Version     string `json:"version"`
	Platform    string `json:"platform"`
	Checksum    string `json:"checksum"`
	Size        int64  `json:"size"`
	InstalledAt string `json:"installedAt"`
	Default     bool   `json:"default"`
}

// InstallAgent is the body of POST /v1/agents/{type}/versions: download and
// verify a version. It answers when that is done, which takes as long as
// the download does.
type InstallAgent struct {
	// Version is a release number, "latest" or "stable". Empty means latest.
	Version string `json:"version,omitempty"`
	// Default makes the version the default one.
	Default bool `json:"default,omitempty"`
}

// SetAgentDefault is the body of PUT /v1/agents/{type}/default.
type SetAgentDefault struct {
	Version string `json:"version"`
}

// Login is what Claude Code says about its login, which every Environment
// shares. It is asked for each time; Habitat keeps none of it.
type Login struct {
	Agent    string `json:"agent"`
	LoggedIn bool   `json:"loggedIn"`
	// Method is how the user signed in, such as "claude.ai".
	Method string `json:"method,omitempty"`
	// Subscription is the kind of plan, when Claude Code names one.
	Subscription string `json:"subscription,omitempty"`
	// ExpiresAt is when the login has to be made again, when Claude Code
	// names a time. It is the date recorded on this machine: a login that
	// was ended early elsewhere still shows it.
	ExpiresAt string `json:"expiresAt,omitempty"`
}

// LoginRequest describes the terminal of whoever starts a login. It is sent
// as the query of GET /v1/agents/{type}/login/attach, a WebSocket that
// carries the frames of package stream between that terminal and Claude
// Code's own login command.
type LoginRequest struct {
	Term string
	Rows uint16
	Cols uint16
}

// Errors that decide the HTTP status of a failed request. Wrap them with %w.
var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrInvalid  = errors.New("invalid")
)
