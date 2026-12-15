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
	"strings"
	"sync"
	"time"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/claudecode"
	"github.com/cfsghost/habitat/internal/claudecode/shared"
	"github.com/cfsghost/habitat/internal/helper"
	"github.com/cfsghost/habitat/internal/runtime"
	"github.com/cfsghost/habitat/internal/store"
	"github.com/cfsghost/habitat/internal/stream"
)

// Labels on every container Habitat creates for an Environment.
const (
	LabelRole     = "io.habitat.role"
	LabelInstance = "io.habitat.instance"
	LabelEnvID    = "io.habitat.environment.id"
	LabelEnvName  = "io.habitat.environment.name"
	// LabelHelper names the helper build the container was started with.
	LabelHelper = "io.habitat.helper"
	// LabelAgents says what a container has mounted for agents: "1" the
	// agent programs, "2" also Claude Code's shared configuration directory.
	LabelAgents = "io.habitat.agents"
	// LabelAgentVersion names the version of Claude Code a utility container
	// was started to run.
	LabelAgentVersion = "io.habitat.agent.version"
	// LabelUtility is a utility container's own ID.
	LabelUtility = "io.habitat.utility"

	RoleEnvironment = "environment"
	RoleBase        = "base"
	// RoleUtility is a short-lived container that runs Claude Code's own
	// login commands and has no Environment's data (design 6.2).
	RoleUtility = "utility"

	agentsMounted = "2"
)

// Fixed paths inside an Environment container.
const (
	WorkspaceRoot = "/workspace"
	HomeDir       = "/home/dev"
	ToolsDir      = "/opt/tools"
	// RunDir holds the socket between Habitat and the helper.
	RunDir = "/run/habitat"
	// HelperDir is where the helper program is mounted, read-only.
	HelperDir = "/opt/habitat"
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

// Helper is how the Environment Manager reaches the helper in a container,
// through the socket at the given path.
type Helper interface {
	Info(ctx context.Context, socket string) (helper.Info, error)
	Exec(ctx context.Context, socket string, req helper.ExecRequest) (helper.ExecResult, error)
	StartSession(ctx context.Context, socket string, req helper.SessionRequest) (helper.Session, error)
	Sessions(ctx context.Context, socket string) ([]helper.Session, error)
	RemoveSession(ctx context.Context, socket, ref string) (helper.Session, error)
	Attach(ctx context.Context, socket, ref string) (stream.Conn, error)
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
	// HelperBuild is the directory under helper/ in the data volume that holds
	// the helper program new containers are started with.
	HelperBuild string
	// HelperWait is how long a new container's helper gets to answer.
	// 0 means DefaultHelperWait.
	HelperWait time.Duration
	// ReconcileRetry is the first pause before Reconcile tries again what
	// the runtime did not answer for. 0 means DefaultReconcileRetry.
	ReconcileRetry time.Duration
	// ClaudeCode holds the installed versions of Claude Code. Without it no
	// agent session can be started.
	ClaudeCode *claudecode.Store
	// UpgradeInterval is the pause between two looks at the agent sessions
	// that still run another version than they should. 0 means
	// DefaultUpgradeInterval.
	UpgradeInterval time.Duration
}

// DefaultHelperWait is how long a new container's helper gets to answer.
const DefaultHelperWait = 20 * time.Second

// operationTimeout bounds one lifecycle operation. Operations are detached
// from the request that started them, so a client that gives up does not leave
// an Environment half way through a change.
const operationTimeout = 3 * time.Minute

// Manager creates, starts, stops and deletes Environments.
type Manager struct {
	cfg Config
	st  *store.Store
	rt  Runtime
	hp  Helper
	log *slog.Logger

	mu    sync.Mutex
	locks map[string]*sync.Mutex // one per Environment ID
	// profileMu is held while a Profile is read to be changed and saved.
	profileMu sync.Mutex
	self      *runtime.Self

	// agents is held for reading while an agent session starts and for
	// writing while a version is removed.
	agents sync.RWMutex
	// arriving is held for reading while a version is installed and made
	// the default, and for writing while unused versions are removed.
	arriving sync.RWMutex
	// upgrade is sent to when agent sessions may have fallen behind.
	upgrade chan struct{}

	// login is held while a login runs: one at a time.
	login sync.Mutex
	// utilities are the utility containers this process has running, by ID.
	// trustMu is held while a workspace is marked as trusted and while a
	// Claude Code is being started, so that neither happens during the other.
	trustMu   sync.Mutex
	utilMu    sync.Mutex
	utilities map[string]bool
}

// NewManager returns a Manager.
func NewManager(cfg Config, st *store.Store, rt Runtime, hp Helper, log *slog.Logger) *Manager {
	return &Manager{cfg: cfg, st: st, rt: rt, hp: hp, log: log, locks: map[string]*sync.Mutex{}, upgrade: make(chan struct{}, 1)}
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
	// The profiles are read first: a name that is wrong stops the create.
	profiles := make([]store.Profile, 0, len(mf.Profiles))
	for _, name := range mf.Profiles {
		p, err := m.loadProfile(ctx, name)
		if err != nil {
			return api.Environment{}, err
		}
		profiles = append(profiles, p)
	}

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
	// The variables are kept before the container is made, so that they
	// are there whether or not it starts.
	if len(profiles) > 0 {
		vars := map[string]string{}
		for _, p := range profiles {
			for k, v := range p.Vars {
				vars[k] = v
			}
		}
		if err := checkVars(vars); err != nil {
			os.RemoveAll(m.dir(id))
			m.st.DeleteEnvironment(ctx, id)
			return api.Environment{}, err
		}
		if err := m.st.SaveEnvironmentVars(ctx, id, vars); err != nil {
			os.RemoveAll(m.dir(id))
			m.st.DeleteEnvironment(ctx, id)
			return api.Environment{}, err
		}
	}
	if err := m.provision(ctx, e); err != nil {
		if len(profiles) > 0 {
			err = fmt.Errorf("%w\nThe files of its profiles were not copied in: once it runs, apply them with habitat profile apply <profile> %s", err, e.Name)
		}
		return api.Environment{}, err
	}
	v := m.view(e)
	v.Warnings = m.applyManifestProfiles(ctx, e, profiles)
	return v, nil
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

// Exec runs one command in a running Environment, as the Environment's user
// and in its workspace, and returns what it printed. It ends when the caller
// goes away.
func (m *Manager) Exec(ctx context.Context, name string, req api.ExecRequest) (api.ExecResult, error) {
	var none api.ExecResult
	if len(req.Argv) == 0 || req.Argv[0] == "" {
		return none, fmt.Errorf("%w: no command given", api.ErrInvalid)
	}
	if req.TimeoutSeconds < 0 || req.TimeoutSeconds > helper.MaxExecTimeout {
		return none, fmt.Errorf("%w: the timeout must be between 0 and %d seconds", api.ErrInvalid, helper.MaxExecTimeout)
	}
	e, err := m.byName(ctx, name)
	if err != nil {
		return none, err
	}
	// The Environment's lock is not held: a long command must not block a
	// stop, which simply ends it.
	if err := m.mustRun(ctx, &e); err != nil {
		return none, err
	}
	env, err := m.processEnv(ctx, &e, nil)
	if err != nil {
		return none, err
	}
	res, err := m.hp.Exec(ctx, m.socket(e.ID), helper.ExecRequest{Argv: req.Argv, Env: env, TimeoutSeconds: req.TimeoutSeconds})
	if err != nil {
		return none, helperError(name, err)
	}
	// Field by field: the reply comes from inside the Environment.
	return api.ExecResult{
		ExitCode: res.ExitCode, Signal: res.Signal, TimedOut: res.TimedOut,
		Stdout: res.Stdout, Stderr: res.Stderr,
		StdoutTruncated: res.StdoutTruncated, StderrTruncated: res.StderrTruncated,
	}, nil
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
//
// The container runtime may not answer yet at that moment, after a reboot
// for one. An Environment whose state could then not be found out, or whose
// container could not be made for that reason, is left as it is and tried
// again, with growing pauses, until the runtime has answered for it or ctx
// ends. An Environment that fails while the runtime answers is tried a few
// times, because a single request can fail; after that it stays Failed, as
// its container would if it stopped later.
func (m *Manager) Reconcile(ctx context.Context) {
	rows, err := m.st.Environments(ctx)
	if err != nil {
		m.log.Error("reconcile: list environments", "error", err)
		return
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.Name)
	}
	tries := map[string]int{}
	pause := m.cfg.ReconcileRetry
	if pause <= 0 {
		pause = DefaultReconcileRetry
	}
	for {
		names = m.reconcile(ctx, names, tries)
		if len(names) == 0 {
			break
		}
		m.log.Warn("these environments could not be brought back yet and are tried again", "environments", names, "in", pause.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		pause = min(pause*2, 16*max(m.cfg.ReconcileRetry, DefaultReconcileRetry))
	}
	m.cleanUtilities(ctx)
	if err := m.pruneHelpers(ctx); err != nil {
		m.log.Error("remove unused helper builds", "error", err)
	}
}

// DefaultReconcileRetry is the first pause before Environments that could
// not be brought back because the runtime did not answer are tried again.
// The pauses double up to 16 times this.
const DefaultReconcileRetry = 2 * time.Second

// answers reports whether the container runtime can be asked right now.
func (m *Manager) answers(ctx context.Context) bool {
	_, err := m.rt.ContainersByLabel(ctx, map[string]string{LabelRole: RoleEnvironment})
	return err == nil
}

// reconcileTries is how many times Reconcile tries to bring back an
// Environment that fails while the runtime answers. A single request to the
// runtime can fail and the next one succeed, so one failure does not show
// that the reason is the Environment's own.
const reconcileTries = 3

// reconcile makes one pass over the named Environments and returns those
// that have to be tried again. tries counts, by name, the passes in which
// an Environment was worked on and did not end up as wanted.
func (m *Manager) reconcile(ctx context.Context, names []string, tries map[string]int) (again []string) {
	if !m.answers(ctx) {
		return names
	}
	for _, name := range names {
		unsure := false
		got, err := m.operate(ctx, name, func(ctx context.Context, e *store.Environment) error {
			switch {
			case e.Phase == PhaseDeleting:
				return m.delete(ctx, e)
			case e.DesiredState == DesiredRunning:
				// The runtime is asked once, and that one answer decides.
				// Asking again could get another answer, or none.
				alive := false
				if e.Phase == PhaseRunning {
					reason := "the container no longer exists"
					if e.ContainerID != "" {
						st, err := m.rt.ContainerState(ctx, e.ContainerID)
						switch {
						case errors.Is(err, runtime.ErrNotFound):
						case err != nil:
							// Not knowing is not a reason to replace a
							// container, nor to call it running.
							unsure = true
							return nil
						case st.Running:
							alive = true
						default:
							reason = "the container is not running: " + describe(st)
						}
					}
					if !alive {
						// Recorded, so that nothing below has to ask again
						// whether a container is there to be kept.
						if err := m.setPhase(ctx, e, PhaseFailed, reason); err != nil {
							return err
						}
					}
				}
				if alive {
					// A container from before Habitat had a helper has no
					// sessions to lose and cannot be used as it is.
					if c, ok := m.runningContainer(ctx, e); ok && c.Labels[LabelHelper] == "" {
						m.log.Info("replacing a container that has no helper", "environment", e.Name)
						return m.provision(ctx, e)
					}
					return nil
				}
				// A container that was started but never recorded, because
				// Habitat stopped at that moment, is taken over if it passes
				// the same check a new container has to pass. Otherwise it
				// is replaced below.
				if e.Phase == PhaseProvisioning {
					if c, ok := m.runningContainer(ctx, e); ok && c.Labels[LabelHelper] != "" {
						err := m.waitForHelper(ctx, m.socket(e.ID), c.ID)
						if err == nil {
							return m.save(ctx, e, func(e *store.Environment) {
								e.Phase, e.LastError, e.ContainerID = PhaseRunning, "", c.ID
							})
						}
						m.log.Info("not taking over a container left by an interrupted start", "environment", e.Name, "reason", err)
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
		if errors.Is(err, api.ErrNotFound) {
			continue // deleted, by this pass or by the user
		}
		if err != nil {
			m.log.Error("reconcile", "environment", name, "error", err)
		}
		if unsure {
			again = append(again, name)
			continue
		}
		if err == nil && (got.DesiredState != DesiredRunning || got.Phase == PhaseRunning) {
			continue
		}
		// It did not end up as wanted. While the runtime does not answer
		// that says nothing about the Environment, however long it takes.
		// While it answers, the failure may still have been one request
		// that went wrong, so it is tried a few times before it stands.
		if !m.answers(ctx) {
			again = append(again, name)
		} else if tries[name]++; tries[name] < reconcileTries {
			again = append(again, name)
		}
	}
	return again
}

// pruneHelpers removes helper builds that no container was started with.
// If the containers cannot be listed, nothing is removed.
func (m *Manager) pruneHelpers(ctx context.Context) error {
	self, err := m.selfInfo(ctx)
	if err != nil {
		return err
	}
	cs, err := m.rt.ContainersByLabel(ctx, map[string]string{LabelRole: RoleEnvironment, LabelInstance: self.Name})
	if err != nil {
		return err
	}
	keep := map[string]bool{m.cfg.HelperBuild: true}
	for _, c := range cs {
		keep[c.Labels[LabelHelper]] = true
	}
	return helper.Prune(m.cfg.DataRoot, keep)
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
		err = shareHint(e.Name, spec, err)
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
	if !helper.Installed(m.cfg.DataRoot, m.cfg.HelperBuild) {
		return none, errors.New("the helper program is missing from the data volume. Restart Habitat to install it again")
	}
	for _, d := range []string{"workspace", "home", "tools", "run"} {
		if fi, err := os.Lstat(filepath.Join(m.dir(e.ID), d)); err != nil || !fi.IsDir() {
			return none, fmt.Errorf("the environment's %s directory is missing from the data volume", d)
		}
	}
	// Claude Code's configuration directory, and this Environment's own
	// directory that covers one folder of it. An Environment from before
	// there was one gets it here.
	if err := shared.Prepare(m.cfg.DataRoot, m.cfg.UID, m.cfg.GID); err != nil {
		return none, fmt.Errorf("prepare Claude Code's configuration directory: %w", err)
	}
	if err := shared.PrepareEnvironment(m.dir(e.ID), m.cfg.UID, m.cfg.GID); err != nil {
		return none, fmt.Errorf("prepare the environment's directory for Claude Code: %w", err)
	}
	shareMounts, sharedWorkspace, shareLabel, err := m.shareMounts(ctx, e)
	if err != nil {
		return none, err
	}
	network := self.Name
	if err := m.rt.EnsureNetwork(ctx, network, map[string]string{LabelInstance: self.Name}); err != nil {
		return none, err
	}
	workspace := path.Join(WorkspaceRoot, e.Name)
	env := shared.Env()
	env["HABITAT_ENVIRONMENT"] = e.Name
	// The name a session is listed under in the Claude apps starts with
	// this. It is Claude Code's default too, the host name, said outright.
	env["CLAUDE_REMOTE_CONTROL_SESSION_NAME_PREFIX"] = e.Name
	sub := func(name string) string { return path.Join("environments", e.ID, name) }
	// The workspace is the Environment's own directory in the data volume,
	// unless the user shared a host folder to be it (design 8.1).
	workspaceMount := runtime.Mount{Volume: self.DataVolume, Subpath: sub("workspace"), Target: workspace, NoCopy: true}
	if sharedWorkspace != nil {
		workspaceMount = *sharedWorkspace
	}
	spec := runtime.ContainerSpec{
		Name:     self.Name + "-env-" + e.Name,
		Hostname: e.Name,
		Image:    image,
		// The helper is the main process. It runs as the Environment's user,
		// set here by number so that it does not depend on the image.
		// It is the entrypoint, not the command: an image built on the base
		// image may define an entrypoint of its own, and the helper must be
		// the main process whatever the image says.
		Entrypoint: []string{path.Join(HelperDir, helper.BinaryName), "serve", "--socket", path.Join(RunDir, helper.SocketName)},
		User:       fmt.Sprintf("%d:%d", m.cfg.UID, m.cfg.GID),
		// An init process as PID 1 reaps what sessions leave behind.
		Init:       true,
		WorkingDir: workspace,
		Env:        env,
		Labels: map[string]string{
			LabelRole:     RoleEnvironment,
			LabelInstance: self.Name,
			LabelEnvID:    e.ID,
			LabelEnvName:  e.Name,
			LabelHelper:   m.cfg.HelperBuild,
			LabelAgents:   agentsMounted,
			LabelShares:   shareLabel,
		},
		Mounts: []runtime.Mount{
			workspaceMount,
			// HOME is filled from the image the first time, which gives a new
			// Environment the image's shell startup files.
			{Volume: self.DataVolume, Subpath: sub("home"), Target: HomeDir},
			{Volume: self.DataVolume, Subpath: sub("tools"), Target: ToolsDir, NoCopy: true},
			{Volume: self.DataVolume, Subpath: sub("run"), Target: RunDir, NoCopy: true},
			{Volume: self.DataVolume, Subpath: path.Join(helper.StoreDir, m.cfg.HelperBuild), Target: HelperDir, ReadOnly: true, NoCopy: true},
			// Every installed version of the agent, read-only. Which one a
			// session runs is decided when it starts, so a new version needs
			// no new container.
			{Volume: self.DataVolume, Subpath: claudecode.StoreDir, Target: claudecode.MountDir, ReadOnly: true, NoCopy: true},
			// Claude Code's configuration directory, the same one in every
			// Environment: one login serves them all (design 6.2).
			{Volume: self.DataVolume, Subpath: shared.StoreDir, Target: shared.MountDir, NoCopy: true},
			// One folder of it holds files named by process ID alone, and
			// process IDs repeat between containers. Each Environment has
			// its own directory there.
			{Volume: self.DataVolume, Subpath: sub(shared.EnvSessions), Target: path.Join(shared.MountDir, shared.Sessions), NoCopy: true},
		},
		Network: network,
		CPUs:    mf.Resources.CPUs,
		Memory:  memory,
	}
	// Host folders the user shared. No other host folder is ever mounted.
	spec.Mounts = append(spec.Mounts, shareMounts...)
	return spec, nil
}

// startContainer removes whatever containers the Environment still has,
// creates the new one, starts it and waits for its helper to answer. The
// returned ID may be set even when an error is returned.
func (m *Manager) startContainer(ctx context.Context, e *store.Environment, spec runtime.ContainerSpec) (string, error) {
	if err := m.removeContainers(ctx, e); err != nil {
		return "", err
	}
	if err := m.prepareRunDir(e.ID); err != nil {
		return "", err
	}
	id, err := m.rt.CreateContainer(ctx, spec)
	if err != nil {
		return "", err
	}
	if err := m.rt.StartContainer(ctx, id); err != nil {
		return id, err
	}
	return id, m.waitForHelper(ctx, m.socket(e.ID), id)
}

// prepareRunDir gives the run directory to the Environment's user, who runs
// the helper, and clears what an earlier container left in it. The directory
// itself sits in one only Habitat can write to, so it cannot have been
// swapped for something else.
func (m *Manager) prepareRunDir(id string) error {
	dir := filepath.Join(m.dir(id), "run")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, en := range entries {
		if err := os.RemoveAll(filepath.Join(dir, en.Name())); err != nil {
			return err
		}
	}
	if err := os.Lchown(dir, m.cfg.UID, m.cfg.GID); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

// waitForHelper returns once the helper in the container answers as the
// expected user, and with an error if the container stops or the helper stays
// silent.
func (m *Manager) waitForHelper(ctx context.Context, socket, id string) error {
	wait := m.cfg.HelperWait
	if wait == 0 {
		wait = DefaultHelperWait
	}
	deadline := time.Now().Add(wait)
	var last error
	for {
		st, err := m.rt.ContainerState(ctx, id)
		if err != nil {
			return err
		}
		if !st.Running {
			return fmt.Errorf("container stopped right after starting: %s", describe(st))
		}
		try, cancel := context.WithTimeout(ctx, 2*time.Second)
		info, err := m.hp.Info(try, socket)
		cancel()
		if err == nil {
			if info.UID != m.cfg.UID {
				return fmt.Errorf("the helper runs as user %d, expected %d", info.UID, m.cfg.UID)
			}
			if _, err := helper.Common(helper.Protocols, info.Protocols, info.Version); err != nil {
				return err
			}
			return nil
		}
		last = err
		if time.Now().After(deadline) {
			return fmt.Errorf("the helper did not answer within %s: %v", wait, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// socket is the path of the Environment's helper socket as Habitat sees it.
// mustRun refuses work that needs the Environment's helper when the
// Environment is not running.
func (m *Manager) mustRun(ctx context.Context, e *store.Environment) error {
	if m.observe(ctx, e).Phase != PhaseRunning {
		return fmt.Errorf("%w: environment %q is not running (%s). Start it with: habitat env start %s", api.ErrConflict, e.Name, e.Phase, e.Name)
	}
	return nil
}

// helperError turns a failure of the helper into one the API can report.
func helperError(name string, err error) error {
	switch {
	case errors.Is(err, helper.ErrRefused):
		if strings.Contains(err.Error(), "no such session") {
			return fmt.Errorf("%w: %v. To see the sessions of %s: habitat session list --all %s", api.ErrInvalid, err, name, name)
		}
		return fmt.Errorf("%w: %v", api.ErrInvalid, err)
	case errors.Is(err, helper.ErrUnreachable):
		return fmt.Errorf("%w: the helper in environment %q does not answer. Rebuild it with: habitat env rebuild %s (%v)", api.ErrConflict, name, name, err)
	case errors.Is(err, helper.ErrProtocol):
		return fmt.Errorf("%w: %v", api.ErrConflict, err)
	}
	return err
}

func (m *Manager) socket(id string) string {
	return filepath.Join(m.dir(id), "run", helper.SocketName)
}

// runningContainer returns the Environment's container if exactly one exists
// and it is running.
func (m *Manager) runningContainer(ctx context.Context, e *store.Environment) (runtime.Container, bool) {
	cs, err := m.rt.ContainersByLabel(ctx, map[string]string{LabelRole: RoleEnvironment, LabelEnvID: e.ID})
	if err != nil || len(cs) != 1 {
		return runtime.Container{}, false
	}
	if st, err := m.rt.ContainerState(ctx, cs[0].ID); err != nil || !st.Running {
		return runtime.Container{}, false
	}
	return cs[0], true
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
	// run is handed to the Environment's user each time a container starts.
	if err := os.Mkdir(filepath.Join(dir, "run"), 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(dir, "volumes"), 0o755); err != nil {
		return err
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
		v.Profiles = mf.Profiles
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
