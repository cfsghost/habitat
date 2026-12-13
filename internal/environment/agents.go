package environment

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/claudecode"
	"github.com/cfsghost/habitat/internal/claudecode/shared"
	"github.com/cfsghost/habitat/internal/helper"
	"github.com/cfsghost/habitat/internal/store"
)

// Agent programs are kept once, in the data volume, and every Environment
// sees them read-only (design 5.5). Habitat only puts the program there and
// starts it: it takes no part in how the agent signs in or what it sends.

func (m *Manager) claudeCode(agent string) (*claudecode.Store, error) {
	if agent != AgentClaudeCode {
		return nil, fmt.Errorf("%w: agent %q is not supported (only %q)", api.ErrInvalid, agent, AgentClaudeCode)
	}
	if m.cfg.ClaudeCode == nil {
		return nil, fmt.Errorf("this Habitat service has no place to keep Claude Code")
	}
	return m.cfg.ClaudeCode, nil
}

// agentCommand works out what an agent session runs: the version named by
// the Environment's manifest, or the default one, with the manifest's launch
// settings and then the arguments of this one start.
func (m *Manager) agentCommand(ctx context.Context, e *store.Environment, req api.SessionRequest) (argv []string, env map[string]string, err error) {
	cc, err := m.claudeCode(req.Agent)
	if err != nil {
		return nil, nil, err
	}
	if err := ValidateAgentArgs(req.Argv); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", api.ErrInvalid, err)
	}
	mf, err := m.manifest(e)
	if err != nil {
		return nil, nil, err
	}
	var a Agent
	for _, x := range mf.Agents {
		if x.Type == req.Agent {
			a = x
		}
	}
	version := a.Version
	if version == "" {
		if version, err = cc.Default(); err != nil {
			return nil, nil, err
		}
		if version == "" {
			return nil, nil, fmt.Errorf("%w: no version of Claude Code is installed. Install one with: habitat agent install", api.ErrConflict)
		}
	}
	if _, err := cc.Installed(version); err != nil {
		return nil, nil, fmt.Errorf("environment %q asks for a version that is not there: %w", e.Name, err)
	}
	// A container from before agents were mounted cannot see the program,
	// and one from before the shared directory was mounted would keep a
	// login and a history of its own.
	if c, ok := m.runningContainer(ctx, e); ok && c.Labels[LabelAgents] != agentsMounted {
		return nil, nil, fmt.Errorf("%w: the container of environment %q was created by an older Habitat and does not have what Claude Code needs. Run: habitat env rebuild %s", api.ErrConflict, e.Name, e.Name)
	}
	// The conversation gets an ID that Habitat chose, so that it is known
	// without reading anything Claude Code wrote, and the session can later
	// be started again where it left off.
	var conversation []string
	if !choosesConversation(a.Args) && !choosesConversation(req.Argv) {
		id, err := newConversationID()
		if err != nil {
			return nil, nil, err
		}
		conversation = []string{"--session-id", id}
	}
	m.trust(ctx, e)
	return agentArgv(version, a, e.Name, req.Name, conversation, req.Argv), shared.Env(), nil
}

// agentArgv is the command line of a Claude Code session: the program of a
// version, the manifest's launch settings, the name it shows, which
// conversation it is (unless the arguments say), the hooks through which it
// says what it is doing (design 9.1.1, unless the arguments bring settings
// of their own), and then the manifest's arguments and those of this start.
func agentArgv(version string, a Agent, environment, session string, conversation, args []string) []string {
	argv := []string{claudecode.Path(version)}
	if a.PermissionMode != "" {
		argv = append(argv, "--permission-mode", a.PermissionMode)
	}
	if a.Model != "" {
		argv = append(argv, "--model", a.Model)
	}
	rest := append(append([]string{}, a.Args...), args...)
	if !namesSession(rest) {
		argv = append(argv, "--name", displayName(environment, session))
	}
	argv = append(argv, conversation...)
	if !hasFlag(rest, "--settings") {
		argv = append(argv, "--settings", activityHooks)
	}
	return append(argv, rest...)
}

// displayName is what a session is called in Claude Code's own lists, among
// them the list of Remote Control sessions in the Claude app: the
// Environment's name, and after it the session's when it has one. Without a
// name Claude Code makes one up, and replaces it with words from the
// conversation once there is one, so nothing would say which Environment a
// session is in.
func displayName(environment, session string) string {
	if session == "" {
		return environment
	}
	return environment + "-" + session
}

// namesSession reports whether the arguments already give the session a
// name, which is then the user's choice and is left alone. --name and -n
// take a name. --remote-control and --rc may be given without one, and then
// name nothing. What follows a bare "--" is not options.
func namesSession(args []string) bool {
	for i, a := range args {
		if a == "--" {
			return false
		}
		next := ""
		if i+1 < len(args) {
			next = args[i+1]
		}
		for _, flag := range []string{"--name", "-n"} {
			if a == flag || strings.HasPrefix(a, flag+"=") {
				return true
			}
		}
		for _, flag := range []string{"--remote-control", "--rc"} {
			if strings.HasPrefix(a, flag+"=") && a != flag+"=" {
				return true
			}
			if a == flag && next != "" && !strings.HasPrefix(next, "-") {
				return true
			}
		}
	}
	return false
}

// A conversation's ID, as Claude Code wants it: a UUID.
var conversationID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// newConversationID makes up a random (version 4) UUID. Tests replace it.
var newConversationID = func() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

// The options with which the user says which conversation a session is:
// a new one with an ID of their own, or an earlier one.
var conversationFlags = []string{"--session-id", "--resume", "-r", "--continue", "-c", "--fork-session"}

// choosesConversation reports whether the arguments already say which
// conversation the session is. That is the user's choice and is left alone.
func choosesConversation(args []string) bool { return hasFlag(args, conversationFlags...) }

// hasFlag reports whether one of the options is among the arguments. What
// follows a bare "--" is not options.
func hasFlag(args []string, flags ...string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		for _, flag := range flags {
			if a == flag || strings.HasPrefix(a, flag+"=") {
				return true
			}
		}
	}
	return false
}

// activityHooks is what Claude Code is given with --settings: hooks, run
// next to the user's own, that pass what Claude Code is doing to the helper.
// Claude Code names each event and the conversation on the hook's input.
var activityHooks = func() string {
	run := []any{map[string]any{"type": "command", "command": path.Join(HelperDir, helper.BinaryName) + " claude-code hook", "timeout": 5}}
	hooks := map[string]any{}
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "Stop", "StopFailure", "Interrupt"} {
		hooks[event] = []any{map[string]any{"hooks": run}}
	}
	hooks["Notification"] = []any{map[string]any{"matcher": "idle_prompt", "hooks": run}}
	out, err := json.Marshal(map[string]any{"hooks": hooks})
	if err != nil {
		panic(err)
	}
	return string(out)
}()

// conversationOf reads, from the command line a Claude Code session was
// started with, which conversation it is and which version runs it. Either
// is empty when the command line does not say: a conversation continued
// with --continue, picked from Claude Code's list, or forked gets an ID
// that Habitat is not told.
//
// This is the conversation the session began as. One that the user changes
// inside Claude Code (with /clear or /resume) is not followed.
func conversationOf(argv []string) (id, version string) {
	if len(argv) == 0 {
		return "", ""
	}
	if rest, ok := strings.CutPrefix(argv[0], claudecode.MountDir+"/"); ok {
		if v, _, ok := strings.Cut(rest, "/"); ok && claudecode.ValidVersion(v) {
			version = v
		}
	}
	for i, a := range argv[1:] {
		if a == "--" {
			break
		}
		if a == "--fork-session" || a == "--continue" || a == "-c" {
			return "", version
		}
		for _, flag := range []string{"--session-id", "--resume", "-r"} {
			v, ok := strings.CutPrefix(a, flag+"=")
			if !ok && a == flag && i+2 < len(argv) {
				v, ok = argv[i+2], true
			}
			if ok && id == "" && conversationID.MatchString(strings.ToLower(v)) {
				id = strings.ToLower(v)
			}
		}
	}
	return id, version
}

// trust records, before Claude Code starts, that the Environment's workspace
// is a trusted folder, so that a session does not open with a question
// nobody may be there to answer. The folder is the Environment's own and
// holds what the user put there.
//
// The record is in a file Claude Code writes, in a directory every
// Environment can write. Habitat, which holds the Docker socket, does not
// read it: the helper makes the change inside the Environment, as its user.
// If that fails the session starts all the same and Claude Code asks.
//
// Claude Code rewrites the whole file while it runs, and so does this change,
// so one of them could undo what the other just wrote. Two things keep that
// from happening. Habitat makes one such change at a time, which also covers
// two Environments started at the same moment. And it makes none while Claude
// Code runs anywhere, in an Environment or for a login, or while that cannot
// be told: then Claude Code asks its question, and records the answer itself.
// The caller holds trustMu from before this check until the helper has
// answered that the new Claude Code is running, where the next check finds
// it, and a utility container is created under the same lock. So nothing
// Habitat starts can begin between the check and the change, or go unseen by
// the next check. A Claude Code started by hand in that instant is not
// excluded; shared.Trust says what is done about it.
func (m *Manager) trust(ctx context.Context, e *store.Environment) {
	if busy, err := m.claudeCodeRuns(ctx, ""); busy {
		m.log.Info("the workspace is not marked as trusted while Claude Code is running; it will ask", "environment", e.Name)
		return
	} else if err != nil {
		m.log.Warn("the workspace is not marked as trusted: cannot tell whether Claude Code is running", "environment", e.Name, "error", err)
		return
	}
	one, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	res, err := m.hp.Exec(one, m.socket(e.ID), helper.ExecRequest{
		Argv: []string{
			path.Join(HelperDir, helper.BinaryName), "claude-code", "trust",
			"--config", shared.MountDir, "--workspace", path.Join(WorkspaceRoot, e.Name),
		},
		TimeoutSeconds: 10,
	})
	switch {
	case err != nil:
		m.log.Warn("cannot mark the workspace as trusted", "environment", e.Name, "error", err)
	case res.ExitCode != 0 || res.TimedOut:
		m.log.Warn("cannot mark the workspace as trusted", "environment", e.Name, "exitCode", res.ExitCode, "output", printable(string(res.Stderr), 300))
	}
}

func agentVersion(r claudecode.Release, def string) api.AgentVersion {
	return api.AgentVersion{
		Version: r.Version, Platform: r.Platform, Checksum: r.Checksum, Size: r.Size,
		InstalledAt: r.InstalledAt, Default: r.Version == def,
	}
}

// AgentVersions lists the installed versions of an agent, newest first.
func (m *Manager) AgentVersions(_ context.Context, agent string) ([]api.AgentVersion, error) {
	cc, err := m.claudeCode(agent)
	if err != nil {
		return nil, err
	}
	list, def, err := cc.List()
	if err != nil {
		return nil, err
	}
	out := []api.AgentVersion{}
	for _, r := range list {
		out = append(out, agentVersion(r, def))
	}
	return out, nil
}

// AgentInstall downloads and verifies a version of an agent.
func (m *Manager) AgentInstall(ctx context.Context, agent string, req api.InstallAgent) (api.AgentVersion, error) {
	var none api.AgentVersion
	cc, err := m.claudeCode(agent)
	if err != nil {
		return none, err
	}
	version, err := cc.Resolve(ctx, req.Version)
	if err != nil {
		return none, err
	}
	// Not removed as unused between its arrival and its becoming the default.
	m.arriving.RLock()
	defer m.arriving.RUnlock()
	defer m.upgradeSoon()
	r, err := cc.Install(ctx, version)
	if err != nil {
		return none, err
	}
	if req.Default {
		if err := cc.SetDefault(version); err != nil {
			return none, err
		}
	}
	def, err := cc.Default()
	return agentVersion(r, def), err
}

// AgentSetDefault makes an installed version the one used by Environments
// that name none. Sessions that already run are moved to it once they are
// idle: see Upgrade.
func (m *Manager) AgentSetDefault(_ context.Context, agent, version string) (api.AgentVersion, error) {
	var none api.AgentVersion
	cc, err := m.claudeCode(agent)
	if err != nil {
		return none, err
	}
	if err := cc.SetDefault(version); err != nil {
		return none, err
	}
	m.upgradeSoon()
	r, err := cc.Installed(version)
	return agentVersion(r, version), err
}

// AgentRemove deletes an installed version, unless it is the default or a
// session is running it.
func (m *Manager) AgentRemove(ctx context.Context, agent, version string) error {
	cc, err := m.claudeCode(agent)
	if err != nil {
		return err
	}
	// From the look at what runs until the version is gone, no agent session
	// may start. That stretch begins only once this version is free: waiting
	// for it, for example while it is being downloaded, must not hold up
	// sessions and removals of other versions.
	locked := false
	defer func() {
		if locked {
			m.agents.Unlock()
		}
	}()
	return cc.Remove(ctx, version, func() (bool, error) {
		m.agents.Lock()
		locked = true
		return m.agentInUse(ctx, version)
	})
}

// listPrograms prints the program of every process in the container.
const listPrograms = `for p in /proc/[0-9]*/exe; do readlink "$p" 2>/dev/null; done; true`

// agentInUse reports whether a version is being run in any Environment. It
// does not go by how sessions were started: Claude Code started from a shell
// session, or by a command, counts just the same. The helper is asked for
// the program of every process in the container and the version's directory
// is looked for among them.
//
// An Environment that cannot be asked, or whose answer is not complete,
// counts as using it: the version is then kept, which costs disk space and
// nothing else. Two things are out of reach. A process of another user in
// the container cannot be looked at by the helper. And the answer comes from
// inside the Environment, so an Environment can hide that it runs a version;
// what it loses by that is its own running program.
func (m *Manager) agentInUse(ctx context.Context, version string) (bool, error) {
	return m.claudeCodeRuns(ctx, version)
}

// claudeCodeRuns reports whether Claude Code runs anywhere: in a utility
// container or as a process of a running Environment. With a version, only
// that version counts.
func (m *Manager) claudeCodeRuns(ctx context.Context, version string) (bool, error) {
	rows, err := m.st.Environments(ctx)
	if err != nil {
		return false, err
	}
	if used, err := m.utilityUses(ctx, version); used || err != nil {
		return used, err
	}
	dir := claudecode.MountDir + "/"
	if version != "" {
		dir += version + "/"
	}
	which := ""
	if version != "" {
		which = " " + version
	}
	for _, e := range rows {
		if m.observe(ctx, &e).Phase != PhaseRunning {
			continue
		}
		unknown := func(why any) (bool, error) {
			return false, fmt.Errorf("%w: cannot tell whether environment %q still runs Claude Code%s: %v", api.ErrConflict, e.Name, which, why)
		}
		one, cancel := context.WithTimeout(ctx, 15*time.Second)
		res, err := m.hp.Exec(one, m.socket(e.ID), helper.ExecRequest{Argv: []string{"/bin/sh", "-c", listPrograms}, TimeoutSeconds: 10})
		cancel()
		switch {
		case err != nil:
			return unknown(helperError(e.Name, err))
		case res.ExitCode != 0 || res.TimedOut || res.StdoutTruncated:
			return unknown("its processes could not be listed")
		}
		for _, line := range strings.Split(string(res.Stdout), "\n") {
			if strings.HasPrefix(line, dir) {
				return true, nil
			}
		}
	}
	return false, nil
}
