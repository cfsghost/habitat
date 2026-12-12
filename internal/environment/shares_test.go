package environment

import (
	"errors"
	"strings"
	"testing"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/runtime"
	"github.com/cfsghost/habitat/internal/store"
)

func hostMounts(spec runtime.ContainerSpec) (out []runtime.Mount) {
	for _, m := range spec.Mounts {
		if m.Host != "" {
			out = append(out, m)
		}
	}
	return out
}

// Without a share, no folder of the host is in a container (design 11.2).
func TestNoHostFolderWithoutAShare(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	_, c := fx.rt.only(t)
	if got := hostMounts(c.spec); len(got) != 0 {
		t.Errorf("host folders mounted: %+v", got)
	}
}

func TestShareIsMountedWhenTheContainerIsMade(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	s, err := fx.m.ShareAdd(ctx, "web", api.AddShare{HostPath: "/Users/me/notes"})
	want := api.Share{HostPath: "/Users/me/notes", Target: "/workspace/notes", ReadOnly: true}
	if err != nil || s != want {
		t.Fatalf("%+v, %v; want %+v", s, err, want)
	}
	if _, err := fx.m.ShareAdd(ctx, "web", api.AddShare{HostPath: "/Users/me/data", Target: "/data", Write: true}); err != nil {
		t.Fatal(err)
	}
	// The running container is not touched.
	if got, _ := fx.m.Get(ctx, "web"); got.ContainerID != e.ContainerID || got.Phase != PhaseRunning {
		t.Fatalf("adding a share changed the container: %+v", got)
	}
	list, err := fx.m.Shares(ctx, "web")
	if err != nil || len(list.Shares) != 2 || list.Shares[0].Mounted || list.Shares[1].Mounted || list.Removed != 0 {
		t.Fatalf("%+v, %v", list, err)
	}

	if _, err := fx.m.Rebuild(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	_, c := fx.rt.only(t)
	got := hostMounts(c.spec)
	if len(got) != 2 ||
		got[0] != (runtime.Mount{Host: "/Users/me/data", Target: "/data"}) ||
		got[1] != (runtime.Mount{Host: "/Users/me/notes", Target: "/workspace/notes", ReadOnly: true}) {
		t.Fatalf("mounts: %+v", got)
	}
	// The Environment's own workspace is still its directory in the volume.
	if c.spec.Mounts[0].Target != "/workspace/web" || c.spec.Mounts[0].Volume == "" {
		t.Errorf("workspace mount: %+v", c.spec.Mounts[0])
	}
	list, _ = fx.m.Shares(ctx, "web")
	if !list.Shares[0].Mounted || !list.Shares[1].Mounted {
		t.Errorf("after a rebuild: %+v", list)
	}

	// Removed: gone from the list, and still in the container until the next one.
	s, err = fx.m.ShareRemove(ctx, "web", "/data")
	if err != nil || s.HostPath != "/Users/me/data" || !s.Mounted {
		t.Fatalf("%+v, %v", s, err)
	}
	if list, _ = fx.m.Shares(ctx, "web"); len(list.Shares) != 1 || list.Removed != 1 {
		t.Errorf("after a removal: %+v", list)
	}
	if _, err := fx.m.Rebuild(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	_, c = fx.rt.only(t)
	if got := hostMounts(c.spec); len(got) != 1 || got[0].Target != "/workspace/notes" {
		t.Errorf("mounts after the removal: %+v", got)
	}
	if list, _ = fx.m.Shares(ctx, "web"); list.Removed != 0 {
		t.Errorf("%+v", list)
	}
	if _, err := fx.m.ShareRemove(ctx, "web", "/data"); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("removing it again: %v", err)
	}
}

func TestHostFolderAsTheWorkspace(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	s, err := fx.m.ShareAdd(ctx, "web", api.AddShare{HostPath: "/Users/me/web", Workspace: true})
	want := api.Share{HostPath: "/Users/me/web", Target: "/workspace/web", Workspace: true}
	if err != nil || s != want {
		t.Fatalf("%+v, %v; want %+v", s, err, want)
	}
	if _, err := fx.m.ShareAdd(ctx, "web", api.AddShare{HostPath: "/Users/me/other", Workspace: true}); !errors.Is(err, api.ErrConflict) {
		t.Errorf("a second workspace: %v", err)
	}
	if _, err := fx.m.ShareAdd(ctx, "web", api.AddShare{HostPath: "/Users/me/other", Workspace: true, Target: "/x"}); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("a workspace with a path: %v", err)
	}
	if _, err := fx.m.Rebuild(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	_, c := fx.rt.only(t)
	n := 0
	for _, m := range c.spec.Mounts {
		if m.Target == "/workspace/web" {
			n++
			if m != (runtime.Mount{Host: "/Users/me/web", Target: "/workspace/web"}) {
				t.Errorf("workspace mount: %+v", m)
			}
		}
	}
	if n != 1 {
		t.Errorf("%d mounts at the workspace", n)
	}
	if _, err := fx.m.ShareRemove(ctx, "web", "/workspace/web"); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.m.Rebuild(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	_, c = fx.rt.only(t)
	if len(hostMounts(c.spec)) != 0 || c.spec.Mounts[0].Volume == "" {
		t.Errorf("the environment's own workspace did not come back: %+v", c.spec.Mounts)
	}
}

func TestSharesThatAreRefused(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	if _, err := fx.m.ShareAdd(ctx, "web", api.AddShare{HostPath: "/Users/me/a", Target: "/data"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		req  api.AddShare
		kind error
		say  string
	}{
		{api.AddShare{HostPath: "relative"}, api.ErrInvalid, "absolute"},
		{api.AddShare{HostPath: "/a/../b"}, api.ErrInvalid, "/b"},
		{api.AddShare{HostPath: "/a\x1b[2J"}, api.ErrInvalid, "not text"},
		{api.AddShare{HostPath: "/"}, api.ErrInvalid, "controls Docker"},
		{api.AddShare{HostPath: "/var/run"}, api.ErrInvalid, "controls Docker"},
		{api.AddShare{HostPath: "/run/user/1000"}, api.ErrInvalid, "controls Docker"},
		{api.AddShare{HostPath: "/home/me/docker.sock"}, api.ErrInvalid, "controls Docker"},
		{api.AddShare{HostPath: "/var/lib/docker/volumes"}, api.ErrInvalid, "controls Docker"},
		{api.AddShare{HostPath: "/Users/me/web"}, api.ErrInvalid, "--workspace"},
		{api.AddShare{HostPath: "/h", Target: "data"}, api.ErrInvalid, "absolute"},
		{api.AddShare{HostPath: "/h", Target: "/"}, api.ErrInvalid, "would cover"},
		{api.AddShare{HostPath: "/h", Target: "/workspace"}, api.ErrInvalid, "would cover"},
		{api.AddShare{HostPath: "/h", Target: "/workspace/web/sub"}, api.ErrInvalid, "inside"},
		{api.AddShare{HostPath: "/h", Target: HomeDir + "/.ssh"}, api.ErrInvalid, "home directory"},
		{api.AddShare{HostPath: "/h", Target: "/opt"}, api.ErrInvalid, "would cover"},
		{api.AddShare{HostPath: "/h", Target: RunDir}, api.ErrInvalid, "Habitat's own"},
		{api.AddShare{HostPath: "/h", Target: "/opt/agent-state/claude-code/x"}, api.ErrInvalid, "Claude Code"},
		{api.AddShare{HostPath: "/h", Target: "/etc/ssl"}, api.ErrInvalid, "system"},
		{api.AddShare{HostPath: "/h", Target: "/usr"}, api.ErrInvalid, "system"},
		{api.AddShare{HostPath: "/h", Target: "/data"}, api.ErrConflict, "already shared"},
		{api.AddShare{HostPath: "/h", Target: "/data/sub"}, api.ErrConflict, "inside one another"},
		{api.AddShare{HostPath: "/h", Target: "/x", Write: true, ReadOnly: true}, api.ErrInvalid, "not both"},
	} {
		_, err := fx.m.ShareAdd(ctx, "web", c.req)
		if !errors.Is(err, c.kind) || !strings.Contains(err.Error(), c.say) {
			t.Errorf("%+v: %v", c.req, err)
		}
	}
	if list, _ := fx.m.Shares(ctx, "web"); len(list.Shares) != 1 {
		t.Errorf("a refused share was recorded: %+v", list)
	}
	if _, err := fx.m.ShareAdd(ctx, "nobody", api.AddShare{HostPath: "/h"}); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("unknown environment: %v", err)
	}
	if _, err := fx.m.Shares(ctx, "nobody"); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("unknown environment: %v", err)
	}
}

// A share on record that the rules no longer allow is not mounted: the
// Environment does not start until it is removed, and a running container
// is left alone.
func TestRecordedShareIsCheckedAgain(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	if err := fx.st.InsertShare(ctx, &store.Share{EnvironmentID: e.ID, HostPath: "/var/run", Target: "/x"}); err != nil {
		t.Fatal(err)
	}
	_, err := fx.m.Rebuild(ctx, "web")
	if err == nil || !strings.Contains(err.Error(), "habitat share remove web /x") {
		t.Fatalf("%v", err)
	}
	if got, _ := fx.m.Get(ctx, "web"); got.Phase != PhaseRunning || got.ContainerID != e.ContainerID {
		t.Errorf("the running container was not kept: %+v", got)
	}
}

func TestDeleteTakesTheSharesAlong(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	if _, err := fx.m.ShareAdd(ctx, "web", api.AddShare{HostPath: "/Users/me/a"}); err != nil {
		t.Fatal(err)
	}
	if err := fx.m.Delete(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	if rows, _ := fx.st.Shares(ctx, e.ID); len(rows) != 0 {
		t.Errorf("%+v", rows)
	}
}

func TestShareHint(t *testing.T) {
	with := runtime.ContainerSpec{Mounts: []runtime.Mount{{Host: "/h", Target: "/t"}}}
	err := errors.New(`invalid mount config for type "bind": bind source path does not exist: /h`)
	if got := shareHint("web", with, err); !strings.Contains(got.Error(), "habitat share list web") || !errors.Is(got, err) {
		t.Errorf("%v", got)
	}
	if got := shareHint("web", runtime.ContainerSpec{}, err); got != err {
		t.Errorf("without shares: %v", got)
	}
	other := errors.New("no space left on device")
	if got := shareHint("web", with, other); got != other {
		t.Errorf("another reason: %v", got)
	}
}

// When Docker does not say what a container has mounted, the answer is
// "unknown", never "not mounted": a share that was taken back may still be
// open to the agent.
func TestMountStateIsUnknownWhenDockerDoesNotAnswer(t *testing.T) {
	for _, c := range []struct {
		name string
		fail func(*fakeRuntime, error)
	}{
		{"list", func(rt *fakeRuntime, err error) { rt.failList = err }},
		{"state", func(rt *fakeRuntime, err error) { rt.failState = err }},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := setup(t)
			fx.create(t, "name: web")
			for _, target := range []string{"/a", "/b"} {
				if _, err := fx.m.ShareAdd(ctx, "web", api.AddShare{HostPath: "/Users/me" + target, Target: target}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := fx.m.Rebuild(ctx, "web"); err != nil {
				t.Fatal(err)
			}
			c.fail(fx.rt, errors.New("docker is down"))
			list, err := fx.m.Shares(ctx, "web")
			if err != nil || !list.Unknown || !list.Shares[0].Unknown || list.Removed != 0 {
				t.Fatalf("%+v, %v", list, err)
			}
			// The share is still taken off the record, and the answer does
			// not say that the container is without it.
			s, err := fx.m.ShareRemove(ctx, "web", "/a")
			if err != nil || !s.Unknown {
				t.Fatalf("%+v, %v", s, err)
			}
			if s, err = fx.m.ShareAdd(ctx, "web", api.AddShare{HostPath: "/Users/me/c", Target: "/c"}); err != nil || !s.Unknown {
				t.Fatalf("%+v, %v", s, err)
			}
			c.fail(fx.rt, nil)
			list, err = fx.m.Shares(ctx, "web")
			if err != nil || list.Unknown || list.Removed != 1 || len(list.Shares) != 2 || !list.Shares[0].Mounted || list.Shares[1].Mounted {
				t.Fatalf("once Docker answers: %+v, %v", list, err)
			}
		})
	}
}

// What is mounted is what Docker says, also when the recorded phase is behind.
func TestMountStateDoesNotGoByTheRecordedPhase(t *testing.T) {
	fx := setup(t)
	e := fx.create(t, "name: web")
	if _, err := fx.m.ShareAdd(ctx, "web", api.AddShare{HostPath: "/Users/me/a", Target: "/a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.m.Rebuild(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	row, err := fx.st.Environment(ctx, e.ID)
	if err != nil {
		t.Fatal(err)
	}
	row.Phase, row.LastError = PhaseFailed, "recorded wrongly"
	if err := fx.st.UpdateEnvironment(ctx, &row); err != nil {
		t.Fatal(err)
	}
	s, err := fx.m.ShareRemove(ctx, "web", "/a")
	if err != nil || !s.Mounted || s.Unknown {
		t.Fatalf("%+v, %v", s, err)
	}
}
