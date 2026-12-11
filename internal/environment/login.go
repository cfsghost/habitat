package environment

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sync"
	"time"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/claudecode"
	"github.com/cfsghost/habitat/internal/claudecode/shared"
	"github.com/cfsghost/habitat/internal/helper"
	"github.com/cfsghost/habitat/internal/runtime"
	"github.com/cfsghost/habitat/internal/stream"
)

// The login is Claude Code's own (design 6.2). The user signs in with Claude
// Code's login command, Claude Code keeps the result in its configuration
// directory, and every Environment mounts that directory. Habitat starts the
// command and asks Claude Code how things stand; it does not open what the
// login left behind, and it does not talk to Anthropic.
//
// Claude Code never runs in Habitat's own container, which holds the Docker
// socket. Its login commands run in a utility container: the base image, the
// helper as its main process, and nothing mounted but the helper, the agent
// programs and the configuration directory. No Environment's workspace or
// HOME is there. It lives for one command and is then removed.

const utilityDir = "utility"

// SessionLogin is the kind of the session a login runs in.
const SessionLogin = "login"

type utility struct {
	m      *Manager
	id     string
	socket string
	// claude is the program, as the container sees it.
	claude    string
	container string
	once      sync.Once
}

// startUtility starts a utility container and waits for its helper.
func (m *Manager) startUtility(ctx context.Context, agent string) (*utility, error) {
	cc, err := m.claudeCode(agent)
	if err != nil {
		return nil, err
	}
	self, err := m.selfInfo(ctx)
	if err != nil {
		return nil, err
	}
	labels, err := m.rt.ImageLabels(ctx, m.cfg.BaseImage)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil, fmt.Errorf("image %q is not present on this host. Habitat does not pull images yet: build or pull it first", m.cfg.BaseImage)
	}
	if err != nil {
		return nil, err
	}
	if labels[LabelRole] != RoleBase {
		return nil, fmt.Errorf("image %q is not the Habitat base image", m.cfg.BaseImage)
	}
	if !helper.Installed(m.cfg.DataRoot, m.cfg.HelperBuild) {
		return nil, errors.New("the helper program is missing from the data volume. Restart Habitat to install it again")
	}
	if err := shared.Prepare(m.cfg.DataRoot, m.cfg.UID, m.cfg.GID); err != nil {
		return nil, fmt.Errorf("prepare Claude Code's configuration directory: %w", err)
	}
	if err := m.rt.EnsureNetwork(ctx, self.Name, map[string]string{LabelInstance: self.Name}); err != nil {
		return nil, err
	}
	id, err := newID()
	if err != nil {
		return nil, err
	}
	// One that could not be removed earlier may be removable now.
	m.cleanUtilities(ctx)
	u := &utility{m: m, id: id}
	m.utilMu.Lock()
	if m.utilities == nil {
		m.utilities = map[string]bool{}
	}
	m.utilities[id] = true
	m.utilMu.Unlock()
	ok := false
	defer func() {
		if !ok {
			u.close()
		}
	}()

	// The run directory, as for an Environment: in a directory only Habitat
	// can write, and handed to the user the helper runs as.
	run := filepath.Join(m.cfg.DataRoot, utilityDir, id, "run")
	if err := os.MkdirAll(run, 0o700); err != nil {
		return nil, err
	}
	if err := os.Lchown(run, m.cfg.UID, m.cfg.GID); err != nil {
		return nil, err
	}
	u.socket = filepath.Join(run, helper.SocketName)

	// The version stays installed from here on: a removal looks for it on
	// the container's label.
	m.agents.RLock()
	version, err := cc.Default()
	if err == nil && version == "" {
		err = fmt.Errorf("%w: no version of Claude Code is installed. Install one with: habitat agent install", api.ErrConflict)
	}
	if err == nil {
		_, err = cc.Installed(version)
	}
	if err != nil {
		m.agents.RUnlock()
		return nil, err
	}
	u.claude = claudecode.Path(version)
	// Once created it is found by whoever is about to change Claude Code's
	// state file; it is not created while they are at it.
	m.trustMu.Lock()
	u.container, err = m.rt.CreateContainer(ctx, runtime.ContainerSpec{
		Name:       self.Name + "-utility-" + id,
		Hostname:   "habitat",
		Image:      m.cfg.BaseImage,
		Entrypoint: []string{path.Join(HelperDir, helper.BinaryName), "serve", "--socket", path.Join(RunDir, helper.SocketName)},
		User:       fmt.Sprintf("%d:%d", m.cfg.UID, m.cfg.GID),
		Init:       true,
		WorkingDir: HomeDir,
		Env:        shared.Env(),
		Labels: map[string]string{
			LabelRole:         RoleUtility,
			LabelInstance:     self.Name,
			LabelUtility:      id,
			LabelHelper:       m.cfg.HelperBuild,
			LabelAgentVersion: version,
		},
		Mounts: []runtime.Mount{
			{Volume: self.DataVolume, Subpath: path.Join(utilityDir, id, "run"), Target: RunDir, NoCopy: true},
			{Volume: self.DataVolume, Subpath: path.Join(helper.StoreDir, m.cfg.HelperBuild), Target: HelperDir, ReadOnly: true, NoCopy: true},
			{Volume: self.DataVolume, Subpath: claudecode.StoreDir, Target: claudecode.MountDir, ReadOnly: true, NoCopy: true},
			{Volume: self.DataVolume, Subpath: shared.StoreDir, Target: shared.MountDir, NoCopy: true},
		},
		Network: self.Name,
	})
	m.trustMu.Unlock()
	m.agents.RUnlock()
	if err != nil {
		return nil, err
	}
	if err := m.rt.StartContainer(ctx, u.container); err != nil {
		return nil, err
	}
	if err := m.waitForHelper(ctx, u.socket, u.container); err != nil {
		return nil, err
	}
	ok = true
	return u, nil
}

// close removes the container and its directory. It does not depend on the
// request that started the container still being there.
//
// If the container cannot be removed, for example because Docker does not
// answer, its directory stays, since it is still mounted, and the container
// is no longer counted as one in use: it is then a leftover, which
// cleanUtilities removes when it is next called.
func (u *utility) close() {
	u.once.Do(func() {
		m := u.m
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		m.utilMu.Lock()
		defer m.utilMu.Unlock()
		delete(m.utilities, u.id)
		if u.container != "" {
			if err := m.rt.RemoveContainer(ctx, u.container, 2*time.Second); err != nil && !errors.Is(err, runtime.ErrNotFound) {
				m.log.Error("remove utility container; it will be tried again", "container", u.container, "error", err)
				return
			}
		}
		if err := os.RemoveAll(filepath.Join(m.cfg.DataRoot, utilityDir, u.id)); err != nil {
			m.log.Error("remove utility directory", "error", err)
		}
	})
}

// cleanUtilities removes utility containers and directories that are not in
// use: those a Habitat which stopped at the wrong moment left behind, and
// those that could not be removed when their command ended. It runs when
// Habitat starts, before a utility container is started, and before a version
// is said to be in use by one.
func (m *Manager) cleanUtilities(ctx context.Context) {
	m.utilMu.Lock()
	defer m.utilMu.Unlock()
	self, err := m.selfInfo(ctx)
	if err != nil {
		m.log.Error("remove old utility containers", "error", err)
		return
	}
	cs, err := m.rt.ContainersByLabel(ctx, map[string]string{LabelRole: RoleUtility, LabelInstance: self.Name})
	if err != nil {
		m.log.Error("remove old utility containers", "error", err)
		return
	}
	for _, c := range cs {
		if m.utilities[c.Labels[LabelUtility]] {
			continue
		}
		if err := m.rt.RemoveContainer(ctx, c.ID, 2*time.Second); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			// Its directory stays as well: it is still mounted.
			m.log.Error("remove old utility container", "container", c.Name, "error", err)
			return
		}
	}
	root := filepath.Join(m.cfg.DataRoot, utilityDir)
	entries, _ := os.ReadDir(root)
	for _, en := range entries {
		if !m.utilities[en.Name()] {
			os.RemoveAll(filepath.Join(root, en.Name()))
		}
	}
}

// utilityUses reports whether a utility container runs a version, or any
// version when none is named.
func (m *Manager) utilityUses(ctx context.Context, version string) (bool, error) {
	m.cleanUtilities(ctx)
	self, err := m.selfInfo(ctx)
	if err != nil {
		return false, err
	}
	want := map[string]string{LabelRole: RoleUtility, LabelInstance: self.Name}
	if version != "" {
		want[LabelAgentVersion] = version
	}
	cs, err := m.rt.ContainersByLabel(ctx, want)
	if err != nil {
		return false, fmt.Errorf("%w: cannot tell whether Claude Code is being used for a login: %v", api.ErrConflict, err)
	}
	if len(cs) > 0 {
		return true, fmt.Errorf("%w: Claude Code is being used for a login right now", api.ErrConflict)
	}
	return false, nil
}

// AgentLoginStatus asks Claude Code whether there is a login and until when
// it lasts. Nothing is kept: whoever wants to know asks again.
func (m *Manager) AgentLoginStatus(ctx context.Context, agent string) (api.Login, error) {
	var none api.Login
	u, err := m.startUtility(ctx, agent)
	if err != nil {
		return none, err
	}
	defer u.close()
	res, err := m.hp.Exec(ctx, u.socket, helper.ExecRequest{Argv: []string{u.claude, "auth", "status"}, TimeoutSeconds: 30})
	if err != nil {
		return none, utilityError(err)
	}
	// Claude Code exits with 1 when nobody is signed in; what it printed
	// says so too, and that is what is read.
	if res.TimedOut || res.StdoutTruncated || res.Signal != "" {
		return none, errors.New("Claude Code did not report the state of the login")
	}
	st, err := shared.ParseStatus(res.Stdout)
	if err != nil {
		return none, fmt.Errorf("%v: %s", err, printable(string(res.Stderr), 300))
	}
	out := api.Login{Agent: agent, LoggedIn: st.LoggedIn, Method: st.Method, Subscription: st.Subscription}
	if !st.ExpiresAt.IsZero() {
		out.ExpiresAt = st.ExpiresAt.Format(time.RFC3339)
	}
	return out, nil
}

// AgentLogout ends the login with Claude Code's own command. Sessions in
// every Environment lose it.
func (m *Manager) AgentLogout(ctx context.Context, agent string) error {
	u, err := m.startUtility(ctx, agent)
	if err != nil {
		return err
	}
	defer u.close()
	res, err := m.hp.Exec(ctx, u.socket, helper.ExecRequest{Argv: []string{u.claude, "auth", "logout"}, TimeoutSeconds: 60})
	if err != nil {
		return utilityError(err)
	}
	if res.ExitCode != 0 || res.TimedOut || res.Signal != "" {
		return fmt.Errorf("Claude Code could not end the login: %s", printable(string(res.Stderr), 300))
	}
	return nil
}

// AgentLogin starts Claude Code's login command on a terminal and connects
// to it. ctx bounds only the starting. The command and its container are
// gone as soon as the returned connection is closed, whether or not the
// login was finished. What arrives on the connection is terminal output for
// the user: Claude Code shows an address to open in a browser and asks for
// the code the browser then shows.
func (m *Manager) AgentLogin(ctx context.Context, agent string, req api.LoginRequest) (stream.Conn, error) {
	if !termType.MatchString(req.Term) {
		req.Term = ""
	}
	if !m.login.TryLock() {
		return nil, fmt.Errorf("%w: a login is already in progress", api.ErrConflict)
	}
	u, err := m.startUtility(ctx, agent)
	if err != nil {
		m.login.Unlock()
		return nil, err
	}
	end := func() {
		u.close()
		m.login.Unlock()
	}
	s, err := m.hp.StartSession(ctx, u.socket, helper.SessionRequest{
		Kind: SessionLogin, Argv: []string{u.claude, "auth", "login"},
		Term: req.Term, Rows: req.Rows, Cols: req.Cols,
	})
	if err == nil && !sessionID.MatchString(s.ID) {
		err = errors.New("the helper gave an answer that cannot be used")
	}
	if err != nil {
		end()
		return nil, utilityError(err)
	}
	conn, err := m.hp.Attach(ctx, u.socket, s.ID)
	if err != nil {
		end()
		return nil, utilityError(err)
	}
	return &loginConn{Conn: conn, end: end}, nil
}

func utilityError(err error) error {
	return fmt.Errorf("the container that runs Claude Code's login commands failed: %w", err)
}

type loginConn struct {
	stream.Conn
	once sync.Once
	end  func()
}

func (c *loginConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.end)
	return err
}
