package environment

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/claudecode/shared"
	"github.com/cfsghost/habitat/internal/helper"
	"github.com/cfsghost/habitat/internal/store"
)

// A Claude Code session keeps running the version it was started with. When
// another version becomes the one it should run, Habitat ends the session
// and starts it again with that version, in the same conversation, at a
// moment when that interrupts nothing (design 9.1.1).

// DefaultUpgradeInterval is the pause between two looks at the sessions
// that still run another version than they should.
const DefaultUpgradeInterval = 30 * time.Second

// How long a session must have been quiet before it is started again. Claude
// Code says "idle" by itself a minute after a turn, when no agent runs in
// the background. After an interrupted turn it says nothing more, so a turn
// that ended longer ago counts as well, if no work it started runs on.
const (
	idleFor     = time.Minute
	finishedFor = 5 * time.Minute
)

// Upgrade moves agent sessions to the version they should run, and removes
// the versions that were replaced once every session has moved. It looks when
// Habitat starts and when a version is installed or made the default, and
// then again after every UpgradeInterval for as long as a session is left
// on another version. It returns when ctx ends.
func (m *Manager) Upgrade(ctx context.Context) {
	if m.cfg.ClaudeCode == nil {
		return
	}
	interval := m.cfg.UpgradeInterval
	if interval <= 0 {
		interval = DefaultUpgradeInterval
	}
	for {
		var again <-chan time.Time
		var timer *time.Timer
		if m.upgradeOnce(ctx, time.Now()) > 0 {
			timer = time.NewTimer(interval)
			again = timer.C
		}
		select {
		case <-ctx.Done():
		case <-m.upgrade:
		case <-again:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// upgradeSoon makes Upgrade look now.
func (m *Manager) upgradeSoon() {
	select {
	case m.upgrade <- struct{}{}:
	default:
	}
}

// upgradeOnce looks at every running Environment once and returns how many
// agent sessions are left on another version than they should run.
func (m *Manager) upgradeOnce(ctx context.Context, now time.Time) (left int) {
	if def, err := m.cfg.ClaudeCode.Default(); err != nil || def == "" {
		return 0
	}
	rows, err := m.st.Environments(ctx)
	if err != nil {
		m.log.Warn("cannot look for agent sessions to upgrade", "error", err)
		return 1
	}
	// The versions that manifests name are kept, whether they run or not.
	named, certain := map[string]bool{}, true
	for _, e := range rows {
		a, target, err := m.agentTarget(&e)
		if err != nil {
			// What it names is not known, so nothing is removed.
			certain = false
			continue
		}
		if a.Version != "" {
			named[a.Version] = true
		}
		if m.observe(ctx, &e).Phase != PhaseRunning {
			continue
		}
		one, cancel := context.WithTimeout(ctx, 30*time.Second)
		left += m.upgradeEnvironment(one, &e, a, target, now)
		cancel()
	}
	if left == 0 && certain && ctx.Err() == nil {
		m.removeUnused(ctx, named)
	}
	return left
}

// agentTarget returns the Claude Code settings of an Environment's manifest
// and the version its sessions should run: the one it names, or else the
// default. The version is empty when there is none.
func (m *Manager) agentTarget(e *store.Environment) (Agent, string, error) {
	var a Agent
	mf, err := m.manifest(e)
	if err != nil {
		return a, "", err
	}
	for _, x := range mf.Agents {
		if x.Type == AgentClaudeCode {
			a = x
		}
	}
	if a.Version != "" {
		return a, a.Version, nil
	}
	def, err := m.cfg.ClaudeCode.Default()
	return a, def, err
}

// behind returns the version a running agent session runs when that is not
// the target, and "" otherwise.
func behind(s helper.Session, target string) string {
	if s.Kind != AgentClaudeCode || s.State != helper.SessionRunning || target == "" {
		return ""
	}
	if _, version := conversationOf(s.Argv); version != target {
		return version
	}
	return ""
}

// upgradeEnvironment moves the sessions of one Environment that can be
// moved now, and returns how many are left on another version.
func (m *Manager) upgradeEnvironment(ctx context.Context, e *store.Environment, a Agent, target string, now time.Time) (left int) {
	list, err := m.hp.Sessions(ctx, m.socket(e.ID))
	if err != nil {
		// Asked again at the next look: it may have sessions to move.
		m.log.Warn("cannot look for agent sessions to upgrade", "environment", e.Name, "error", helperError(e.Name, err))
		return 1
	}
	if len(list) > maxListed {
		list = list[:maxListed]
	}
	for _, s := range list {
		version := behind(s, target)
		if version == "" {
			continue
		}
		left++
		log := m.log.With("environment", e.Name, "session", s.ID, "name", s.Name, "from", version, "to", target)
		if why := m.waits(e, a, s, now, false); why != "" {
			log.Debug("agent session stays on its version for now", "reason", why)
			continue
		}
		if _, err := m.restartSession(ctx, e, a, s, target, now, false); err != nil {
			log.Warn("agent session was not moved to the new version", "error", err)
			continue
		}
		log.Info("agent session moved to the new version")
		left--
	}
	return left
}

// waits says why a session is not started again now, or "" when it may be.
// When asked for by hand, only what would make the new session another one
// than the old counts.
//
// What the session says about itself comes from inside the Environment. It
// decides only when that session is restarted, and what it is restarted
// with is worked out here.
func (m *Manager) waits(e *store.Environment, a Agent, s helper.Session, now time.Time, byHand bool) string {
	// Only a session that runs exactly what Habitat starts by itself: one
	// started with arguments of its own would get them a second time, and
	// among them may be a prompt.
	started, version := conversationOf(s.Argv)
	if started == "" || choosesConversation(a.Args) {
		return "its conversation is not known"
	}
	plain := false
	for _, how := range []string{"--session-id", "--resume"} {
		if reflect.DeepEqual(s.Argv, agentArgv(version, a, e.Name, s.Name, []string{how, started}, nil)) {
			plain = true
		}
	}
	if !plain {
		return "it was started with arguments of its own, which starting it again would repeat"
	}
	if byHand {
		return ""
	}
	if s.Attached > 0 {
		return "a terminal is attached to it"
	}
	seen, ok := sessionFromHelper(e.Name, s)
	since, err := time.Parse(time.RFC3339Nano, seen.ActivitySince)
	if !ok || seen.Activity == "" || err != nil {
		return "it has not said what it is doing"
	}
	quiet := now.Sub(since)
	switch seen.Activity {
	case helper.ActivityBusy:
		return "it is working on a prompt"
	case helper.ActivityWaiting:
		return fmt.Sprintf("its last turn left work in the background (%d running, %d scheduled)", s.Activity.Tasks, s.Activity.Crons)
	case helper.ActivityIdle:
		if quiet < idleFor {
			return "it has been idle for less than a minute"
		}
	case helper.ActivityFinished:
		if quiet < finishedFor {
			return "its last turn ended less than 5 minutes ago"
		}
	case helper.ActivityInterrupted:
		switch {
		case quiet < finishedFor:
			return "its last turn was interrupted less than 5 minutes ago"
		case s.Late == nil:
			return "its last turn was interrupted, and whether what it started still runs is not known"
		case *s.Late > 0:
			return fmt.Sprintf("its last turn was interrupted, and %d processes it started still run", *s.Late)
		}
	}
	// Claude Code redraws while it works. A screen that changed lately
	// means it did something that it did not say.
	if out, err := time.Parse(time.RFC3339Nano, s.Output); err == nil && now.Sub(out) < idleFor {
		return "its screen changed less than a minute ago"
	}
	// What was typed and not sent is in its input box, and starting it
	// again would lose it.
	if s.Draft {
		return "something was typed into it and not sent with Enter"
	}
	return ""
}

// restartSession ends a session and starts it again under the same name
// with another version, in the conversation it is in now.
func (m *Manager) restartSession(ctx context.Context, e *store.Environment, a Agent, s helper.Session, target string, now time.Time, byHand bool) (helper.Session, error) {
	var none helper.Session
	seen, ok := sessionFromHelper(e.Name, s)
	if !ok || seen.Conversation == "" {
		return none, fmt.Errorf("its conversation is not known")
	}
	// As for any start of an agent session: see SessionStart.
	m.agents.RLock()
	defer m.agents.RUnlock()
	m.trustMu.Lock()
	defer m.trustMu.Unlock()
	if _, err := m.cfg.ClaudeCode.Installed(target); err != nil {
		return none, err
	}
	socket := m.socket(e.ID)
	// One more look, as late as can be: someone may have come to it, or
	// sent it a prompt, since the list was made.
	list, err := m.hp.Sessions(ctx, socket)
	if err != nil {
		return none, helperError(e.Name, err)
	}
	still := false
	for _, x := range list {
		if x.ID == s.ID && x.PID == s.PID && x.StartedAt == s.StartedAt && reflect.DeepEqual(x.Argv, s.Argv) {
			if why := m.waits(e, a, x, now, byHand); why != "" {
				return none, fmt.Errorf("not now: %s", why)
			}
			still = true
		}
	}
	if !still {
		return none, fmt.Errorf("it is no longer there")
	}
	// All that the new session needs is ready before the old one ends, so
	// that nothing can stop it from being started after.
	resume := []string{"--resume", seen.Conversation}
	env, err := m.processEnv(ctx, e, shared.Env())
	if err != nil {
		return none, err
	}
	if _, err := m.hp.RemoveSession(ctx, socket, s.ID); err != nil {
		return none, helperError(e.Name, err)
	}
	req := helper.SessionRequest{
		Name: s.Name, Kind: AgentClaudeCode, Env: env, Term: s.Term,
		Argv: agentArgv(target, a, e.Name, s.Name, resume, nil),
	}
	if !termType.MatchString(req.Term) {
		req.Term = ""
	}
	started, err := m.hp.StartSession(ctx, socket, req)
	if err == nil {
		return started, nil
	}
	// It is ended by now. Better the version it had than no session.
	req.Argv = agentArgv(seen.AgentVersion, a, e.Name, s.Name, resume, nil)
	if _, again := m.hp.StartSession(ctx, socket, req); again != nil {
		return none, fmt.Errorf("it was ended and could not be started again (%v). Its conversation is %s: start it with --resume", helperError(e.Name, again), seen.Conversation)
	}
	return none, fmt.Errorf("it runs the version it had again: %w", helperError(e.Name, err))
}

// SessionUpgrade moves one agent session to the version it should run now,
// whatever it is doing: the user asked for it. session is an ID or a name.
func (m *Manager) SessionUpgrade(ctx context.Context, name, session string) (api.Session, error) {
	var none api.Session
	if m.cfg.ClaudeCode == nil {
		return none, fmt.Errorf("this Habitat service has no place to keep Claude Code")
	}
	e, err := m.byName(ctx, name)
	if err != nil {
		return none, err
	}
	if err := m.mustRun(ctx, &e); err != nil {
		return none, err
	}
	a, target, err := m.agentTarget(&e)
	if err != nil {
		return none, err
	}
	list, err := m.hp.Sessions(ctx, m.socket(e.ID))
	if err != nil {
		return none, helperError(name, err)
	}
	var s *helper.Session
	for i := range list {
		x := &list[i]
		if x.State == helper.SessionRunning && (x.ID == session || (x.Name != "" && x.Name == session)) {
			s = x
		}
	}
	switch {
	case s == nil:
		return none, fmt.Errorf("%w: environment %q has no running session %q. To see its sessions: habitat session list %s", api.ErrNotFound, name, session, name)
	case s.Kind != AgentClaudeCode:
		return none, fmt.Errorf("%w: session %s in %s does not run Claude Code", api.ErrInvalid, s.ID, name)
	case target == "":
		return none, fmt.Errorf("%w: no version of Claude Code is installed. Install one with: habitat agent install", api.ErrConflict)
	case behind(*s, target) == "":
		return none, fmt.Errorf("%w: session %s in %s already runs Claude Code %s, the version it should run", api.ErrConflict, s.ID, name, target)
	}
	if why := m.waits(&e, a, *s, time.Now(), true); why != "" {
		return none, fmt.Errorf("%w: session %s in %s cannot be moved: %s. End it, and start it again with: habitat session start %s --claude -- --resume <conversation>", api.ErrConflict, s.ID, name, why, name)
	}
	started, err := m.restartSession(ctx, &e, a, *s, target, time.Now(), true)
	if err != nil {
		return none, fmt.Errorf("session %s in %s was not moved: %w", s.ID, name, err)
	}
	m.upgradeSoon() // the version it left may be free now
	out, ok := sessionFromHelper(name, started)
	if !ok {
		return none, fmt.Errorf("the helper in environment %q gave an answer that cannot be used", name)
	}
	return out, nil
}

// noteUpgrades says, of each agent session in a list that runs another
// version than it should, which version that is and why it has not moved
// yet. It is for the list of sessions, and judges what the list shows.
func (m *Manager) noteUpgrades(e *store.Environment, raw []helper.Session, out []api.Session) {
	if m.cfg.ClaudeCode == nil {
		return
	}
	a, target, err := m.agentTarget(e)
	if err != nil || target == "" {
		return
	}
	now := time.Now()
	for i := range out {
		for _, s := range raw {
			if s.ID != out[i].ID || behind(s, target) == "" {
				continue
			}
			out[i].UpgradeTo = target
			out[i].UpgradeWait = m.waits(e, a, s, now, false)
			out[i].UpgradeNever = m.waits(e, a, s, now, true) != ""
		}
	}
}

// removeUnused removes the versions that an upgrade left behind: those that
// were the default once, are not named by a manifest and are not running
// anywhere. A version that was installed and never was the default stays:
// someone asked for it.
func (m *Manager) removeUnused(ctx context.Context, named map[string]bool) {
	m.arriving.Lock()
	defer m.arriving.Unlock()
	for _, version := range m.cfg.ClaudeCode.Retired() {
		if named[version] {
			continue
		}
		// Refused while something runs it, started by Habitat or not.
		if err := m.AgentRemove(ctx, AgentClaudeCode, version); err != nil {
			m.log.Debug("replaced version of Claude Code is kept", "version", version, "reason", err)
			continue
		}
		m.log.Info("removed a version of Claude Code that was replaced and that nothing runs", "version", version)
	}
}
