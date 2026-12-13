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

// SessionRequest is the body of POST /v1/sessions: start a program on a
// terminal of its own and keep it running, whether or not anyone is attached.
type SessionRequest struct {
	// Name is optional and must be unique among the running sessions.
	Name string `json:"name,omitempty"`
	// Kind is a label Habitat chooses, such as "shell". The helper stores it
	// and gives it no meaning.
	Kind string `json:"kind"`
	// Argv is the program. Empty means the user's login shell.
	Argv []string `json:"argv,omitempty"`
	// Dir is the working directory. Empty means the helper's own, which is the
	// Environment's workspace.
	Dir string `json:"dir,omitempty"`
	// Env is added to the helper's environment.
	Env map[string]string `json:"env,omitempty"`
	// Term is the terminal type, the value of TERM. Empty means DefaultTerm.
	Term string `json:"term,omitempty"`
	// Rows and Cols are the first size of the terminal. 0 means 24 by 80.
	Rows uint16 `json:"rows,omitempty"`
	Cols uint16 `json:"cols,omitempty"`
}

// Session states.
const (
	SessionRunning = "running"
	SessionEnded   = "ended"
)

// Session is one session as the helper reports it.
type Session struct {
	// ID is a number counted from 1 for each start of the container.
	ID    string   `json:"id"`
	Name  string   `json:"name,omitempty"`
	Kind  string   `json:"kind"`
	Argv  []string `json:"argv"`
	State string   `json:"state"`
	PID   int      `json:"pid"`
	// ExitCode and Signal are set once the session has ended, as in ExecResult.
	ExitCode  int    `json:"exitCode"`
	Signal    string `json:"signal,omitempty"`
	StartedAt string `json:"startedAt"`
	EndedAt   string `json:"endedAt,omitempty"`
	// Term is the terminal type the session was started with.
	Term string `json:"term,omitempty"`
	// Attached is how many terminals are connected right now.
	Attached int `json:"attached"`
	// Activity is what an agent in a running session last said about
	// itself, or nil when it has said nothing.
	Activity *Activity `json:"activity,omitempty"`
	// Draft says that text was typed into the session that Enter has not
	// sent since. Output is when the program last wrote to its terminal;
	// empty when never.
	Draft  bool   `json:"draft,omitempty"`
	Output string `json:"output,omitempty"`
	// Late is, for an agent whose last turn was interrupted, how many of
	// the session's processes started after its first prompt and still
	// run; nil when that is not known.
	Late *int `json:"late,omitempty"`
	// Outcome is set in the answer to a removal, and says what that request
	// did. A helper built before this field existed leaves it empty; such a
	// helper ended a running session and kept it listed.
	Outcome string `json:"outcome,omitempty"`
}

const (
	// OutcomeStopped: the session ran, was ended, and is no longer listed.
	OutcomeStopped = "stopped"
	// OutcomeRemoved: the session had ended, and is no longer listed.
	OutcomeRemoved = "removed"
)

// Sessions live in the helper's memory and end with the container.
//
// GET    /v1/sessions               every session, oldest first
// POST   /v1/sessions               start one
// DELETE /v1/sessions/{ref}         end it if it runs, and forget it
// GET    /v1/sessions/{ref}/attach  WebSocket carrying stream frames
//
// {ref} is a session's ID or its name. When a session ends, the processes it
// started are ended with it, found the same way as for exec.
const (
	// SessionIDVar marks the processes of one session, as ExecIDVar does for
	// a command.
	SessionIDVar = "HABITAT_SESSION_ID"
	DefaultTerm  = "xterm-256color"
	// MaxSessions is how many sessions may run at once in one Environment.
	MaxSessions = 32
	// KeptSessions is how many ended sessions stay listed.
	KeptSessions = 16
	// ReplaySize is how much of a session's most recent output is kept, and
	// shown again to a terminal that attaches.
	ReplaySize = 256 << 10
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
