// Package helper is the program that runs inside every Environment container
// as its main process, and the client Habitat uses to talk to it.
//
// The two sides talk HTTP with JSON bodies over a Unix domain socket that
// belongs to one Environment. The helper runs as the Environment's ordinary
// user: it can do nothing the agent in that container cannot do itself, it has
// no access to Docker or to the Credential Store, and it makes no decisions.
//
// Habitat must not trust what comes back over the socket. The socket lives in
// a directory the Environment's user can write to, so a program in the
// container can answer in the helper's place.
package helper

import "errors"

// Protocol versions. A running container keeps the helper it was started
// with, so after an upgrade Habitat meets older helpers. GET /info is outside
// the versioned paths and never changes shape incompatibly; everything else is
// under /v<N>/. To change the protocol, add a version here and keep serving
// and speaking the old ones.
const ProtocolV1 = 1

// Protocols lists the versions this build can serve and speak, lowest first.
var Protocols = []int{ProtocolV1}

// SocketName is the file name of the helper's socket in the Environment's run
// directory.
const SocketName = "helper.sock"

// Info is the response of GET /info.
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	Protocols []int  `json:"protocols"`
	PID       int    `json:"pid"`
	UID       int    `json:"uid"`
	GID       int    `json:"gid"`
	Home      string `json:"home"`
	Dir       string `json:"dir"` // the helper's working directory
}

// ExecRequest is the body of POST /v1/exec: run one command to completion.
// It is for short commands whose output is wanted as a whole. Interactive
// sessions are a different mechanism.
//
// When the command ends, is timed out, or its caller goes away, the processes
// it started are ended too, including ones that moved to a session or process
// group of their own. The one exception is a process that replaced its whole
// environment, which removes ExecIDVar.
type ExecRequest struct {
	Argv []string `json:"argv"`
	// Dir is the working directory. Empty means the helper's own, which is the
	// Environment's workspace.
	Dir string `json:"dir,omitempty"`
	// Env is added to the helper's environment.
	Env map[string]string `json:"env,omitempty"`
	// Stdin is given to the command. Empty means no input.
	Stdin []byte `json:"stdin,omitempty"`
	// TimeoutSeconds ends the command if it runs longer. 0 means
	// DefaultExecTimeout; more than MaxExecTimeout is refused.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// ExecResult is the response of POST /v1/exec.
type ExecResult struct {
	// ExitCode is the command's exit code, or 128 plus the signal number if a
	// signal ended it, as a shell reports it.
	ExitCode int    `json:"exitCode"`
	Signal   string `json:"signal,omitempty"`
	TimedOut bool   `json:"timedOut,omitempty"`
	Stdout   []byte `json:"stdout,omitempty"`
	Stderr   []byte `json:"stderr,omitempty"`
	// Output beyond MaxOutput per stream is dropped and reported here.
	StdoutTruncated bool `json:"stdoutTruncated,omitempty"`
	StderrTruncated bool `json:"stderrTruncated,omitempty"`
}

// ExecIDVar is an environment variable the helper sets, to a value of its own
// choosing, for each command it runs. It is how the helper finds what a
// command started once the command is over.
const ExecIDVar = "HABITAT_EXEC_ID"

// Limits of POST /v1/exec.
const (
	DefaultExecTimeout = 60   // seconds
	MaxExecTimeout     = 3600 // seconds
	MaxOutput          = 1 << 20
	MaxStdin           = 1 << 20
)

// Error is the body of every non-2xx response.
type Error struct {
	Message string `json:"error"`
}

// Errors the client returns.
var (
	// ErrUnreachable means nothing answered on the socket.
	ErrUnreachable = errors.New("the helper is not reachable")
	// ErrProtocol means the helper speaks no protocol version this build knows.
	ErrProtocol = errors.New("no common protocol version")
	// ErrRefused means the helper answered and refused the request, for
	// example because the command does not exist.
	ErrRefused = errors.New("refused by the helper")
)
