package environment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/claudecode"
	"github.com/cfsghost/habitat/internal/claudecode/shared"
	"github.com/cfsghost/habitat/internal/runtime"
	"github.com/cfsghost/habitat/internal/store"
)

// LabelShares lists, on an Environment's container, a mark for every host
// folder mounted into it, separated by commas. It is how Habitat tells
// whether a share is in the running container: mounts are made with the
// container and never change after.
const LabelShares = "io.habitat.shares"

// shareMark is what LabelShares holds for one share. It changes when
// anything about the mount does.
func shareMark(s store.Share) string {
	mode := "rw"
	if s.ReadOnly {
		mode = "ro"
	}
	sum := sha256.Sum256([]byte(s.HostPath + "\x00" + s.Target + "\x00" + mode))
	return hex.EncodeToString(sum[:8])
}

// checkPath is what a host path and a path in the Environment both have to
// be: absolute, written the short way, and plain text.
func checkPath(p string, max int) error {
	switch {
	case p == "":
		return errors.New("it is empty")
	case len(p) > max:
		return fmt.Errorf("it is longer than %d bytes", max)
	case !utf8.ValidString(p) || strings.ContainsFunc(p, unicode.IsControl):
		return errors.New("it has characters that are not text")
	case !strings.HasPrefix(p, "/"):
		return errors.New("it must be an absolute path, starting with /")
	case path.Clean(p) != p:
		return fmt.Errorf("write it as %s", path.Clean(p))
	}
	return nil
}

// within reports whether p is dir or lies inside it.
func within(p, dir string) bool {
	return p == dir || dir == "/" || strings.HasPrefix(p, dir+"/")
}

// Host folders that hold the Docker engine's socket or its data. With one
// of them an Environment could control Docker, which is the same as owning
// the host (design 11.2). Habitat cannot see the host, so this goes by the
// usual places; the host CLI also checks the socket it really uses.
var (
	hostNever      = []string{"/", "/var", "/run", "/var/run", "/var/lib", "/run/user"}
	hostNeverBelow = []string{"/var/lib/docker", "/var/run/docker.sock", "/run/docker.sock"}
)

// CheckHostPath refuses a host path that cannot be a share.
func CheckHostPath(p string) error {
	if err := checkPath(p, 4096); err != nil {
		return fmt.Errorf("the host folder %q cannot be used: %v", p, err)
	}
	refuse := func() error {
		return fmt.Errorf("the host folder %s cannot be shared: it holds, or is, what controls Docker on the host. Share a folder of your own instead", p)
	}
	for _, d := range hostNever {
		if p == d {
			return refuse()
		}
	}
	for _, d := range hostNeverBelow {
		if within(p, d) {
			return refuse()
		}
	}
	// The socket of a Docker that runs without root: /run/user/<uid>/.
	if path.Dir(p) == "/run/user" || path.Base(p) == "docker.sock" {
		return refuse()
	}
	return nil
}

// Top-level directories of the image that a share may not cover: the
// container would not start, or not as the same system.
var targetNever = []string{"/bin", "/boot", "/dev", "/etc", "/lib", "/lib32", "/lib64", "/libx32", "/proc", "/run", "/sbin", "/sys", "/usr"}

// checkTarget refuses a path in the Environment that a share cannot be
// mounted at. workspace is the Environment's workspace path; others are its
// shares so far.
func checkTarget(target, workspace string, others []store.Share) error {
	if err := checkPath(target, 1024); err != nil {
		return fmt.Errorf("the path %q in the environment cannot be used: %v", target, err)
	}
	// What Habitat itself mounts. A share inside the home directory would
	// also be a mount below a directory the agent can change (design 5.6).
	own := []struct{ dir, what string }{
		{workspace, "the environment's workspace (to use a host folder as the workspace, share it with --workspace)"},
		{HomeDir, "the home directory"},
		{ToolsDir, "the tools directory"},
		{RunDir, "Habitat's own directory"},
		{HelperDir, "Habitat's own directory"},
		{claudecode.MountDir, "where Claude Code is installed"},
		{shared.MountDir, "Claude Code's configuration directory"},
	}
	for _, o := range own {
		switch {
		case target == o.dir:
			return fmt.Errorf("%s is %s: choose another path, for example %s", target, o.what, path.Join(WorkspaceRoot, path.Base(target)+"-shared"))
		case within(target, o.dir):
			return fmt.Errorf("%s is inside %s, where a share cannot be placed: choose another path, for example %s", target, o.what, path.Join(WorkspaceRoot, path.Base(target)))
		case within(o.dir, target):
			return fmt.Errorf("%s would cover %s: choose a path that nothing else is in, for example %s", target, o.what, path.Join(WorkspaceRoot, "shared"))
		}
	}
	for _, d := range targetNever {
		if within(target, d) {
			return fmt.Errorf("%s is part of the system in the container: choose another path, for example %s", target, path.Join(WorkspaceRoot, path.Base(target)))
		}
	}
	for _, o := range others {
		if o.Workspace {
			continue // the workspace is checked above
		}
		switch {
		case target == o.Target:
			return fmt.Errorf("%w: %s is already shared there: %s", api.ErrConflict, o.HostPath, target)
		case within(target, o.Target) || within(o.Target, target):
			return fmt.Errorf("%w: %s and the share at %s would lie inside one another", api.ErrConflict, target, o.Target)
		}
	}
	return nil
}

// Shares lists the host folders opened to an Environment.
func (m *Manager) Shares(ctx context.Context, name string) (api.Shares, error) {
	e, err := m.byName(ctx, name)
	if err != nil {
		return api.Shares{}, err
	}
	return m.shares(ctx, &e)
}

func (m *Manager) shares(ctx context.Context, e *store.Environment) (api.Shares, error) {
	rows, err := m.st.Shares(ctx, e.ID)
	if err != nil {
		return api.Shares{}, err
	}
	mounted, known := m.mountedShares(ctx, e)
	out := api.Shares{Shares: make([]api.Share, 0, len(rows)), Unknown: !known}
	for _, r := range rows {
		mark := shareMark(m.placed(e, r))
		v := m.shareView(e, r, mounted[mark])
		v.Unknown = !known
		out.Shares = append(out.Shares, v)
		delete(mounted, mark)
	}
	out.Removed = len(mounted)
	return out, nil
}

// mountedShares asks Docker which shares the Environment's running
// containers were made with. It goes by what Docker says and not by the
// recorded phase, which can be behind. known is false when Docker did not
// answer: "not mounted" must never be concluded from that, since a share
// that was taken back may still be open to the agent.
func (m *Manager) mountedShares(ctx context.Context, e *store.Environment) (mounted map[string]bool, known bool) {
	mounted = map[string]bool{}
	cs, err := m.rt.ContainersByLabel(ctx, map[string]string{LabelRole: RoleEnvironment, LabelEnvID: e.ID})
	if err != nil {
		m.log.Warn("cannot ask which shares are mounted", "environment", e.Name, "error", err)
		return mounted, false
	}
	for _, c := range cs {
		st, err := m.rt.ContainerState(ctx, c.ID)
		if errors.Is(err, runtime.ErrNotFound) {
			continue
		}
		if err != nil {
			m.log.Warn("cannot ask which shares are mounted", "environment", e.Name, "error", err)
			return mounted, false
		}
		if !st.Running {
			continue
		}
		for _, mark := range strings.Split(c.Labels[LabelShares], ",") {
			if mark != "" {
				mounted[mark] = true
			}
		}
	}
	return mounted, true
}

// placed returns the share with the path it is mounted at now: the
// workspace share follows the Environment's name.
func (m *Manager) placed(e *store.Environment, s store.Share) store.Share {
	if s.Workspace {
		s.Target = path.Join(WorkspaceRoot, e.Name)
	}
	return s
}

func (m *Manager) shareView(e *store.Environment, s store.Share, mounted bool) api.Share {
	s = m.placed(e, s)
	return api.Share{HostPath: s.HostPath, Target: s.Target, ReadOnly: s.ReadOnly, Workspace: s.Workspace, Mounted: mounted}
}

// ShareAdd opens a host folder to an Environment. Nothing changes in a
// running container: the share is mounted the next time one is made.
func (m *Manager) ShareAdd(ctx context.Context, name string, req api.AddShare) (api.Share, error) {
	var out api.Share
	_, err := m.operate(ctx, name, func(ctx context.Context, e *store.Environment) error {
		if e.Phase == PhaseDeleting {
			return fmt.Errorf("%w: environment %q is being deleted", api.ErrConflict, e.Name)
		}
		if err := CheckHostPath(req.HostPath); err != nil {
			return fmt.Errorf("%w: %v", api.ErrInvalid, err)
		}
		rows, err := m.st.Shares(ctx, e.ID)
		if err != nil {
			return err
		}
		workspace := path.Join(WorkspaceRoot, e.Name)
		s := store.Share{EnvironmentID: e.ID, HostPath: req.HostPath, Workspace: req.Workspace}
		switch {
		case req.Write && req.ReadOnly:
			return fmt.Errorf("%w: a share is read-only or it can be written to, not both", api.ErrInvalid)
		case req.Workspace:
			if req.Target != "" {
				return fmt.Errorf("%w: a folder shared as the workspace is always at %s: leave the path out", api.ErrInvalid, workspace)
			}
			for _, r := range rows {
				if r.Workspace {
					return fmt.Errorf("%w: environment %q already uses %s as its workspace. Remove that first: habitat share remove %s --workspace", api.ErrConflict, e.Name, r.HostPath, e.Name)
				}
			}
			s.Target, s.ReadOnly = workspace, req.ReadOnly
		default:
			s.Target, s.ReadOnly = req.Target, !req.Write
			if s.Target == "" {
				s.Target = path.Join(WorkspaceRoot, path.Base(req.HostPath))
			}
			if err := checkTarget(s.Target, workspace, rows); err != nil {
				if errors.Is(err, api.ErrConflict) {
					return err
				}
				return fmt.Errorf("%w: %v", api.ErrInvalid, err)
			}
		}
		if err := m.st.InsertShare(ctx, &s); errors.Is(err, store.ErrShareExists) {
			return fmt.Errorf("%w: environment %q already has a share at %s", api.ErrConflict, e.Name, s.Target)
		} else if err != nil {
			return err
		}
		m.log.Info("share added", "environment", e.Name, "target", s.Target, "readOnly", s.ReadOnly, "workspace", s.Workspace)
		all, err := m.shares(ctx, e)
		if err != nil {
			return err
		}
		for _, v := range all.Shares {
			if v.Target == m.placed(e, s).Target {
				out = v
			}
		}
		return nil
	})
	return out, err
}

// ShareRemove takes back the share at a path in the Environment. A running
// container keeps the folder mounted until it is replaced; the answer says
// whether that is so.
func (m *Manager) ShareRemove(ctx context.Context, name, target string) (api.Share, error) {
	var out api.Share
	_, err := m.operate(ctx, name, func(ctx context.Context, e *store.Environment) error {
		all, err := m.shares(ctx, e)
		if err != nil {
			return err
		}
		rows, err := m.st.Shares(ctx, e.ID)
		if err != nil {
			return err
		}
		for i, r := range rows {
			if m.placed(e, r).Target != target {
				continue
			}
			if _, err := m.st.DeleteShare(ctx, e.ID, r.Target); err != nil {
				return err
			}
			out = all.Shares[i]
			m.log.Info("share removed", "environment", e.Name, "target", target)
			return nil
		}
		return fmt.Errorf("%w: environment %q has no share at %q. Its shares: habitat share list %s", api.ErrNotFound, e.Name, target, e.Name)
	})
	return out, err
}

// shareMounts returns what a new container mounts for the Environment's
// shares: the mounts other than the workspace, the folder that takes the
// workspace's place if there is one, and the label that records them.
func (m *Manager) shareMounts(ctx context.Context, e *store.Environment) (mounts []runtime.Mount, workspace *runtime.Mount, label string, err error) {
	rows, err := m.st.Shares(ctx, e.ID)
	if err != nil {
		return nil, nil, "", err
	}
	own := path.Join(WorkspaceRoot, e.Name)
	var marks []string
	var seen []store.Share
	for _, r := range rows {
		r = m.placed(e, r)
		// Checked again: the rules may be newer than the record.
		err := CheckHostPath(r.HostPath)
		if err == nil && !r.Workspace {
			err = checkTarget(r.Target, own, seen)
		}
		if err != nil {
			return nil, nil, "", fmt.Errorf("the share at %s can no longer be used: %v. Remove it with: habitat share remove %s %s", r.Target, err, e.Name, r.Target)
		}
		mt := runtime.Mount{Host: r.HostPath, Target: r.Target, ReadOnly: r.ReadOnly}
		if r.Workspace {
			if workspace != nil {
				return nil, nil, "", errors.New("the environment has two folders shared as its workspace. Remove one with: habitat share remove " + e.Name + " --workspace")
			}
			workspace = &mt
		} else {
			mounts = append(mounts, mt)
			seen = append(seen, r)
		}
		marks = append(marks, shareMark(r))
	}
	return mounts, workspace, strings.Join(marks, ","), nil
}

// shareHint adds, to the reason a container could not be made, where to
// look when the reason is one of its shared folders.
func shareHint(name string, spec runtime.ContainerSpec, err error) error {
	shared := false
	for _, mt := range spec.Mounts {
		shared = shared || mt.Host != ""
	}
	low := strings.ToLower(err.Error())
	if !shared || !(strings.Contains(low, "mount") || strings.Contains(low, "bind")) {
		return err
	}
	return fmt.Errorf("%w. A folder shared from the host may be missing, or Docker may not be allowed to share it. The shares: habitat share list %s", err, name)
}
