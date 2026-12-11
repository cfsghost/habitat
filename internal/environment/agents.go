package environment

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/claudecode"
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
	// A container from before agents were mounted cannot see the program.
	if c, ok := m.runningContainer(ctx, e); ok && c.Labels[LabelAgents] == "" {
		return nil, nil, fmt.Errorf("%w: the container of environment %q was created by an older Habitat and cannot see Claude Code. Run: habitat env rebuild %s", api.ErrConflict, e.Name, e.Name)
	}
	argv = []string{claudecode.Path(version)}
	if a.PermissionMode != "" {
		argv = append(argv, "--permission-mode", a.PermissionMode)
	}
	if a.Model != "" {
		argv = append(argv, "--model", a.Model)
	}
	argv = append(append(argv, a.Args...), req.Argv...)
	// The program is on a read-only mount and its version is Habitat's to
	// choose (design 5.5), so it must not try to replace itself.
	return argv, map[string]string{"DISABLE_UPDATES": "1", "DISABLE_AUTOUPDATER": "1"}, nil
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
// that name none. Sessions that already run keep the version they have.
func (m *Manager) AgentSetDefault(_ context.Context, agent, version string) (api.AgentVersion, error) {
	var none api.AgentVersion
	cc, err := m.claudeCode(agent)
	if err != nil {
		return none, err
	}
	if err := cc.SetDefault(version); err != nil {
		return none, err
	}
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
	rows, err := m.st.Environments(ctx)
	if err != nil {
		return false, err
	}
	dir := claudecode.MountDir + "/" + version + "/"
	for _, e := range rows {
		if m.observe(ctx, &e).Phase != PhaseRunning {
			continue
		}
		unknown := func(why any) (bool, error) {
			return false, fmt.Errorf("%w: cannot tell whether environment %q still runs Claude Code %s: %v", api.ErrConflict, e.Name, version, why)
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
