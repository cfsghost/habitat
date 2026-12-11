package environment

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sync"
	"time"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/runtime"
	"github.com/cfsghost/habitat/internal/store"
)

// Labels on every container Habitat creates for an Environment.
const (
	LabelRole     = "io.habitat.role"
	LabelInstance = "io.habitat.instance"
	LabelEnvID    = "io.habitat.environment.id"
	LabelEnvName  = "io.habitat.environment.name"

	RoleEnvironment = "environment"
	RoleBase        = "base"
)

// Fixed paths inside an Environment container.
const (
	WorkspaceRoot = "/workspace"
	HomeDir       = "/home/dev"
	ToolsDir      = "/opt/tools"
)

// Runtime is what the Environment Manager needs from the container runtime.
type Runtime interface {
	EnsureNetwork(ctx context.Context, name string, labels map[string]string) error
	HostCPUs(ctx context.Context) (int, error)
	ImageLabels(ctx context.Context, ref string) (map[string]string, error)
	CreateContainer(ctx context.Context, spec runtime.ContainerSpec) (string, error)
	StartContainer(ctx context.Context, id string) error
	RemoveContainer(ctx context.Context, id string, timeout time.Duration) error
	ContainerState(ctx context.Context, id string) (runtime.ContainerState, error)
	ContainersByLabel(ctx context.Context, labels map[string]string) ([]runtime.Container, error)
}

// Config is the Manager's configuration.
type Config struct {
	// DataRoot is where the Habitat data volume is mounted in this process.
	DataRoot string
	// BaseImage is used when a manifest names no image.
	BaseImage string
	// UID and GID own each Environment's workspace, HOME and tools directories.
	// They are the standard user of the base image.
	UID, GID int
	// Self reports the name of Habitat's own container and of its data volume.
	// It is asked when a container is first needed, not at startup, because
	// Docker may not be reachable yet.
	Self func(ctx context.Context) (runtime.Self, error)
}

// operationTimeout bounds one lifecycle operation. Operations are detached
// from the request that started them, so a client that gives up does not leave
// an Environment half way through a change.
const operationTimeout = 3 * time.Minute

// Manager creates, starts, stops and deletes Environments.
type Manager struct {
	cfg Config
	st  *store.Store
	rt  Runtime
	log *slog.Logger

	mu    sync.Mutex
	locks map[string]*sync.Mutex // one per Environment ID
	self  *runtime.Self
}

// NewManager returns a Manager.
func NewManager(cfg Config, st *store.Store, rt Runtime, log *slog.Logger) *Manager {
	return &Manager{cfg: cfg, st: st, rt: rt, log: log, locks: map[string]*sync.Mutex{}}
}

// --- public operations -------------------------------------------------

// Create registers a new Environment from manifest text, creates its
// directories and starts it. A failure to start is recorded on the returned
// Environment (phase Failed, LastError) and is not returned as an error: the
// Environment exists and can be started again once the cause is fixed.
func (m *Manager) Create(ctx context.Context, manifest []byte) (api.Environment, error) {
	ctx, cancel := detach(ctx)
	defer cancel()
	mf, err := ParseManifest(manifest)
	if err != nil {
		return api.Environment{}, err
	}
	id, err := newID()
	if err != nil {
		return api.Environment{}, err
	}
	e := &store.Environment{ID: id, Name: mf.Name, DesiredState: DesiredRunning, Phase: PhasePending}

	unlock := m.lock(id)
	defer unlock()
	if err := m.st.InsertEnvironment(ctx, e); err != nil {
		if errors.Is(err, store.ErrNameTaken) {
			return api.Environment{}, fmt.Errorf("%w: an environment named %q already exists", api.ErrConflict, mf.Name)
		}
		return api.Environment{}, err
	}
	if err := m.createDirs(id, manifest); err != nil {
		os.RemoveAll(m.dir(id))
		m.st.DeleteEnvironment(ctx, id)
		return api.Environment{}, fmt.Errorf("create environment directories: %w", err)
	}
	m.log.Info("environment created", "id", id, "name", mf.Name)
	if err := m.provision(ctx, e); err != nil {
		return api.Environment{}, err
	}
	return m.view(e), nil
}

// List returns every Environment, with its phase checked against the runtime.
func (m *Manager) List(ctx context.Context) ([]api.Environment, error) {
	rows, err := m.st.Environments(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]api.Environment, 0, len(rows))
	for i := range rows {
		out = append(out, m.view(m.observe(ctx, &rows[i])))
	}
	return out, nil
}

// Get returns one Environment by name.
func (m *Manager) Get(ctx context.Context, name string) (api.Environment, error) {
	e, err := m.byName(ctx, name)
	if err != nil {
		return api.Environment{}, err
	}
	return m.view(m.observe(ctx, &e)), nil
}

// Start sets the desired state to running. If the container is already
// running it is left alone; otherwise a new one is created.
func (m *Manager) Start(ctx context.Context, name string) (api.Environment, error) {
	return m.operate(ctx, name, func(ctx context.Context, e *store.Environment) error {
		if err := m.usable(ctx, e); err != nil {
			return err
		}
		if err := m.save(ctx, e, func(e *store.Environment) { e.DesiredState = DesiredRunning }); err != nil {
			return err
		}
		if e.Phase == PhaseRunning && m.running(ctx, e) {
			return nil
		}
		return m.provision(ctx, e)
	})
}

// Rebuild replaces the container with a new one made from the manifest.
// Sessions in the old container end. Workspace, HOME and tools are kept.
// If the manifest or its image cannot be used, a container that is running is
// left as it is and the reason is returned.
func (m *Manager) Rebuild(ctx context.Context, name string) (api.Environment, error) {
	return m.operate(ctx, name, func(ctx context.Context, e *store.Environment) error {
		if err := m.usable(ctx, e); err != nil {
			return err
		}
		if err := m.save(ctx, e, func(e *store.Environment) { e.DesiredState = DesiredRunning }); err != nil {
			return err
		}
		return m.provision(ctx, e)
	})
}

// Stop sets the desired state to stopped and removes the container.
func (m *Manager) Stop(ctx context.Context, name string) (api.Environment, error) {
	return m.operate(ctx, name, func(ctx context.Context, e *store.Environment) error {
		if err := m.usable(ctx, e); err != nil {
			return err
		}
		return m.stop(ctx, e)
	})
}

// stop records that the user wants the Environment stopped before touching
// the container. If Habitat goes away in between, Reconcile sees the recorded
// intent and finishes the stop instead of bringing the container back.
func (m *Manager) stop(ctx context.Context, e *store.Environment) error {
	if err := m.save(ctx, e, func(e *store.Environment) { e.DesiredState = DesiredStopped }); err != nil {
		return err
	}
	if err := m.removeContainers(ctx, e); err != nil {
		return err
	}
	return m.save(ctx, e, func(e *store.Environment) {
		e.ContainerID = ""
		// Pending, Stopped and Failed have no arrow to Stopped in the
		// lifecycle; they keep their phase.
		if e.Phase == PhaseRunning {
			e.Phase, e.LastError = PhaseStopped, ""
		}
	})
}

// Delete removes the Environment's container, its record and all of its data.
func (m *Manager) Delete(ctx context.Context, name string) error {
	_, err := m.operate(ctx, name, func(ctx context.Context, e *store.Environment) error {
		if err := m.settle(ctx, e); err != nil {
			return err
		}
		return m.delete(ctx, e)
	})
	return err
}

// Reconcile brings every Environment in line with its desired state. It runs
// when Habitat starts. A container that is already running is kept, so that
// restarting Habitat does not end the sessions inside it.
func (m *Manager) Reconcile(ctx context.Context) {
	rows, err := m.st.Environments(ctx)
	if err != nil {
		m.log.Error("reconcile: list environments", "error", err)
		return
	}
	for _, row := range rows {
		_, err := m.operate(ctx, row.Name, func(ctx context.Context, e *store.Environment) error {
			switch {
			case e.Phase == PhaseDeleting:
				return m.delete(ctx, e)
			case e.DesiredState == DesiredRunning:
				if e.Phase == PhaseRunning && m.running(ctx, e) {
					return nil
				}
				// A container that was started but never recorded, because
				// Habitat stopped at that moment, is taken over as it is.
				if e.Phase == PhaseProvisioning {
					if id := m.runningContainer(ctx, e); id != "" {
						return m.save(ctx, e, func(e *store.Environment) {
							e.Phase, e.LastError, e.ContainerID = PhaseRunning, "", id
						})
					}
				}
				if err := m.settle(ctx, e); err != nil {
					return err
				}
				return m.provision(ctx, e)
			default:
				if err := m.settle(ctx, e); err != nil {
					return err
				}
				return m.stop(ctx, e)
			}
		})
		if err != nil {
			m.log.Error("reconcile", "environment", row.Name, "error", err)
		}
	}
}

// --- internals ---------------------------------------------------------

// operate runs fn on the named Environment while holding its lock, on a
// context detached from the caller's.
func (m *Manager) operate(ctx context.Context, name string, fn func(context.Context, *store.Environment) error) (api.Environment, error) {
	ctx, cancel := detach(ctx)
	defer cancel()
	found, err := m.byName(ctx, name)
	if err != nil {
		return api.Environment{}, err
	}
	unlock := m.lock(found.ID)
	defer unlock()
	// Read again under the lock: another operation may have changed or
	// deleted it while this one waited.
	e, err := m.st.Environment(ctx, found.ID)
	if errors.Is(err, store.ErrNoEnvironment) || (err == nil && e.Name != name) {
		return api.Environment{}, notFound(name)
	}
	if err != nil {
		return api.Environment{}, err
	}
	if err := fn(ctx, &e); err != nil {
		return api.Environment{}, err
	}
	return m.view(&e), nil
}

func (m *Manager) byName(ctx context.Context, name string) (store.Environment, error) {
	if err := ValidateName(name); err != nil {
		return store.Environment{}, err
	}
	e, err := m.st.EnvironmentByName(ctx, name)
	if errors.Is(err, store.ErrNoEnvironment) {
		return e, notFound(name)
	}
	return e, err
}

func notFound(name string) error {
	return fmt.Errorf("%w: no environment named %q", api.ErrNotFound, name)
}

// usable prepares an Environment for a start, stop or rebuild, and refuses one
// whose deletion has begun: its data may already be partly removed.
func (m *Manager) usable(ctx context.Context, e *store.Environment) error {
	if e.Phase == PhaseDeleting {
		return fmt.Errorf("%w: environment %q is being deleted. Run the delete again to finish it", api.ErrConflict, e.Name)
	}
	return m.settle(ctx, e)
}

// settle resolves a Provisioning phase left behind by an operation that never
// finished (for example because Habitat was stopped). It is called with the
// Environment's lock held, so no provisioning can be in progress.
func (m *Manager) settle(ctx context.Context, e *store.Environment) error {
	if e.Phase == PhaseProvisioning {
		return m.setPhase(ctx, e, PhaseFailed, "provisioning was interrupted")
	}
	return nil
}

// provision replaces the Environment's container with a new one made from the
// manifest. Everything that can be checked in advance is checked before the
// old container is touched.
//
// The outcome of creating the container is recorded in the Environment's
// phase (Running, or Failed with LastError) and is not an error. An error is
// returned when the state could not be saved, or when the checks failed while
// a container was running: that container is then left exactly as it was.
func (m *Manager) provision(ctx context.Context, e *store.Environment) error {
	spec, planErr := m.plan(ctx, e)
	if planErr != nil && e.Phase == PhaseRunning && m.running(ctx, e) {
		return fmt.Errorf("%w: the container was not replaced and is still running: %v", api.ErrInvalid, planErr)
	}
	// The lifecycle has no arrow from Running to Provisioning: the old
	// container is stopped first.
	if e.Phase == PhaseRunning {
		if err := m.removeContainers(ctx, e); err != nil {
			// Nothing is known to have changed, so nothing is recorded.
			return err
		}
		if err := m.save(ctx, e, func(e *store.Environment) {
			e.Phase, e.LastError, e.ContainerID = PhaseStopped, "", ""
		}); err != nil {
			return err
		}
	}
	if err := m.setPhase(ctx, e, PhaseProvisioning, ""); err != nil {
		return err
	}
	if planErr != nil {
		m.log.Error("provisioning failed", "environment", e.Name, "error", planErr)
		return m.setPhase(ctx, e, PhaseFailed, planErr.Error())
	}
	id, err := m.startContainer(ctx, e, spec)
	if err != nil {
		m.log.Error("provisioning failed", "environment", e.Name, "error", err)
		return m.save(ctx, e, func(e *store.Environment) {
			e.Phase, e.LastError, e.ContainerID = PhaseFailed, err.Error(), id
		})
	}
	// If this cannot be saved the caller gets the error, the record stays at
	// Provisioning, and Reconcile later takes the running container over.
	if err := m.save(ctx, e, func(e *store.Environment) {
		e.Phase, e.LastError, e.ContainerID = PhaseRunning, "", id
	}); err != nil {
		return err
	}
	m.log.Info("environment running", "name", e.Name, "container", id)
	return nil
}

// plan reads the manifest and checks everything a new container depends on,
// without changing any container. It returns the container to create.
func (m *Manager) plan(ctx context.Context, e *store.Environment) (runtime.ContainerSpec, error) {
	var none runtime.ContainerSpec
	mf, err := m.manifest(e)
	if err != nil {
		return none, err
	}
	memory, err := ParseMemory(mf.Resources.Memory)
	if err != nil {
		return none, err
	}
	// The runtime refuses a CPU limit above what the host has. Finding that
	// out here, and not when the new container is created, is what keeps a
	// running container from being removed for nothing.
	if _, err := runtime.NanoCPUs(mf.Resources.CPUs); err != nil {
		return none, fmt.Errorf("resources.cpus: %v", err)
	}
	if mf.Resources.CPUs > 0 {
		host, err := m.rt.HostCPUs(ctx)
		if err != nil {
			return none, err
		}
		if mf.Resources.CPUs > float64(host) {
			return none, fmt.Errorf("resources.cpus is %v, but the Docker host has only %d", mf.Resources.CPUs, host)
		}
	}
	self, err := m.selfInfo(ctx)
	if err != nil {
		return none, err
	}
	image := mf.Image
	if image == "" {
		image = m.cfg.BaseImage
	}
	labels, err := m.rt.ImageLabels(ctx, image)
	if errors.Is(err, runtime.ErrNotFound) {
		return none, fmt.Errorf("image %q is not present on this host. Habitat does not pull images yet: build or pull it first", image)
	}
	if err != nil {
		return none, err
	}
	if labels[LabelRole] != RoleBase {
		return none, fmt.Errorf("image %q is not built on the Habitat base image", image)
	}
	for _, d := range []string{"workspace", "home", "tools"} {
		if fi, err := os.Lstat(filepath.Join(m.dir(e.ID), d)); err != nil || !fi.IsDir() {
			return none, fmt.Errorf("the environment's %s directory is missing from the data volume", d)
		}
	}
	network := self.Name
	if err := m.rt.EnsureNetwork(ctx, network, map[string]string{LabelInstance: self.Name}); err != nil {
		return none, err
	}
	workspace := path.Join(WorkspaceRoot, e.Name)
	sub := func(name string) string { return path.Join("environments", e.ID, name) }
	return runtime.ContainerSpec{
		Name:     self.Name + "-env-" + e.Name,
		Hostname: e.Name,
		Image:    image,
		// A placeholder main process until the helper exists (milestone 1a.4).
		Command:    []string{"sleep", "infinity"},
		Init:       true,
		WorkingDir: workspace,
		Env:        map[string]string{"HABITAT_ENVIRONMENT": e.Name},
		Labels: map[string]string{
			LabelRole:     RoleEnvironment,
			LabelInstance: self.Name,
			LabelEnvID:    e.ID,
			LabelEnvName:  e.Name,
		},
		Mounts: []runtime.Mount{
			{Volume: self.DataVolume, Subpath: sub("workspace"), Target: workspace, NoCopy: true},
			// HOME is filled from the image the first time, which gives a new
			// Environment the image's shell startup files.
			{Volume: self.DataVolume, Subpath: sub("home"), Target: HomeDir},
			{Volume: self.DataVolume, Subpath: sub("tools"), Target: ToolsDir, NoCopy: true},
		},
		Network: network,
		CPUs:    mf.Resources.CPUs,
		Memory:  memory,
	}, nil
}

// startContainer removes whatever containers the Environment still has,
// creates the new one and starts it. The returned ID may be set even when an
// error is returned.
func (m *Manager) startContainer(ctx context.Context, e *store.Environment, spec runtime.ContainerSpec) (string, error) {
	if err := m.removeContainers(ctx, e); err != nil {
		return "", err
	}
	id, err := m.rt.CreateContainer(ctx, spec)
	if err != nil {
		return "", err
	}
	if err := m.rt.StartContainer(ctx, id); err != nil {
		return id, err
	}
	st, err := m.rt.ContainerState(ctx, id)
	if err != nil {
		return id, err
	}
	if !st.Running {
		return id, fmt.Errorf("container stopped right after starting: %s", describe(st))
	}
	return id, nil
}

// runningContainer returns the ID of the Environment's container if exactly
// one exists and it is running, and "" otherwise.
func (m *Manager) runningContainer(ctx context.Context, e *store.Environment) string {
	cs, err := m.rt.ContainersByLabel(ctx, map[string]string{LabelRole: RoleEnvironment, LabelEnvID: e.ID})
	if err != nil || len(cs) != 1 {
		return ""
	}
	if st, err := m.rt.ContainerState(ctx, cs[0].ID); err != nil || !st.Running {
		return ""
	}
	return cs[0].ID
}

// manifest reads the Environment's manifest from the data volume. The file is
// the only source for the Environment's content.
func (m *Manager) manifest(e *store.Environment) (*Manifest, error) {
	data, err := os.ReadFile(filepath.Join(m.dir(e.ID), "manifest.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	mf, err := ParseManifest(data)
	if err != nil {
		return nil, err
	}
	if mf.Name != e.Name {
		return nil, fmt.Errorf("manifest names the environment %q but it is registered as %q: renaming is not supported yet", mf.Name, e.Name)
	}
	return mf, nil
}

// removeContainers removes every container that belongs to the Environment,
// found by label, so that a container left by an interrupted operation is
// cleaned up as well.
func (m *Manager) removeContainers(ctx context.Context, e *store.Environment) error {
	cs, err := m.rt.ContainersByLabel(ctx, map[string]string{LabelRole: RoleEnvironment, LabelEnvID: e.ID})
	if err != nil {
		return err
	}
	for _, c := range cs {
		if err := m.rt.RemoveContainer(ctx, c.ID, runtime.DefaultStopTimeout); err != nil {
			return fmt.Errorf("container %s: %w", c.Name, err)
		}
	}
	return nil
}

func (m *Manager) delete(ctx context.Context, e *store.Environment) error {
	if err := m.setPhase(ctx, e, PhaseDeleting, ""); err != nil {
		return err
	}
	if err := m.removeContainers(ctx, e); err != nil {
		m.setPhase(ctx, e, PhaseDeleting, err.Error())
		return err
	}
	if err := os.RemoveAll(m.dir(e.ID)); err != nil {
		m.setPhase(ctx, e, PhaseDeleting, err.Error())
		return fmt.Errorf("remove environment data: %w", err)
	}
	if err := m.st.DeleteEnvironment(ctx, e.ID); err != nil {
		return err
	}
	m.log.Info("environment deleted", "id", e.ID, "name", e.Name)
	return nil
}

// running reports whether the Environment's recorded container is running.
// If the runtime cannot be asked, it reports true: not knowing is not a reason
// to replace a container.
func (m *Manager) running(ctx context.Context, e *store.Environment) bool {
	if e.ContainerID == "" {
		return false
	}
	st, err := m.rt.ContainerState(ctx, e.ContainerID)
	if errors.Is(err, runtime.ErrNotFound) {
		return false
	}
	return err != nil || st.Running
}

// observe checks a Running Environment against the runtime and records a
// failure if its container is gone or has exited. It does nothing if another
// operation holds the Environment.
func (m *Manager) observe(ctx context.Context, e *store.Environment) *store.Environment {
	if e.Phase != PhaseRunning {
		return e
	}
	l := m.lockFor(e.ID)
	if !l.TryLock() {
		return e
	}
	defer l.Unlock()
	cur, err := m.st.Environment(ctx, e.ID)
	if err != nil || cur.Phase != PhaseRunning {
		if err == nil {
			*e = cur
		}
		return e
	}
	*e = cur
	st, err := m.rt.ContainerState(ctx, e.ContainerID)
	switch {
	case errors.Is(err, runtime.ErrNotFound):
		m.setPhase(ctx, e, PhaseFailed, "the container no longer exists")
	case err != nil:
		// The runtime cannot be asked right now; report what is recorded.
	case !st.Running:
		m.setPhase(ctx, e, PhaseFailed, "the container is not running: "+describe(st))
	}
	return e
}

func describe(st runtime.ContainerState) string {
	s := fmt.Sprintf("%s, exit code %d", st.Status, st.ExitCode)
	if st.Error != "" {
		s += ": " + st.Error
	}
	return s
}

// setPhase moves the Environment to a phase and saves it, refusing a move the
// lifecycle does not allow.
func (m *Manager) setPhase(ctx context.Context, e *store.Environment, phase, lastError string) error {
	if !CanTransition(e.Phase, phase) {
		return fmt.Errorf("environment %q cannot go from %s to %s", e.Name, e.Phase, phase)
	}
	return m.save(ctx, e, func(e *store.Environment) { e.Phase, e.LastError = phase, lastError })
}

// save applies change to a copy of the Environment, writes the copy to the
// database, and only then updates e. After a failed write e still holds what
// is stored, so a state that was never saved is never reported.
func (m *Manager) save(ctx context.Context, e *store.Environment, change func(*store.Environment)) error {
	next := *e
	change(&next)
	if err := m.st.UpdateEnvironment(ctx, &next); err != nil {
		m.log.Error("save environment state", "environment", e.Name, "phase", next.Phase, "error", err)
		return fmt.Errorf("save the state of environment %q: %w", e.Name, err)
	}
	*e = next
	return nil
}

// createDirs makes the Environment's directories in the data volume. The
// Environment's own directory and its manifest belong to Habitat. Only the
// three directories mounted into the container belong to the container user,
// so nothing the agent can write decides what gets mounted (design 5.6).
func (m *Manager) createDirs(id string, manifest []byte) error {
	dir := m.dir(id)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	for _, d := range []string{"workspace", "home", "tools"} {
		p := filepath.Join(dir, d)
		if err := os.Mkdir(p, 0o755); err != nil {
			return err
		}
		if err := os.Chown(p, m.cfg.UID, m.cfg.GID); err != nil {
			return err
		}
	}
	for _, d := range []string{"run", "volumes"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, "manifest.yaml"), manifest, 0o644)
}

func (m *Manager) dir(id string) string {
	return filepath.Join(m.cfg.DataRoot, "environments", id)
}

func (m *Manager) selfInfo(ctx context.Context) (runtime.Self, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.self != nil {
		return *m.self, nil
	}
	s, err := m.cfg.Self(ctx)
	if err != nil {
		return runtime.Self{}, err
	}
	m.self = &s
	return s, nil
}

func (m *Manager) lockFor(id string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.locks[id]
	if !ok {
		l = &sync.Mutex{}
		m.locks[id] = l
	}
	return l
}

func (m *Manager) lock(id string) (unlock func()) {
	l := m.lockFor(id)
	l.Lock()
	return l.Unlock
}

// view builds the API form of an Environment. Fields from the manifest are
// left empty if the manifest cannot be read; starting it reports why.
func (m *Manager) view(e *store.Environment) api.Environment {
	v := api.Environment{
		ID:           e.ID,
		Name:         e.Name,
		DesiredState: e.DesiredState,
		Phase:        e.Phase,
		ContainerID:  e.ContainerID,
		LastError:    e.LastError,
		CreatedAt:    e.CreatedAt.Format(time.RFC3339),
		UpdatedAt:    e.UpdatedAt.Format(time.RFC3339),
	}
	if mf, err := m.manifest(e); err == nil {
		v.Description = mf.Description
		v.Image = mf.Image
		if v.Image == "" {
			v.Image = m.cfg.BaseImage
		}
	}
	return v
}

func detach(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), operationTimeout)
}

func newID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
