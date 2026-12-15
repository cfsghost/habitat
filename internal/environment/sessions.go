package environment

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/helper"
	"github.com/cfsghost/habitat/internal/store"
	"github.com/cfsghost/habitat/internal/stream"
)

// Sessions are kept by the helper inside each Environment's container, not by
// Habitat: they exist exactly as long as that container runs, so there is
// nothing to store and nothing to bring back in line. Habitat finds out by
// asking. That is also why they survive a restart of Habitat.

// Session kinds.
const (
	SessionShell   = "shell"
	SessionCommand = "command"
	// An agent session's kind is the agent's type, such as "claude-code".
)

var (
	sessionRef  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	sessionName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	sessionID   = regexp.MustCompile(`^[0-9]{1,9}$`)
	termType    = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)
)

// maxListed bounds how many sessions are taken from one helper's answer.
const maxListed = helper.MaxSessions + helper.KeptSessions

// SessionStart starts a program on a terminal of its own in the Environment.
func (m *Manager) SessionStart(ctx context.Context, name string, req api.SessionRequest) (api.Session, error) {
	var none api.Session
	switch {
	case req.Name != "" && !sessionName.MatchString(req.Name):
		return none, fmt.Errorf("%w: a session name is 1 to 32 lower-case letters, digits and hyphens, and starts with a letter", api.ErrInvalid)
	case len(req.Argv) > 0 && req.Argv[0] == "":
		return none, fmt.Errorf("%w: no command given", api.ErrInvalid)
	}
	// The terminal type comes from the user's own environment and is only a
	// hint. One that cannot be used is left out, not refused.
	if !termType.MatchString(req.Term) {
		req.Term = ""
	}
	e, err := m.byName(ctx, name)
	if err != nil {
		return none, err
	}
	if err := m.mustRun(ctx, &e); err != nil {
		return none, err
	}
	hreq := helper.SessionRequest{Name: req.Name, Kind: SessionCommand, Argv: req.Argv, Term: req.Term, Rows: req.Rows, Cols: req.Cols}
	switch {
	case req.Agent != "":
		// The version stays installed from here until the helper has it
		// running, after which it is found among the sessions.
		m.agents.RLock()
		defer m.agents.RUnlock()
		// And no other Claude Code starts, and no workspace is marked as
		// trusted, until this one is running and can be found: see trust.
		m.trustMu.Lock()
		defer m.trustMu.Unlock()
		if hreq.Argv, hreq.Env, err = m.agentCommand(ctx, &e, req); err != nil {
			return none, err
		}
		hreq.Kind = req.Agent
	case len(req.Argv) == 0:
		hreq.Kind = SessionShell
	}
	// The Environment's variables, under what Habitat sets itself.
	if hreq.Env, err = m.processEnv(ctx, &e, hreq.Env); err != nil {
		return none, err
	}
	s, err := m.hp.StartSession(ctx, m.socket(e.ID), hreq)
	if err != nil {
		return none, helperError(name, err)
	}
	out, ok := sessionFromHelper(name, s)
	if !ok {
		return none, fmt.Errorf("the helper in environment %q gave an answer that cannot be used", name)
	}
	return out, nil
}

// Sessions lists the sessions of one Environment, oldest first, or of every
// running Environment when name is empty.
func (m *Manager) Sessions(ctx context.Context, name string) ([]api.Session, error) {
	if name != "" {
		e, err := m.byName(ctx, name)
		if err != nil {
			return nil, err
		}
		if err := m.mustRun(ctx, &e); err != nil {
			return nil, err
		}
		return m.sessionsOf(ctx, e)
	}
	rows, err := m.st.Environments(ctx)
	if err != nil {
		return nil, err
	}
	out := []api.Session{}
	for _, e := range rows {
		if m.observe(ctx, &e).Phase != PhaseRunning {
			continue
		}
		// One Environment that does not answer must not hide the others.
		one, cancel := context.WithTimeout(ctx, 5*time.Second)
		list, err := m.sessionsOf(one, e)
		cancel()
		if err != nil {
			m.log.Warn("cannot list sessions", "environment", e.Name, "error", err)
			continue
		}
		out = append(out, list...)
	}
	return out, nil
}

func (m *Manager) sessionsOf(ctx context.Context, e store.Environment) ([]api.Session, error) {
	list, err := m.hp.Sessions(ctx, m.socket(e.ID))
	if err != nil {
		return nil, helperError(e.Name, err)
	}
	out := []api.Session{}
	for _, s := range list {
		if len(out) == maxListed {
			break
		}
		if v, ok := sessionFromHelper(e.Name, s); ok {
			out = append(out, v)
		}
	}
	m.noteUpgrades(&e, list, out)
	return out, nil
}

// SessionRemove ends a session if it runs and takes it off the list. session
// is an ID or a name. The helper does both in one request and says which it
// was. Habitat does not follow up with a second request: the container may
// have been replaced in between, and IDs start again at 1 in the new one.
func (m *Manager) SessionRemove(ctx context.Context, name, session string) (api.Session, error) {
	var none api.Session
	socket, err := m.sessionSocket(ctx, name, session)
	if err != nil {
		return none, err
	}
	s, err := m.hp.RemoveSession(ctx, socket, session)
	if err != nil {
		return none, helperError(name, err)
	}
	out, ok := sessionFromHelper(name, s)
	if !ok {
		return none, fmt.Errorf("the helper in environment %q gave an answer that cannot be used", name)
	}
	if s.Outcome == helper.OutcomeStopped || s.Outcome == helper.OutcomeRemoved {
		out.Outcome = s.Outcome
	}
	return out, nil
}

// SessionAttach connects to a session's terminal. ctx bounds only the
// connecting. What arrives on the connection comes from inside the
// Environment and is terminal output for the user, nothing else.
func (m *Manager) SessionAttach(ctx context.Context, name, session string) (stream.Conn, error) {
	socket, err := m.sessionSocket(ctx, name, session)
	if err != nil {
		return nil, err
	}
	conn, err := m.hp.Attach(ctx, socket, session)
	if err != nil {
		return nil, helperError(name, err)
	}
	return conn, nil
}

func (m *Manager) sessionSocket(ctx context.Context, name, session string) (string, error) {
	if !sessionRef.MatchString(session) {
		return "", fmt.Errorf("%w: %q is not a session ID or name", api.ErrInvalid, session)
	}
	e, err := m.byName(ctx, name)
	if err != nil {
		return "", err
	}
	if err := m.mustRun(ctx, &e); err != nil {
		return "", err
	}
	return m.socket(e.ID), nil
}

// sessionFromHelper copies what Habitat reports about a session out of the
// helper's answer. The answer comes from inside the Environment: anything
// that does not look like what a helper sends is dropped or cleaned, so that
// it cannot disturb the terminal it is listed on.
func sessionFromHelper(env string, s helper.Session) (api.Session, bool) {
	if !sessionID.MatchString(s.ID) || (s.State != helper.SessionRunning && s.State != helper.SessionEnded) {
		return api.Session{}, false
	}
	out := api.Session{
		Environment: env, ID: s.ID, State: s.State,
		Kind: printable(s.Kind, 32), Command: printable(strings.Join(s.Argv, " "), 200),
		StartedAt: timestamp(s.StartedAt), EndedAt: timestamp(s.EndedAt),
		Attached: min(max(s.Attached, 0), 9999),
	}
	if sessionName.MatchString(s.Name) {
		out.Name = s.Name
	}
	if s.Kind == AgentClaudeCode {
		out.Conversation, out.AgentVersion = conversationOf(s.Argv)
		// What the agent says about itself, when it has said something
		// that has the form it must have.
		if a := s.Activity; a != nil && s.State == helper.SessionRunning && timestamp(a.At) != "" && helper.ValidActivity(a.State) {
			out.Activity, out.ActivitySince = a.State, a.At
			// The conversation it is in now, which is another one after
			// /clear or /resume.
			if id := strings.ToLower(a.Conversation); conversationID.MatchString(id) {
				out.Conversation = id
			}
		}
	}
	if s.State == helper.SessionEnded {
		out.ExitCode = min(max(s.ExitCode, 0), 255)
		out.Signal = printable(s.Signal, 32)
	}
	return out, true
}

// printable keeps at most n characters of s and replaces what a terminal
// would act on instead of showing.
func printable(s string, n int) string {
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count == n {
			b.WriteString("...")
			break
		}
		if !unicode.IsPrint(r) {
			r = '?'
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

func timestamp(s string) string {
	if _, err := time.Parse(time.RFC3339, s); err != nil {
		return ""
	}
	return s
}
