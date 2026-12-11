package environment

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/helper"
	"github.com/cfsghost/habitat/internal/runtime"
	"github.com/cfsghost/habitat/internal/stream"
)

func (fx *fixture) utilities(t *testing.T) []*fakeContainer {
	t.Helper()
	fx.rt.mu.Lock()
	defer fx.rt.mu.Unlock()
	var out []*fakeContainer
	for _, c := range fx.rt.containers {
		if c.spec.Labels[LabelRole] == RoleUtility {
			out = append(out, c)
		}
	}
	return out
}

func (fx *fixture) leftovers(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(fx.root, utilityDir))
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestLoginStatus(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")

	// Without Claude Code there is nothing to ask.
	if _, err := fx.m.AgentLoginStatus(ctx, AgentClaudeCode); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "habitat agent install") {
		t.Fatalf("%v", err)
	}
	if _, err := fx.m.AgentLoginStatus(ctx, "codex"); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("%v", err)
	}
	fx.install(t, "2.1.200")
	if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.200"); err != nil {
		t.Fatal(err)
	}

	// What Claude Code prints also says whose account it is. That part is
	// not passed on.
	fx.hp.result = helper.ExecResult{Stdout: []byte(`{"loggedIn": true, "authMethod": "claude.ai", "email": "someone@example.com",
		"orgName": "Example", "subscriptionType": "max", "loginExpiresAt": "2027-01-08T22:47:45.505Z"}`)}
	l, err := fx.m.AgentLoginStatus(ctx, AgentClaudeCode)
	want := api.Login{Agent: AgentClaudeCode, LoggedIn: true, Method: "claude.ai", Subscription: "max", ExpiresAt: "2027-01-08T22:47:45Z"}
	if err != nil || l != want {
		t.Fatalf("%+v, %v", l, err)
	}
	if got := fx.hp.execs[len(fx.hp.execs)-1].Argv; !reflect.DeepEqual(got, []string{"/opt/agents/claude-code/2.1.200/claude", "auth", "status"}) {
		t.Errorf("asked with %q", got)
	}
	// The container it ran in is gone, and so is its directory.
	if len(fx.utilities(t)) != 0 || fx.rt.count() != 1 || fx.leftovers(t) != 0 {
		t.Errorf("left behind: %d containers, %d directories", fx.rt.count(), fx.leftovers(t))
	}

	// Not signed in: Claude Code exits with 1, which is an answer.
	fx.hp.result = helper.ExecResult{ExitCode: 1, Stdout: []byte(`{"loggedIn": false, "authMethod": "none"}`)}
	if l, err := fx.m.AgentLoginStatus(ctx, AgentClaudeCode); err != nil || l.LoggedIn || l.ExpiresAt != "" {
		t.Fatalf("%+v, %v", l, err)
	}
	// Anything else is not an answer, and is not guessed at.
	for name, res := range map[string]helper.ExecResult{
		"nothing":   {ExitCode: 1, Stderr: []byte("claude: \x1b[31mbroken")},
		"timed out": {TimedOut: true, Stdout: []byte(`{"loggedIn": true}`)},
		"cut short": {StdoutTruncated: true, Stdout: []byte(`{"loggedIn": true}`)},
	} {
		fx.hp.result = res
		if _, err := fx.m.AgentLoginStatus(ctx, AgentClaudeCode); err == nil || strings.Contains(err.Error(), "\x1b") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(fx.utilities(t)) != 0 || fx.leftovers(t) != 0 {
		t.Error("a failed question left its container behind")
	}
}

func TestLogin(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	fx.install(t, "2.1.200")
	fx.install(t, "2.1.300")
	if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.200"); err != nil {
		t.Fatal(err)
	}
	conn, err := fx.m.AgentLogin(ctx, AgentClaudeCode, api.LoginRequest{Term: "xterm\x1b", Rows: 30, Cols: 100})
	if err != nil {
		t.Fatal(err)
	}
	got := fx.hp.started[0]
	if !reflect.DeepEqual(got.Argv, []string{"/opt/agents/claude-code/2.1.200/claude", "auth", "login"}) ||
		got.Kind != SessionLogin || got.Term != "" || got.Rows != 30 || got.Cols != 100 {
		t.Errorf("%+v", got)
	}

	us := fx.utilities(t)
	if len(us) != 1 {
		t.Fatalf("utility containers: %d", len(us))
	}
	s := us[0].spec
	// The helper is its main process, as the Environments' user, and it has
	// the helper, the agent programs and the configuration directory. No
	// Environment's data is in it.
	if s.Image != "base:test" || s.Entrypoint[0] != "/opt/habitat/helper" || s.User == "" || !s.Init || s.Network != "habitat" ||
		s.Env["CLAUDE_CONFIG_DIR"] != "/opt/agent-state/claude-code" || s.Labels[LabelAgentVersion] != "2.1.200" || s.Labels[LabelInstance] != "habitat" {
		t.Errorf("unexpected spec: %+v", s)
	}
	id := s.Labels[LabelUtility]
	want := map[string]runtime.Mount{
		"/run/habitat":                 {Subpath: "utility/" + id + "/run"},
		"/opt/habitat":                 {Subpath: "helper/" + fx.m.cfg.HelperBuild, ReadOnly: true},
		"/opt/agents/claude-code":      {Subpath: "agents/claude-code", ReadOnly: true},
		"/opt/agent-state/claude-code": {Subpath: "agent-state/claude-code"},
	}
	if len(s.Mounts) != len(want) {
		t.Fatalf("mounts: %+v", s.Mounts)
	}
	for _, m := range s.Mounts {
		w, ok := want[m.Target]
		if !ok || m.Subpath != w.Subpath || m.ReadOnly != w.ReadOnly || !m.NoCopy || strings.HasPrefix(m.Subpath, "environments/") {
			t.Errorf("unexpected mount: %+v", m)
		}
		if fi, err := os.Stat(filepath.Join(fx.root, m.Subpath)); err != nil || !fi.IsDir() {
			t.Errorf("mounted directory %s missing: %v", m.Subpath, err)
		}
	}

	// One login at a time.
	if _, err := fx.m.AgentLogin(ctx, AgentClaudeCode, api.LoginRequest{}); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "already in progress") {
		t.Errorf("%v", err)
	}
	// The version it runs stays for as long as it does, and it is not taken
	// for something to clear away.
	if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.300"); err != nil {
		t.Fatal(err)
	}
	fx.hp.result = helper.ExecResult{Stdout: []byte("/usr/bin/bash\n")}
	if err := fx.m.AgentRemove(ctx, AgentClaudeCode, "2.1.200"); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "login") {
		t.Errorf("removed the version a login runs: %v", err)
	}
	fx.m.Reconcile(ctx)
	if len(fx.utilities(t)) != 1 {
		t.Fatal("a running login was cleared away")
	}

	// What the user types reaches the command, and what it prints comes back.
	go fx.hp.far.Send(ctx, stream.Frame{Type: stream.Output, Data: []byte("Paste code here")})
	if f, err := conn.Recv(ctx); err != nil || string(f.Data) != "Paste code here" {
		t.Fatalf("%+v, %v", f, err)
	}

	// Closing the connection ends everything, however the login went.
	conn.Close()
	conn.Close()
	if len(fx.utilities(t)) != 0 || fx.leftovers(t) != 0 {
		t.Error("the login's container outlived it")
	}
	if err := fx.m.AgentRemove(ctx, AgentClaudeCode, "2.1.200"); err != nil {
		t.Errorf("%v", err)
	}
	conn, err = fx.m.AgentLogin(ctx, AgentClaudeCode, api.LoginRequest{})
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()

	// A helper that does not come up: nothing stays, and the next try is free.
	fx.hp.silent = true
	if _, err := fx.m.AgentLogin(ctx, AgentClaudeCode, api.LoginRequest{}); err == nil {
		t.Fatal("logged in without a helper")
	}
	fx.hp.silent = false
	if len(fx.utilities(t)) != 0 || fx.leftovers(t) != 0 {
		t.Error("a failed start left its container behind")
	}
	if err := fx.m.AgentLogout(ctx, AgentClaudeCode); err != nil {
		t.Fatal(err)
	}
	if got := fx.hp.execs[len(fx.hp.execs)-1].Argv; !reflect.DeepEqual(got, []string{"/opt/agents/claude-code/2.1.300/claude", "auth", "logout"}) {
		t.Errorf("asked with %q", got)
	}
	fx.hp.result = helper.ExecResult{ExitCode: 1, Stderr: []byte("no")}
	if err := fx.m.AgentLogout(ctx, AgentClaudeCode); err == nil {
		t.Error("a failed logout was reported as done")
	}
}

// A Habitat that stopped in the middle of a login leaves a container and a
// directory. The next one clears them, and nothing else.
func TestUtilityLeftoversAreCleared(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	os.MkdirAll(filepath.Join(fx.root, utilityDir, "old", "run"), 0o700)
	for _, instance := range []string{"habitat", "another"} {
		id, err := fx.rt.CreateContainer(ctx, runtime.ContainerSpec{
			Name:   instance + "-utility-old",
			Labels: map[string]string{LabelRole: RoleUtility, LabelInstance: instance, LabelUtility: "old"},
		})
		if err != nil {
			t.Fatal(err)
		}
		fx.rt.StartContainer(ctx, id)
	}
	fx.m.Reconcile(ctx)
	us := fx.utilities(t)
	if len(us) != 1 || us[0].spec.Labels[LabelInstance] != "another" || fx.leftovers(t) != 0 {
		t.Errorf("%d utility containers, %d directories", len(us), fx.leftovers(t))
	}
	if e, err := fx.m.Get(ctx, "web"); err != nil || e.Phase != PhaseRunning {
		t.Errorf("%+v, %v", e, err)
	}
}

// A container that could not be removed keeps its directory, which it still
// mounts, and is removed at the next occasion.
func TestUtilityRemovalIsRetried(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	fx.install(t, "2.1.200")
	fx.install(t, "2.1.300")
	if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.200"); err != nil {
		t.Fatal(err)
	}
	fx.hp.result = helper.ExecResult{ExitCode: 1, Stdout: []byte(`{"loggedIn": false}`)}
	fx.rt.failRemove = errors.New("docker does not answer")
	if _, err := fx.m.AgentLoginStatus(ctx, AgentClaudeCode); err != nil {
		t.Fatal(err)
	}
	if len(fx.utilities(t)) != 1 || fx.leftovers(t) != 1 {
		t.Fatalf("%d containers, %d directories", len(fx.utilities(t)), fx.leftovers(t))
	}
	// Still failing: nothing is given up.
	fx.m.Reconcile(ctx)
	if len(fx.utilities(t)) != 1 || fx.leftovers(t) != 1 {
		t.Fatalf("%d containers, %d directories", len(fx.utilities(t)), fx.leftovers(t))
	}
	// Docker is back. The version is not held by a container nobody uses.
	fx.rt.failRemove = nil
	if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.300"); err != nil {
		t.Fatal(err)
	}
	fx.hp.result = helper.ExecResult{}
	if err := fx.m.AgentRemove(ctx, AgentClaudeCode, "2.1.200"); err != nil {
		t.Fatal(err)
	}
	if len(fx.utilities(t)) != 0 || fx.leftovers(t) != 0 {
		t.Errorf("%d containers, %d directories", len(fx.utilities(t)), fx.leftovers(t))
	}
}
