package environment

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/claudecode"
	"github.com/cfsghost/habitat/internal/helper"
	"github.com/cfsghost/habitat/internal/runtime"
	"github.com/cfsghost/habitat/internal/store"
	"github.com/cfsghost/habitat/internal/stream"
)

// fakeRuntime stands in for Docker.
type fakeRuntime struct {
	mu         sync.Mutex
	next       int
	containers map[string]*fakeContainer
	images     map[string]map[string]string
	networks   map[string]bool
	failCreate error
	failStart  error
	failList   error
	hostCPUs   int // 0 means 4
	failInfo   error
	failRemove error
	failState  error // the state of a container cannot be asked
	// After this many answers about the state of a container, the next
	// question fails, once. 0 means never.
	failStateAfter int
	failStateOnce  bool
	failCreateOnce error // the next creation fails, the ones after do not
	exitOnRun      bool  // containers stop right after starting
}

type fakeContainer struct {
	spec    runtime.ContainerSpec
	running bool
}

func newFake() *fakeRuntime {
	return &fakeRuntime{
		containers: map[string]*fakeContainer{},
		images:     map[string]map[string]string{"base:test": {LabelRole: RoleBase}, "plain:test": {}},
		networks:   map[string]bool{},
	}
}

func (f *fakeRuntime) EnsureNetwork(_ context.Context, name string, _ map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.networks[name] = true
	return nil
}

func (f *fakeRuntime) HostCPUs(context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failInfo != nil {
		return 0, f.failInfo
	}
	if f.hostCPUs == 0 {
		return 4, nil
	}
	return f.hostCPUs, nil
}

func (f *fakeRuntime) ImageLabels(_ context.Context, ref string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.images[ref]
	if !ok {
		return nil, runtime.ErrNotFound
	}
	return l, nil
}

func (f *fakeRuntime) CreateContainer(_ context.Context, s runtime.ContainerSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failCreate != nil {
		return "", f.failCreate
	}
	if err := f.failCreateOnce; err != nil {
		f.failCreateOnce = nil
		return "", err
	}
	host := f.hostCPUs
	if host == 0 {
		host = 4
	}
	if s.CPUs < 0 || s.CPUs > float64(host) || (s.CPUs > 0 && s.CPUs < runtime.MinCPUs) {
		return "", fmt.Errorf("range of CPUs is from 0.01 to %d.00", host)
	}
	for _, c := range f.containers {
		if c.spec.Name == s.Name {
			return "", fmt.Errorf("name %s is already in use", s.Name)
		}
	}
	f.next++
	id := fmt.Sprintf("c%d", f.next)
	f.containers[id] = &fakeContainer{spec: s}
	return id, nil
}

func (f *fakeRuntime) StartContainer(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failStart != nil {
		return f.failStart
	}
	f.containers[id].running = !f.exitOnRun
	return nil
}

func (f *fakeRuntime) RemoveContainer(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failRemove != nil {
		return f.failRemove
	}
	delete(f.containers, id)
	return nil
}

func (f *fakeRuntime) ContainerState(_ context.Context, id string) (runtime.ContainerState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failState != nil {
		return runtime.ContainerState{}, f.failState
	}
	if f.failStateOnce {
		f.failStateOnce = false
		return runtime.ContainerState{}, errors.New("docker does not answer")
	}
	if f.failStateAfter > 0 {
		if f.failStateAfter--; f.failStateAfter == 0 {
			f.failStateOnce = true
		}
	}
	c, ok := f.containers[id]
	if !ok {
		return runtime.ContainerState{}, runtime.ErrNotFound
	}
	if c.running {
		return runtime.ContainerState{Running: true, Status: "running"}, nil
	}
	return runtime.ContainerState{Status: "exited", ExitCode: 1}, nil
}

func (f *fakeRuntime) ContainersByLabel(_ context.Context, labels map[string]string) ([]runtime.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failList != nil {
		return nil, f.failList
	}
	var out []runtime.Container
next:
	for id, c := range f.containers {
		for k, v := range labels {
			if c.spec.Labels[k] != v {
				continue next
			}
		}
		out = append(out, runtime.Container{ID: id, Name: c.spec.Name, Labels: c.spec.Labels})
	}
	return out, nil
}

func (f *fakeRuntime) only(t *testing.T) (string, *fakeContainer) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.containers) != 1 {
		t.Fatalf("expected one container, have %d", len(f.containers))
	}
	for id, c := range f.containers {
		return id, c
	}
	return "", nil
}

func (f *fakeRuntime) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.containers)
}

type fixture struct {
	m    *Manager
	hp   *fakeHelper
	rt   *fakeRuntime
	st   *store.Store
	root string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	st, err := store.Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	rt := newFake()
	m, hp := newManagerWithHelper(root, st, rt)
	if m.cfg.ClaudeCode, err = claudecode.New(root); err != nil {
		t.Fatal(err)
	}
	m.cfg.ClaudeCode.Platform = "linux-test"
	return &fixture{m: m, hp: hp, rt: rt, st: st, root: root}
}

// fakeHelper answers for the helper of every container the fake runtime has
// running, found through the run directory mounted into it.
type fakeHelper struct {
	rt     *fakeRuntime
	root   string
	silent bool            // no helper ever answers
	dead   map[string]bool // containers whose helper does not answer
	uid    int             // reported user; 0 means the expected one
	protos []int
	execs  []helper.ExecRequest
	result helper.ExecResult
	err    error

	sessions map[string][]helper.Session // by socket
	ids      map[string]int              // the last session ID given out, by socket
	started  []helper.SessionRequest
	far      stream.Conn // the helper's end of the last attached stream

	refuse    string // a session whose program has this in its path does not start
	removals  int    // requests to remove a session
	oldHelper bool   // answers removals as a helper from before Outcome

	// When set, a session start says so on entered and waits for release.
	entered, release chan struct{}
}

// alive reports whether a running container has this socket's directory mounted.
func (h *fakeHelper) alive(socket string) bool {
	rel, err := filepath.Rel(h.root, filepath.Dir(socket))
	if err != nil {
		return false
	}
	h.rt.mu.Lock()
	defer h.rt.mu.Unlock()
	for id, c := range h.rt.containers {
		for _, m := range c.spec.Mounts {
			if !h.dead[id] && c.running && m.Target == RunDir && m.Subpath == filepath.ToSlash(rel) {
				return true
			}
		}
	}
	return false
}

func (h *fakeHelper) Info(_ context.Context, socket string) (helper.Info, error) {
	if h.silent || !h.alive(socket) {
		return helper.Info{}, helper.ErrUnreachable
	}
	info := helper.Info{Version: "test", Protocols: helper.Protocols, UID: os.Getuid()}
	if h.uid != 0 {
		info.UID = h.uid
	}
	if h.protos != nil {
		info.Protocols = h.protos
	}
	return info, nil
}

func (h *fakeHelper) Exec(_ context.Context, socket string, req helper.ExecRequest) (helper.ExecResult, error) {
	if h.silent || !h.alive(socket) {
		return helper.ExecResult{}, helper.ErrUnreachable
	}
	h.execs = append(h.execs, req)
	return h.result, h.err
}

func newManager(root string, st *store.Store, rt Runtime) *Manager {
	m, _ := newManagerWithHelper(root, st, rt)
	return m
}

func newManagerWithHelper(root string, st *store.Store, rt Runtime) (*Manager, *fakeHelper) {
	build, err := helper.Install(root, os.Args[0]) // any file will do as the program
	if err != nil {
		panic(err)
	}
	hp := &fakeHelper{rt: rt.(*fakeRuntime), root: root}
	return NewManager(Config{
		HelperBuild:    build,
		HelperWait:     300 * time.Millisecond,
		ReconcileRetry: 10 * time.Millisecond,
		DataRoot:       root,
		BaseImage:      "base:test",
		UID:            os.Getuid(),
		GID:            os.Getgid(),
		Self: func(context.Context) (runtime.Self, error) {
			return runtime.Self{Name: "habitat", DataVolume: "habitat-data"}, nil
		},
	}, st, rt, hp, slog.New(slog.NewTextHandler(io.Discard, nil))), hp
}

var ctx = context.Background()

func (fx *fixture) create(t *testing.T, manifest string) api.Environment {
	t.Helper()
	e, err := fx.m.Create(ctx, []byte(manifest))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestCreateStartsContainer(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web\nresources: {cpus: 2, memory: 1g}\n")
	if e.Phase != PhaseRunning || e.DesiredState != DesiredRunning || e.LastError != "" {
		t.Fatalf("unexpected environment: %+v", e)
	}
	id, c := fx.rt.only(t)
	if e.ContainerID != id {
		t.Errorf("container ID %q, want %q", e.ContainerID, id)
	}
	s := c.spec
	if s.Name != "habitat-env-web" || s.Hostname != "web" || s.Image != "base:test" ||
		s.WorkingDir != "/workspace/web" || s.Network != "habitat" || s.CPUs != 2 || s.Memory != 1<<30 {
		t.Errorf("unexpected spec: %+v", s)
	}
	if s.Labels[LabelEnvID] != e.ID || s.Labels[LabelRole] != RoleEnvironment || s.Labels[LabelInstance] != "habitat" {
		t.Errorf("unexpected labels: %v", s.Labels)
	}
	want := map[string]string{
		"/workspace/web":          "environments/" + e.ID + "/workspace",
		"/home/dev":               "environments/" + e.ID + "/home",
		"/opt/tools":              "environments/" + e.ID + "/tools",
		"/run/habitat":            "environments/" + e.ID + "/run",
		"/opt/habitat":            "helper/" + fx.m.cfg.HelperBuild,
		"/opt/agents/claude-code": "agents/claude-code",
		// One configuration directory for all, and over one folder of it a
		// directory of this Environment alone.
		"/opt/agent-state/claude-code":          "agent-state/claude-code",
		"/opt/agent-state/claude-code/sessions": "environments/" + e.ID + "/claude-code-sessions",
	}
	if s.Env["CLAUDE_CONFIG_DIR"] != "/opt/agent-state/claude-code" || s.Env["CLAUDE_REMOTE_CONTROL_SESSION_NAME_PREFIX"] != "web" ||
		s.Env["HABITAT_ENVIRONMENT"] != "web" || s.Env["DISABLE_UPDATES"] != "1" {
		t.Errorf("unexpected environment: %v", s.Env)
	}
	// Remote Control is on for every session, by a setting the user can change.
	if data, _ := os.ReadFile(filepath.Join(fx.root, "agent-state/claude-code/settings.json")); !strings.Contains(string(data), `"remoteControlAtStartup": true`) {
		t.Errorf("settings: %s", data)
	}
	if len(s.Mounts) != len(want) {
		t.Fatalf("mounts: %+v", s.Mounts)
	}
	for _, m := range s.Mounts {
		// Only HOME may be filled from the image; see runtime.Mount.NoCopy.
		// Only the helper and the agent programs are read-only.
		if m.Volume != "habitat-data" || want[m.Target] != m.Subpath || m.ReadOnly != (m.Target == "/opt/habitat" || m.Target == "/opt/agents/claude-code") || m.NoCopy == (m.Target == "/home/dev") {
			t.Errorf("unexpected mount: %+v", m)
		}
		// Every mounted directory must exist, or Docker refuses the mount.
		if fi, err := os.Stat(filepath.Join(fx.root, m.Subpath)); err != nil || !fi.IsDir() {
			t.Errorf("mounted directory %s missing: %v", m.Subpath, err)
		}
	}
	if !fx.rt.networks["habitat"] {
		t.Error("network not created")
	}
	if _, err := os.Stat(filepath.Join(fx.root, "environments", e.ID, "manifest.yaml")); err != nil {
		t.Error(err)
	}
}

func TestCreateRejects(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	if _, err := fx.m.Create(ctx, []byte("name: web")); !errors.Is(err, api.ErrConflict) {
		t.Errorf("duplicate name: %v", err)
	}
	if _, err := fx.m.Create(ctx, []byte("name: Bad_Name")); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("bad name: %v", err)
	}
	entries, _ := os.ReadDir(filepath.Join(fx.root, "environments"))
	if len(entries) != 1 || fx.rt.count() != 1 {
		t.Errorf("rejected creates left something behind: %d dirs, %d containers", len(entries), fx.rt.count())
	}
}

func TestProvisioningFailures(t *testing.T) {
	cases := map[string]struct {
		manifest string
		arrange  func(*fakeRuntime)
		want     string
	}{
		"image missing":  {"name: web\nimage: nope:1", nil, "not present"},
		"not base image": {"name: web\nimage: plain:test", nil, "not built on the Habitat base image"},
		"create fails":   {"name: web", func(f *fakeRuntime) { f.failCreate = errors.New("boom") }, "boom"},
		"start fails":    {"name: web", func(f *fakeRuntime) { f.failStart = errors.New("no start") }, "no start"},
		"exits at once":  {"name: web", func(f *fakeRuntime) { f.exitOnRun = true }, "stopped right after starting"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			fx := setup(t)
			if c.arrange != nil {
				c.arrange(fx.rt)
			}
			e := fx.create(t, c.manifest)
			if e.Phase != PhaseFailed || !strings.Contains(e.LastError, c.want) {
				t.Fatalf("want Failed mentioning %q, got %s: %q", c.want, e.Phase, e.LastError)
			}
			// Once the cause is fixed, start recovers it and leaves one container.
			*fx.rt = *newFake()
			os.WriteFile(filepath.Join(fx.root, "environments", e.ID, "manifest.yaml"), []byte("name: web"), 0o644)
			e, err := fx.m.Start(ctx, "web")
			if err != nil || e.Phase != PhaseRunning || e.LastError != "" {
				t.Fatalf("recovery: %+v, %v", e, err)
			}
			fx.rt.only(t)
		})
	}
}

func TestStartStopRebuild(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	first := e.ContainerID

	// Start on a running Environment keeps its container: sessions survive.
	e, err := fx.m.Start(ctx, "web")
	if err != nil || e.ContainerID != first {
		t.Fatalf("start replaced a running container: %+v, %v", e, err)
	}

	e, err = fx.m.Rebuild(ctx, "web")
	if err != nil || e.Phase != PhaseRunning || e.ContainerID == first {
		t.Fatalf("rebuild: %+v, %v", e, err)
	}
	fx.rt.only(t)

	e, err = fx.m.Stop(ctx, "web")
	if err != nil || e.Phase != PhaseStopped || e.DesiredState != DesiredStopped || e.ContainerID != "" {
		t.Fatalf("stop: %+v, %v", e, err)
	}
	if fx.rt.count() != 0 {
		t.Fatal("stop left a container")
	}
	if e, err = fx.m.Stop(ctx, "web"); err != nil || e.Phase != PhaseStopped {
		t.Fatalf("second stop: %+v, %v", e, err)
	}

	e, err = fx.m.Start(ctx, "web")
	if err != nil || e.Phase != PhaseRunning || e.DesiredState != DesiredRunning {
		t.Fatalf("start after stop: %+v, %v", e, err)
	}
	for _, d := range []string{"workspace", "home", "tools"} {
		if _, err := os.Stat(filepath.Join(fx.root, "environments", e.ID, d)); err != nil {
			t.Error(err)
		}
	}
}

func TestContainerExitIsObserved(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	fx.rt.containers[e.ContainerID].running = false
	got, err := fx.m.Get(ctx, "web")
	if err != nil || got.Phase != PhaseFailed || !strings.Contains(got.LastError, "not running") {
		t.Fatalf("exited container: %+v, %v", got, err)
	}
	if e, err = fx.m.Start(ctx, "web"); err != nil || e.Phase != PhaseRunning {
		t.Fatalf("restart: %+v, %v", e, err)
	}
	delete(fx.rt.containers, e.ContainerID)
	list, err := fx.m.List(ctx)
	if err != nil || len(list) != 1 || list[0].Phase != PhaseFailed || !strings.Contains(list[0].LastError, "no longer exists") {
		t.Fatalf("removed container: %+v, %v", list, err)
	}
	// Stopping a failed Environment changes only what the user wants.
	if e, err = fx.m.Stop(ctx, "web"); err != nil || e.Phase != PhaseFailed || e.DesiredState != DesiredStopped {
		t.Fatalf("stop failed environment: %+v, %v", e, err)
	}
}

func TestDelete(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	other := fx.create(t, "name: other")
	if err := fx.m.Delete(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(fx.root, "environments", e.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("data not removed: %v", err)
	}
	if _, err := fx.m.Get(ctx, "web"); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("still present: %v", err)
	}
	if err := fx.m.Delete(ctx, "web"); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("second delete: %v", err)
	}
	// The other Environment is untouched.
	id, _ := fx.rt.only(t)
	if id != other.ContainerID {
		t.Error("the wrong container was removed")
	}
	if _, err := os.Stat(filepath.Join(fx.root, "environments", other.ID, "workspace")); err != nil {
		t.Error(err)
	}
	// The name can be used again.
	fx.create(t, "name: web")
}

func TestDeleteKeepsDataWhenContainerCannotBeRemoved(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	fx.rt.failList = errors.New("docker is down")
	if err := fx.m.Delete(ctx, "web"); err == nil {
		t.Fatal("delete reported success")
	}
	got, err := fx.m.Get(ctx, "web")
	if err != nil || got.Phase != PhaseDeleting || !strings.Contains(got.LastError, "docker is down") {
		t.Fatalf("after failed delete: %+v, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(fx.root, "environments", e.ID, "workspace")); err != nil {
		t.Errorf("data removed although the container may still be using it: %v", err)
	}
	// It cannot be started again, and a retry finishes the job.
	for name, op := range map[string]func(context.Context, string) (api.Environment, error){
		"start": fx.m.Start, "stop": fx.m.Stop, "rebuild": fx.m.Rebuild,
	} {
		if _, err := op(ctx, "web"); !errors.Is(err, api.ErrConflict) {
			t.Errorf("%s on an environment being deleted: %v", name, err)
		}
	}
	fx.rt.failList = nil
	if err := fx.m.Delete(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	if fx.rt.count() != 0 {
		t.Error("container left behind")
	}
}

func TestManifestIsReadAtEveryStart(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	path := filepath.Join(fx.root, "environments", e.ID, "manifest.yaml")

	os.WriteFile(path, []byte("name: web\nresources: {memory: 2g}"), 0o644)
	if e, _ = fx.m.Rebuild(ctx, "web"); e.Phase != PhaseRunning {
		t.Fatalf("rebuild: %+v", e)
	}
	if _, c := fx.rt.only(t); c.spec.Memory != 2<<30 {
		t.Errorf("edited manifest not applied: memory %d", c.spec.Memory)
	}

	// What a bad manifest does to a running Environment is covered by
	// TestRebuildChecksBeforeReplacing. On a stopped one it is recorded.
	if _, err := fx.m.Stop(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(path, []byte("name: renamed"), 0o644)
	if e, _ = fx.m.Start(ctx, "web"); e.Phase != PhaseFailed || !strings.Contains(e.LastError, "renaming is not supported") {
		t.Fatalf("renamed manifest: %+v", e)
	}
	os.WriteFile(path, []byte("name: web\nbogus: 1"), 0o644)
	if e, _ = fx.m.Rebuild(ctx, "web"); e.Phase != PhaseFailed || !strings.Contains(e.LastError, "bogus") {
		t.Fatalf("broken manifest: %+v", e)
	}
}

func TestReconcile(t *testing.T) {
	fx := setup(t)
	keep := fx.create(t, "name: keep")       // running, container alive: must be kept
	lost := fx.create(t, "name: lost")       // running, container gone: must come back
	fx.create(t, "name: stopped")            // stopped by the user: must stay stopped
	half := fx.create(t, "name: half")       // interrupted while provisioning
	deleting := fx.create(t, "name: ending") // interrupted while deleting
	if _, err := fx.m.Stop(ctx, "stopped"); err != nil {
		t.Fatal(err)
	}
	delete(fx.rt.containers, lost.ContainerID)
	for name, phase := range map[string]string{"half": PhaseProvisioning, "ending": PhaseDeleting} {
		row, _ := fx.st.EnvironmentByName(ctx, name)
		row.Phase = phase
		if err := fx.st.UpdateEnvironment(ctx, &row); err != nil {
			t.Fatal(err)
		}
	}
	delete(fx.rt.containers, half.ContainerID)

	// A new Manager, as after a restart of Habitat.
	m := newManager(fx.root, fx.st, fx.rt)
	m.Reconcile(ctx)

	got := map[string]api.Environment{}
	list, err := m.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range list {
		got[e.Name] = e
	}
	if e := got["keep"]; e.Phase != PhaseRunning || e.ContainerID != keep.ContainerID {
		t.Errorf("keep: %+v", e)
	}
	if e := got["lost"]; e.Phase != PhaseRunning || e.ContainerID == lost.ContainerID {
		t.Errorf("lost: %+v", e)
	}
	if e := got["stopped"]; e.Phase != PhaseStopped || e.ContainerID != "" {
		t.Errorf("stopped: %+v", e)
	}
	if e := got["half"]; e.Phase != PhaseRunning {
		t.Errorf("half: %+v", e)
	}
	if _, ok := got["ending"]; ok {
		t.Error("ending: still present")
	}
	if _, err := os.Stat(filepath.Join(fx.root, "environments", deleting.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ending: data not removed: %v", err)
	}
	if n := fx.rt.count(); n != 3 {
		t.Errorf("%d containers, want 3", n)
	}
}

func TestConcurrentOperationsOnOneEnvironment(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				fx.m.Rebuild(ctx, "web")
			} else {
				fx.m.Stop(ctx, "web")
			}
		}(i)
	}
	wg.Wait()
	e, err := fx.m.Start(ctx, "web")
	if err != nil || e.Phase != PhaseRunning {
		t.Fatalf("%+v, %v", e, err)
	}
	if id, _ := fx.rt.only(t); id != e.ContainerID {
		t.Error("recorded container is not the one that exists")
	}
}

// A rebuild whose manifest or image cannot be used must leave a running
// container alone.
func TestRebuildChecksBeforeReplacing(t *testing.T) {
	cases := map[string]struct{ manifest, want string }{
		"image missing":     {"name: web\nimage: nope:1", "not present"},
		"not base image":    {"name: web\nimage: plain:test", "not built on the Habitat base image"},
		"broken manifest":   {"name: web\nbogus: 1", "bogus"},
		"renamed":           {"name: other", "renaming is not supported"},
		"two documents":     {"name: web\n---\nname: web", "more than one"},
		"too many cpus":     {"name: web\nresources: {cpus: 4.5}", "the Docker host has only 4"},
		"cpus not a number": {"name: web\nresources: {cpus: .nan}", "must be a number"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			fx := setup(t)
			e := fx.create(t, "name: web")
			os.WriteFile(filepath.Join(fx.root, "environments", e.ID, "manifest.yaml"), []byte(c.manifest), 0o644)
			for opName, op := range map[string]func(context.Context, string) (api.Environment, error){
				"rebuild": fx.m.Rebuild, "start": fx.m.Start,
			} {
				_, err := op(ctx, "web")
				if opName == "start" {
					// Start does not replace a running container at all.
					if err != nil {
						t.Errorf("start: %v", err)
					}
				} else if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "still running") {
					t.Errorf("rebuild: want an error mentioning %q, got %v", c.want, err)
				}
				id, cont := fx.rt.only(t)
				if id != e.ContainerID || !cont.running {
					t.Fatalf("%s: the running container was touched", opName)
				}
				row, _ := fx.st.EnvironmentByName(ctx, "web")
				if row.Phase != PhaseRunning || row.ContainerID != e.ContainerID || row.LastError != "" {
					t.Fatalf("%s: stored state changed: %+v", opName, row)
				}
			}
		})
	}
}

// If the container is already dead there is nothing to protect, and a failed
// check is recorded as usual.
func TestRebuildWithDeadContainerRecordsFailure(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	fx.rt.containers[e.ContainerID].running = false
	os.WriteFile(filepath.Join(fx.root, "environments", e.ID, "manifest.yaml"), []byte("name: web\nimage: nope:1"), 0o644)
	got, err := fx.m.Rebuild(ctx, "web")
	if err != nil || got.Phase != PhaseFailed || !strings.Contains(got.LastError, "not present") {
		t.Fatalf("%+v, %v", got, err)
	}
}

// breakWrites makes every later database call fail.
func breakWrites(t *testing.T, fx *fixture) {
	t.Helper()
	if err := fx.st.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestWriteFailuresAreReported(t *testing.T) {
	for name, op := range map[string]func(*Manager) error{
		"create":  func(m *Manager) error { _, err := m.Create(ctx, []byte("name: new")); return err },
		"start":   func(m *Manager) error { _, err := m.Start(ctx, "web"); return err },
		"stop":    func(m *Manager) error { _, err := m.Stop(ctx, "web"); return err },
		"rebuild": func(m *Manager) error { _, err := m.Rebuild(ctx, "web"); return err },
		"delete":  func(m *Manager) error { return m.Delete(ctx, "web") },
	} {
		t.Run(name, func(t *testing.T) {
			fx := setup(t)
			e := fx.create(t, "name: web")
			breakWrites(t, fx)
			if err := op(fx.m); err == nil {
				t.Fatal("reported success although nothing could be saved")
			}
			// Nothing was done to the container on the strength of a state
			// that could not be recorded.
			if id, c := fx.rt.only(t); id != e.ContainerID || !c.running {
				t.Error("the container was changed")
			}
			if _, err := os.Stat(filepath.Join(fx.root, "environments", e.ID, "workspace")); err != nil {
				t.Errorf("data removed: %v", err)
			}
		})
	}
}

// setPhase must not change the in-memory Environment when the write fails.
func TestSaveKeepsMemoryInStepWithTheDatabase(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	row, _ := fx.st.EnvironmentByName(ctx, "web")
	before := row
	breakWrites(t, fx)
	if err := fx.m.setPhase(ctx, &row, PhaseStopped, "x"); err == nil {
		t.Fatal("no error")
	}
	if row != before {
		t.Errorf("in-memory state changed without being saved: %+v", row)
	}
}

func TestReconcileAfterInterruptions(t *testing.T) {
	fx := setup(t)
	// Habitat went away after recording "stopped" but before removing the container.
	halfStopped := fx.create(t, "name: half-stopped")
	row, _ := fx.st.EnvironmentByName(ctx, "half-stopped")
	row.DesiredState = DesiredStopped
	fx.st.UpdateEnvironment(ctx, &row)

	// Habitat went away after starting the container but before recording it.
	unrecorded := fx.create(t, "name: unrecorded")
	row, _ = fx.st.EnvironmentByName(ctx, "unrecorded")
	row.Phase, row.ContainerID = PhaseProvisioning, ""
	fx.st.UpdateEnvironment(ctx, &row)

	m := newManager(fx.root, fx.st, fx.rt)
	m.Reconcile(ctx)

	got, err := m.Get(ctx, "half-stopped")
	if err != nil || got.Phase != PhaseStopped || got.DesiredState != DesiredStopped || got.ContainerID != "" {
		t.Errorf("half-stopped: %+v, %v", got, err)
	}
	if _, ok := fx.rt.containers[halfStopped.ContainerID]; ok {
		t.Error("half-stopped: its container was left running")
	}
	got, err = m.Get(ctx, "unrecorded")
	if err != nil || got.Phase != PhaseRunning || got.ContainerID != unrecorded.ContainerID {
		t.Errorf("unrecorded: the running container was not taken over: %+v, %v", got, err)
	}
	if fx.rt.count() != 1 {
		t.Errorf("%d containers, want 1", fx.rt.count())
	}
}

// Stop records the intent before it touches the container.
func TestStopRecordsIntentFirst(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	fx.rt.failList = errors.New("docker is down")
	if _, err := fx.m.Stop(ctx, "web"); err == nil {
		t.Fatal("stop reported success")
	}
	row, _ := fx.st.EnvironmentByName(ctx, "web")
	if row.DesiredState != DesiredStopped || row.Phase != PhaseRunning || row.ContainerID != e.ContainerID {
		t.Fatalf("after a failed stop: %+v", row)
	}
	fx.rt.failList = nil
	newManager(fx.root, fx.st, fx.rt).Reconcile(ctx)
	if row, _ = fx.st.EnvironmentByName(ctx, "web"); row.Phase != PhaseStopped || fx.rt.count() != 0 {
		t.Fatalf("reconcile did not finish the stop: %+v, %d containers", row, fx.rt.count())
	}
}

// A write that fails must surface as an error, and the Environment returned
// or stored must never claim a state that was not saved.
func TestFailedWriteOfRunningIsNotReportedAsSuccess(t *testing.T) {
	fx := setup(t)
	restore, err := fx.st.FailEnvironmentUpdates(ctx, "NEW.phase = 'Running'")
	if err != nil {
		t.Fatal(err)
	}
	if e, err := fx.m.Create(ctx, []byte("name: web")); err == nil {
		t.Fatalf("create reported success: %+v", e)
	}
	row, _ := fx.st.EnvironmentByName(ctx, "web")
	if row.Phase != PhaseProvisioning || row.ContainerID != "" {
		t.Fatalf("stored state: %+v", row)
	}
	id, c := fx.rt.only(t)
	if !c.running {
		t.Fatal("expected the container to have been started")
	}
	// Listing shows what is stored, not what was hoped for.
	if got, _ := fx.m.Get(ctx, "web"); got.Phase != PhaseProvisioning {
		t.Errorf("reported phase %s", got.Phase)
	}
	// Once writes work again, a restart of Habitat takes the container over.
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	m := newManager(fx.root, fx.st, fx.rt)
	m.Reconcile(ctx)
	got, err := m.Get(ctx, "web")
	if err != nil || got.Phase != PhaseRunning || got.ContainerID != id {
		t.Fatalf("after reconcile: %+v, %v", got, err)
	}
}

func TestFailedWritesDuringOperations(t *testing.T) {
	cases := map[string]struct {
		when string
		op   func(*Manager) error
	}{
		"stop intent":     {"NEW.desired_state = 'stopped'", func(m *Manager) error { _, err := m.Stop(ctx, "web"); return err }},
		"stop result":     {"NEW.phase = 'Stopped'", func(m *Manager) error { _, err := m.Stop(ctx, "web"); return err }},
		"rebuild stopped": {"NEW.phase = 'Stopped'", func(m *Manager) error { _, err := m.Rebuild(ctx, "web"); return err }},
		"rebuild running": {"NEW.phase = 'Running'", func(m *Manager) error { _, err := m.Rebuild(ctx, "web"); return err }},
		"delete":          {"NEW.phase = 'Deleting'", func(m *Manager) error { return m.Delete(ctx, "web") }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			fx := setup(t)
			e := fx.create(t, "name: web")
			restore, err := fx.st.FailEnvironmentUpdates(ctx, c.when)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.op(fx.m); err == nil {
				t.Fatal("reported success although a write failed")
			}
			if _, err := os.Stat(filepath.Join(fx.root, "environments", e.ID, "workspace")); err != nil {
				t.Errorf("data removed: %v", err)
			}
			// After a restart with working writes, what exists matches what
			// the record says the user wants.
			if err := restore(); err != nil {
				t.Fatal(err)
			}
			m := newManager(fx.root, fx.st, fx.rt)
			m.Reconcile(ctx)
			row, err := fx.st.EnvironmentByName(ctx, "web")
			if err != nil {
				t.Fatal(err)
			}
			switch row.DesiredState {
			case DesiredRunning:
				if id, cont := fx.rt.only(t); row.Phase != PhaseRunning || id != row.ContainerID || !cont.running {
					t.Errorf("wanted running: %+v", row)
				}
			case DesiredStopped:
				if row.Phase != PhaseStopped || fx.rt.count() != 0 {
					t.Errorf("wanted stopped: %+v, %d containers", row, fx.rt.count())
				}
			}
		})
	}
}

// The fake runtime refuses what Docker refuses, so a check that is missing
// from plan shows up as a container that was removed for nothing.
func TestRebuildWithCPULimit(t *testing.T) {
	fx := setup(t)
	fx.rt.hostCPUs = 2
	e := fx.create(t, "name: web\nresources: {cpus: 2}")
	if e.Phase != PhaseRunning {
		t.Fatalf("a limit equal to the host's CPUs was refused: %+v", e)
	}
	path := filepath.Join(fx.root, "environments", e.ID, "manifest.yaml")

	os.WriteFile(path, []byte("name: web\nresources: {cpus: 2.01}"), 0o644)
	if _, err := fx.m.Rebuild(ctx, "web"); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("rebuild above the host limit: %v", err)
	}
	if id, c := fx.rt.only(t); id != e.ContainerID || !c.running {
		t.Fatal("the running container was replaced")
	}

	// If the host cannot be asked, the limit cannot be checked: same outcome.
	fx.rt.failInfo = errors.New("docker is down")
	os.WriteFile(path, []byte("name: web\nresources: {cpus: 1}"), 0o644)
	if _, err := fx.m.Rebuild(ctx, "web"); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("rebuild without host information: %v", err)
	}
	if id, c := fx.rt.only(t); id != e.ContainerID || !c.running {
		t.Fatal("the running container was replaced")
	}
	fx.rt.failInfo = nil

	got, err := fx.m.Rebuild(ctx, "web")
	if err != nil || got.Phase != PhaseRunning || got.ContainerID == e.ContainerID {
		t.Fatalf("valid rebuild: %+v, %v", got, err)
	}
	if _, c := fx.rt.only(t); c.spec.CPUs != 1 {
		t.Errorf("cpus = %v", c.spec.CPUs)
	}
}

func TestContainerRunsTheHelper(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	_, c := fx.rt.only(t)
	sp := c.spec
	if want := []string{"/opt/habitat/helper", "serve", "--socket", "/run/habitat/helper.sock"}; !slices.Equal(sp.Entrypoint, want) {
		t.Errorf("entrypoint = %v", sp.Entrypoint)
	}
	// Nothing an image defines may come between Docker and the helper.
	if len(sp.Command) != 0 {
		t.Errorf("command = %v", sp.Command)
	}
	if want := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()); sp.User != want {
		t.Errorf("user = %q, want %q", sp.User, want)
	}
	build := fx.m.cfg.HelperBuild
	if sp.Labels[LabelHelper] != build {
		t.Errorf("helper label = %q", sp.Labels[LabelHelper])
	}
	var run, prog *runtime.Mount
	for i, m := range sp.Mounts {
		switch m.Target {
		case RunDir:
			run = &sp.Mounts[i]
		case HelperDir:
			prog = &sp.Mounts[i]
		}
	}
	if run == nil || run.Subpath != "environments/"+e.ID+"/run" || run.ReadOnly {
		t.Errorf("run mount = %+v", run)
	}
	if prog == nil || prog.Subpath != "helper/"+build || !prog.ReadOnly {
		t.Errorf("helper mount = %+v", prog)
	}
	// The run directory belongs to the Environment's user alone.
	fi, err := os.Stat(filepath.Join(fx.root, "environments", e.ID, "run"))
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("run directory: %v, %v", fi.Mode(), err)
	}
}

func TestStartFailsWithoutAWorkingHelper(t *testing.T) {
	cases := map[string]struct {
		arrange func(*fixture)
		want    string
	}{
		"silent":         {func(fx *fixture) { fx.hp.silent = true }, "did not answer"},
		"wrong user":     {func(fx *fixture) { fx.hp.uid = 4242 }, "runs as user 4242"},
		"other protocol": {func(fx *fixture) { fx.hp.protos = []int{99} }, "Rebuild the environment"},
		"container dies": {func(fx *fixture) { fx.rt.exitOnRun = true }, "stopped right after starting"},
		"program missing": {func(fx *fixture) {
			os.RemoveAll(filepath.Join(fx.root, "helper", fx.m.cfg.HelperBuild))
		}, "helper program is missing"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			fx := setup(t)
			c.arrange(fx)
			e, err := fx.m.Create(ctx, []byte("name: web"))
			if err != nil || e.Phase != PhaseFailed || !strings.Contains(e.LastError, c.want) {
				t.Fatalf("want Failed mentioning %q, got %+v, %v", c.want, e, err)
			}
		})
	}
}

// What an earlier container left in the run directory is gone before the next
// one starts, whatever it is.
func TestRunDirectoryIsClearedBeforeStart(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	run := filepath.Join(fx.root, "environments", e.ID, "run")
	outside := filepath.Join(fx.root, "outside")
	os.WriteFile(outside, []byte("keep"), 0o644)
	os.Symlink(outside, filepath.Join(run, helper.SocketName))
	os.Mkdir(filepath.Join(run, "dir"), 0o755)
	os.WriteFile(filepath.Join(run, "dir", "f"), nil, 0o644)
	if _, err := fx.m.Rebuild(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(run); len(left) != 0 {
		t.Errorf("left in the run directory: %v", left)
	}
	if b, _ := os.ReadFile(outside); string(b) != "keep" {
		t.Error("a file outside the run directory was touched through a link")
	}
}

func TestExec(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	fx.hp.result = helper.ExecResult{ExitCode: 3, Stdout: []byte("out"), Stderr: []byte("err"), StderrTruncated: true}
	res, err := fx.m.Exec(ctx, "web", api.ExecRequest{Argv: []string{"ls", "-l"}, TimeoutSeconds: 5})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || string(res.Stdout) != "out" || string(res.Stderr) != "err" || !res.StderrTruncated || res.StdoutTruncated {
		t.Errorf("result = %+v", res)
	}
	if len(fx.hp.execs) != 1 || !slices.Equal(fx.hp.execs[0].Argv, []string{"ls", "-l"}) || fx.hp.execs[0].TimeoutSeconds != 5 {
		t.Errorf("sent = %+v", fx.hp.execs)
	}

	for name, c := range map[string]struct {
		env  string
		req  api.ExecRequest
		want error
	}{
		"unknown environment": {"nope", api.ExecRequest{Argv: []string{"ls"}}, api.ErrNotFound},
		"no command":          {"web", api.ExecRequest{}, api.ErrInvalid},
		"empty command":       {"web", api.ExecRequest{Argv: []string{""}}, api.ErrInvalid},
		"negative timeout":    {"web", api.ExecRequest{Argv: []string{"ls"}, TimeoutSeconds: -1}, api.ErrInvalid},
		"huge timeout":        {"web", api.ExecRequest{Argv: []string{"ls"}, TimeoutSeconds: 1 << 30}, api.ErrInvalid},
	} {
		if _, err := fx.m.Exec(ctx, c.env, c.req); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}

	fx.hp.err = fmt.Errorf("%w: exec: \"nope\": executable file not found", helper.ErrRefused)
	if _, err := fx.m.Exec(ctx, "web", api.ExecRequest{Argv: []string{"nope"}}); !errors.Is(err, api.ErrInvalid) || !strings.Contains(err.Error(), "not found") {
		t.Errorf("refused: %v", err)
	}
	fx.hp.err = nil
	fx.hp.silent = true
	if _, err := fx.m.Exec(ctx, "web", api.ExecRequest{Argv: []string{"ls"}}); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "env rebuild web") {
		t.Errorf("silent helper: %v", err)
	}
	fx.hp.silent = false

	sent := len(fx.hp.execs)
	if _, err := fx.m.Stop(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.m.Exec(ctx, "web", api.ExecRequest{Argv: []string{"ls"}}); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "not running") {
		t.Errorf("stopped environment: %v", err)
	}
	if len(fx.hp.execs) != sent {
		t.Error("a command was sent to a stopped environment")
	}
}

func TestUnusedHelperBuildsAreRemoved(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	store := filepath.Join(fx.root, "helper")
	current := fx.m.cfg.HelperBuild
	// A build an existing container was started with, and one nobody uses.
	for _, id := range []string{"aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb", ".tmp-123"} {
		os.Mkdir(filepath.Join(store, id), 0o755)
	}
	_, c := fx.rt.only(t)
	c.spec.Labels[LabelHelper] = "aaaaaaaaaaaaaaaa"
	fx.m.Reconcile(ctx)
	var got []string
	entries, _ := os.ReadDir(store)
	for _, e := range entries {
		got = append(got, e.Name())
	}
	want := []string{"aaaaaaaaaaaaaaaa", current}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("helper builds = %v, want %v", got, want)
	}

	// If the containers cannot be listed, nothing is removed.
	os.Mkdir(filepath.Join(store, "cccccccccccccccc"), 0o755)
	fx.rt.failList = errors.New("docker is down")
	if err := fx.m.pruneHelpers(ctx); err == nil {
		t.Error("no error without the list of containers")
	}
	if _, err := os.Stat(filepath.Join(store, "cccccccccccccccc")); err != nil {
		t.Error("a build was removed without knowing which are in use")
	}
}

// A container left by an interrupted start is taken over only if its helper
// passes the check a new container has to pass.
func TestReconcileChecksTheHelperBeforeTakingOver(t *testing.T) {
	for name, arrange := range map[string]func(fx *fixture, id string){
		"helper silent": func(fx *fixture, id string) { fx.hp.dead = map[string]bool{id: true} },
		"no helper at all": func(fx *fixture, id string) {
			delete(fx.rt.containers[id].spec.Labels, LabelHelper)
			fx.hp.dead = map[string]bool{id: true}
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := setup(t)
			old := fx.create(t, "name: web")
			row, _ := fx.st.EnvironmentByName(ctx, "web")
			row.Phase, row.ContainerID = PhaseProvisioning, ""
			fx.st.UpdateEnvironment(ctx, &row)
			arrange(fx, old.ContainerID)

			fx.m.Reconcile(ctx)
			got, err := fx.m.Get(ctx, "web")
			if err != nil || got.Phase != PhaseRunning || got.ContainerID == old.ContainerID {
				t.Fatalf("the container was taken over unchecked: %+v, %v", got, err)
			}
			if id, c := fx.rt.only(t); id != got.ContainerID || !c.running {
				t.Error("the replacement is not the only container")
			}
		})
	}
}

// A container recorded as Running from before Habitat had a helper is
// replaced when Habitat starts; one with a helper is left alone.
func TestReconcileReplacesContainersWithoutAHelper(t *testing.T) {
	fx := setup(t)
	legacy := fx.create(t, "name: legacy")
	current := fx.create(t, "name: current")
	delete(fx.rt.containers[legacy.ContainerID].spec.Labels, LabelHelper)

	fx.m.Reconcile(ctx)
	got, err := fx.m.Get(ctx, "legacy")
	if err != nil || got.Phase != PhaseRunning || got.ContainerID == legacy.ContainerID {
		t.Errorf("legacy: %+v, %v", got, err)
	}
	if fx.rt.containers[got.ContainerID].spec.Labels[LabelHelper] == "" {
		t.Error("legacy: the replacement has no helper either")
	}
	if got, _ := fx.m.Get(ctx, "current"); got.ContainerID != current.ContainerID {
		t.Error("a container with a helper was replaced")
	}
}

func (h *fakeHelper) StartSession(_ context.Context, socket string, req helper.SessionRequest) (helper.Session, error) {
	if h.silent || !h.alive(socket) {
		return helper.Session{}, helper.ErrUnreachable
	}
	if h.err != nil {
		return helper.Session{}, h.err
	}
	if h.entered != nil {
		h.entered <- struct{}{}
		<-h.release
	}
	if h.refuse != "" && len(req.Argv) > 0 && strings.Contains(req.Argv[0], h.refuse) {
		return helper.Session{}, fmt.Errorf("%w: cannot run it", helper.ErrRefused)
	}
	h.started = append(h.started, req)
	if h.ids == nil {
		h.ids = map[string]int{}
	}
	h.ids[socket]++
	argv := req.Argv
	if len(argv) == 0 {
		argv = []string{"/bin/bash", "-l"}
	}
	s := helper.Session{
		ID: fmt.Sprint(h.ids[socket]), Name: req.Name, Kind: req.Kind, Argv: argv, Term: req.Term,
		State: helper.SessionRunning, StartedAt: "2026-01-02T03:04:05Z",
	}
	if h.sessions == nil {
		h.sessions = map[string][]helper.Session{}
	}
	h.sessions[socket] = append(h.sessions[socket], s)
	return s, nil
}

func (h *fakeHelper) Sessions(_ context.Context, socket string) ([]helper.Session, error) {
	if h.silent || !h.alive(socket) {
		return nil, helper.ErrUnreachable
	}
	return append([]helper.Session{}, h.sessions[socket]...), nil
}

func (h *fakeHelper) find(socket, ref string) (int, error) {
	if h.silent || !h.alive(socket) {
		return 0, helper.ErrUnreachable
	}
	for i, s := range h.sessions[socket] {
		if s.ID == ref || s.Name == ref {
			return i, nil
		}
	}
	return 0, fmt.Errorf("%w: no such session: %q", helper.ErrRefused, ref)
}

func (h *fakeHelper) RemoveSession(_ context.Context, socket, ref string) (helper.Session, error) {
	i, err := h.find(socket, ref)
	if err != nil {
		return helper.Session{}, err
	}
	s := h.sessions[socket][i]
	h.removals++
	s.Outcome = helper.OutcomeRemoved
	if s.State == helper.SessionRunning {
		s.State, s.ExitCode, s.Signal, s.EndedAt = helper.SessionEnded, 129, "hangup", "2026-01-02T03:05:05Z"
		s.Outcome = helper.OutcomeStopped
	}
	if h.oldHelper {
		s.Outcome = ""
	}
	h.sessions[socket] = append(h.sessions[socket][:i], h.sessions[socket][i+1:]...)
	return s, nil
}

func (h *fakeHelper) Attach(_ context.Context, socket, ref string) (stream.Conn, error) {
	if _, err := h.find(socket, ref); err != nil {
		return nil, err
	}
	near, far := stream.Pair()
	h.far = far
	return near, nil
}

func TestSessions(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	fx.create(t, "name: api")

	// No command means a shell. The request is passed on, the kind is
	// Habitat's to decide.
	s, err := fx.m.SessionStart(ctx, "web", api.SessionRequest{Name: "main", Term: "xterm-256color", Rows: 40, Cols: 120})
	if err != nil || s.ID != "1" || s.Environment != "web" || s.Kind != SessionShell || s.Name != "main" || s.State != helper.SessionRunning {
		t.Fatalf("%+v, %v", s, err)
	}
	if got := fx.hp.started[0]; got.Kind != SessionShell || got.Term != "xterm-256color" || got.Rows != 40 || got.Cols != 120 || len(got.Argv) != 0 {
		t.Errorf("request = %+v", got)
	}
	s, err = fx.m.SessionStart(ctx, "api", api.SessionRequest{Argv: []string{"make", "watch"}, Term: "bad term;"})
	if err != nil || s.Kind != SessionCommand || s.Command != "make watch" || s.Environment != "api" {
		t.Fatalf("%+v, %v", s, err)
	}
	// A terminal type that cannot be used is left out.
	if got := fx.hp.started[1]; got.Term != "" {
		t.Errorf("term = %q", got.Term)
	}

	one, err := fx.m.Sessions(ctx, "web")
	if err != nil || len(one) != 1 || one[0].Name != "main" {
		t.Errorf("%+v, %v", one, err)
	}
	all, err := fx.m.Sessions(ctx, "")
	if err != nil || len(all) != 2 {
		t.Errorf("%+v, %v", all, err)
	}

	// Each Environment has its own sessions.
	if _, err := fx.m.SessionAttach(ctx, "api", "main"); !errors.Is(err, api.ErrInvalid) || !strings.Contains(err.Error(), "no such session") {
		t.Errorf("attach across environments: %v", err)
	}
	conn, err := fx.m.SessionAttach(ctx, "web", "main")
	if err != nil {
		t.Fatal(err)
	}
	conn.Send(ctx, stream.Frame{Type: stream.Input, Data: []byte("hi")})
	if f, err := fx.hp.far.Recv(ctx); err != nil || string(f.Data) != "hi" {
		t.Errorf("%+v, %v", f, err)
	}
	conn.Close()

	gone, err := fx.m.SessionRemove(ctx, "web", "1")
	if err != nil || gone.State != helper.SessionEnded || gone.ExitCode != 129 || gone.Signal != "hangup" || gone.Outcome != "stopped" {
		t.Errorf("%+v, %v", gone, err)
	}
	// The helper was asked once. A second request by ID could reach another
	// session: the container may have been replaced, and IDs start again.
	if fx.hp.removals != 1 {
		t.Errorf("the helper was asked %d times", fx.hp.removals)
	}
	// What an older helper did is not known, and is not made up.
	if _, err := fx.m.SessionStart(ctx, "web", api.SessionRequest{}); err != nil {
		t.Fatal(err)
	}
	fx.hp.oldHelper = true
	if gone, err := fx.m.SessionRemove(ctx, "web", "2"); err != nil || gone.Outcome != "" || fx.hp.removals != 2 {
		t.Errorf("%+v, %v", gone, err)
	}
}

func TestSessionRefusals(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	for want, do := range map[string]func() error{
		"a session name is": func() error {
			_, err := fx.m.SessionStart(ctx, "web", api.SessionRequest{Name: "Bad Name"})
			return err
		},
		"no command given": func() error {
			_, err := fx.m.SessionStart(ctx, "web", api.SessionRequest{Argv: []string{""}})
			return err
		},
		"is not a session ID or name": func() error {
			_, err := fx.m.SessionAttach(ctx, "web", "../../etc")
			return err
		},
		"not a session ID or name": func() error {
			_, err := fx.m.SessionRemove(ctx, "web", "A B")
			return err
		},
	} {
		if err := do(); !errors.Is(err, api.ErrInvalid) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	if len(fx.hp.started) != 0 {
		t.Error("a refused request reached the helper")
	}
	if _, err := fx.m.Sessions(ctx, "nope"); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("unknown environment: %v", err)
	}

	// A stopped Environment has no sessions to offer, and says why.
	if _, err := fx.m.Stop(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	for name, do := range map[string]func() error{
		"start":  func() error { _, err := fx.m.SessionStart(ctx, "web", api.SessionRequest{}); return err },
		"list":   func() error { _, err := fx.m.Sessions(ctx, "web"); return err },
		"attach": func() error { _, err := fx.m.SessionAttach(ctx, "web", "1"); return err },
		"remove": func() error { _, err := fx.m.SessionRemove(ctx, "web", "1"); return err },
	} {
		if err := do(); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "is not running") {
			t.Errorf("%s on a stopped environment: %v", name, err)
		}
	}
	// The list of everything simply leaves it out.
	if all, err := fx.m.Sessions(ctx, ""); err != nil || len(all) != 0 {
		t.Errorf("%+v, %v", all, err)
	}
}

// What a helper says about its sessions is shown on the user's terminal, and
// a program in the Environment can answer in the helper's place.
func TestSessionListIsCleaned(t *testing.T) {
	fx := setup(t)
	socket := fx.m.socket(fx.create(t, "name: web").ID)
	fx.hp.sessions = map[string][]helper.Session{socket: {
		{ID: "1", State: helper.SessionRunning, Kind: "shell", Name: "ok", Argv: []string{"sh"}, StartedAt: "2026-01-02T03:04:05Z", Attached: -4},
		{ID: "2", State: helper.SessionRunning, Kind: "sh\x1b[2J", Name: "evil\x1b]0;x\a", Argv: []string{"a\x1b[31m", "b\nc"}, StartedAt: "yesterday\x1b"},
		{ID: "../3", State: helper.SessionRunning},
		{ID: "4", State: "\x1b[2Jrunning"},
		{ID: "5", State: helper.SessionEnded, ExitCode: 99999, Signal: strings.Repeat("s", 500), Argv: []string{strings.Repeat("x", 5000)}},
	}}
	for i := 0; i < 500; i++ {
		fx.hp.sessions[socket] = append(fx.hp.sessions[socket], helper.Session{ID: fmt.Sprint(100 + i), State: helper.SessionRunning})
	}
	list, err := fx.m.Sessions(ctx, "web")
	if err != nil || len(list) != maxListed {
		t.Fatalf("%d sessions, %v", len(list), err)
	}
	if list[0].Attached != 0 || list[0].Name != "ok" {
		t.Errorf("%+v", list[0])
	}
	if s := list[1]; s.ID != "2" || s.Name != "" || s.Kind != "sh?[2J" || s.Command != "a?[31m b?c" || s.StartedAt != "" {
		t.Errorf("%+v", s)
	}
	if s := list[2]; s.ID != "5" || s.ExitCode != 255 || len(s.Signal) > 40 || len(s.Command) > 210 {
		t.Errorf("%+v", s)
	}
}

// An agent can put links anywhere in its own directories. Deleting the
// Environment removes the links, never what they point to (design 5.6).
func TestDeleteDoesNotFollowLinks(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	other := fx.create(t, "name: other")
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "kept"), []byte("x"), 0o600)
	otherFile := filepath.Join(fx.root, "environments", other.ID, "workspace", "theirs")
	os.WriteFile(otherFile, []byte("y"), 0o600)

	dir := filepath.Join(fx.root, "environments", e.ID)
	for _, link := range []struct{ target, name string }{
		{outside, filepath.Join(dir, "workspace", "out")},
		{filepath.Join(outside, "kept"), filepath.Join(dir, "home", "file")},
		{filepath.Join(fx.root, "environments", other.ID, "workspace"), filepath.Join(dir, "tools", "neighbour")},
		{fx.root, filepath.Join(dir, "workspace", "deep")},
	} {
		if err := os.Symlink(link.target, link.name); err != nil {
			t.Fatal(err)
		}
	}
	if err := fx.m.Delete(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("data not removed: %v", err)
	}
	for _, p := range []string{filepath.Join(outside, "kept"), otherFile, filepath.Join(fx.root, "environments", other.ID)} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("deleting an environment removed something a link in it pointed to: %v", err)
		}
	}
}

// Habitat mounts only directories it made itself. One that has become a
// link is not mounted, wherever it points: the container is not started.
func TestLinkInPlaceOfAMountedDirectoryIsRefused(t *testing.T) {
	for _, d := range []string{"workspace", "home", "tools", "run"} {
		t.Run(d, func(t *testing.T) {
			fx := setup(t)
			e := fx.create(t, "name: web")
			if _, err := fx.m.Stop(ctx, "web"); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(fx.root, "environments", e.ID, d)
			if err := os.RemoveAll(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), p); err != nil {
				t.Fatal(err)
			}
			got, err := fx.m.Start(ctx, "web")
			if err != nil {
				t.Fatal(err)
			}
			if got.Phase != PhaseFailed || !strings.Contains(got.LastError, d+" directory") {
				t.Errorf("phase %s, last error %q", got.Phase, got.LastError)
			}
			if len(fx.rt.containers) != 0 {
				t.Errorf("a container was created with a link in place of %s", d)
			}
		})
	}
}

// After a reboot the runtime may not answer yet when Habitat starts. What
// could not be found out then is found out later: Environments that should
// run come back, and none is called Failed for the runtime's silence.
func TestReconcileTriesAgainWhenTheRuntimeDoesNotAnswer(t *testing.T) {
	for name, silence := range map[string]func(rt *fakeRuntime, on bool){
		"the state of a container cannot be asked": func(rt *fakeRuntime, on bool) {
			rt.mu.Lock()
			defer rt.mu.Unlock()
			rt.failState = nil
			if on {
				rt.failState = errors.New("docker is down")
			}
		},
		"nothing can be asked": func(rt *fakeRuntime, on bool) {
			rt.mu.Lock()
			defer rt.mu.Unlock()
			rt.failList, rt.failState, rt.failCreate = nil, nil, nil
			if on {
				rt.failList, rt.failState, rt.failCreate = errors.New("docker is down"), errors.New("docker is down"), errors.New("docker is down")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := setup(t)
			kept := fx.create(t, "name: kept")     // its container still runs
			back := fx.create(t, "name: back")     // its container stopped with the host
			fx.create(t, "name: resting")          // stopped by the user
			broken := fx.create(t, "name: broken") // fails for a reason of its own
			if _, err := fx.m.Stop(ctx, "resting"); err != nil {
				t.Fatal(err)
			}
			fx.rt.mu.Lock()
			fx.rt.containers[back.ContainerID].running = false
			fx.rt.containers[broken.ContainerID].running = false
			fx.rt.mu.Unlock()
			os.WriteFile(filepath.Join(fx.root, "environments", broken.ID, "manifest.yaml"), []byte("name: broken\nimage: none:1\n"), 0o644)

			silence(fx.rt, true)
			m := newManager(fx.root, fx.st, fx.rt)
			done := make(chan struct{})
			go func() { m.Reconcile(ctx); close(done) }()

			// While the runtime is silent nothing is decided.
			time.Sleep(60 * time.Millisecond)
			select {
			case <-done:
				t.Fatal("reconcile gave up while the runtime did not answer")
			default:
			}
			for _, n := range []string{"kept", "back"} {
				if row, _ := fx.st.EnvironmentByName(ctx, n); row.Phase == PhaseFailed || row.DesiredState != DesiredRunning {
					t.Errorf("%s while the runtime is silent: %+v", n, row)
				}
			}

			silence(fx.rt, false)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("reconcile did not finish once the runtime answered")
			}
			got := map[string]api.Environment{}
			list, _ := m.List(ctx)
			for _, e := range list {
				got[e.Name] = e
			}
			if e := got["kept"]; e.Phase != PhaseRunning || e.ContainerID != kept.ContainerID {
				t.Errorf("kept: a running container was not left alone: %+v", e)
			}
			if e := got["back"]; e.Phase != PhaseRunning || e.ContainerID == back.ContainerID {
				t.Errorf("back: %+v", e)
			}
			if e := got["resting"]; e.Phase != PhaseStopped {
				t.Errorf("resting: %+v", e)
			}
			// A failure that is the Environment's own is not tried forever.
			if e := got["broken"]; e.Phase != PhaseFailed || !strings.Contains(e.LastError, "none:1") {
				t.Errorf("broken: %+v", e)
			}
		})
	}
}

// Reconcile stops trying when Habitat is told to stop.
func TestReconcileEndsWithItsContext(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	fx.rt.failList = errors.New("docker is down")
	c, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { newManager(fx.root, fx.st, fx.rt).Reconcile(c); close(done) }()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reconcile went on after its context ended")
	}
}

// One question to the runtime decides whether an Environment is brought
// back. Here the first answer says the container has stopped and the next
// question about its state fails: it comes back all the same.
func TestReconcileDecidesOnOneAnswer(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	fx.rt.mu.Lock()
	fx.rt.containers[e.ContainerID].running = false
	fx.rt.failStateAfter = 1
	fx.rt.mu.Unlock()
	m := newManager(fx.root, fx.st, fx.rt)
	m.Reconcile(ctx)
	got, err := m.Get(ctx, "web")
	if err != nil || got.Phase != PhaseRunning || got.ContainerID == e.ContainerID {
		t.Errorf("%+v, %v", got, err)
	}
}

// A request to the runtime that fails once while it otherwise answers does
// not leave an Environment Failed.
func TestReconcileTriesAgainAfterOneFailedRequest(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	fx.rt.mu.Lock()
	fx.rt.containers[e.ContainerID].running = false
	fx.rt.failCreateOnce = errors.New("a request that went wrong")
	fx.rt.mu.Unlock()
	m := newManager(fx.root, fx.st, fx.rt)
	m.Reconcile(ctx)
	if got, err := m.Get(ctx, "web"); err != nil || got.Phase != PhaseRunning {
		t.Errorf("%+v, %v", got, err)
	}
}
