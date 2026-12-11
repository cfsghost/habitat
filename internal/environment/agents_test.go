package environment

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/claudecode"
	"github.com/cfsghost/habitat/internal/helper"
)

// install puts a version in the store the way a finished download leaves
// it. Downloading and verifying are tested in package claudecode.
func (fx *fixture) install(t *testing.T, version string) {
	t.Helper()
	dir := filepath.Join(fx.root, claudecode.StoreDir, version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, claudecode.Binary), []byte("x"), 0o555)
	rec := fmt.Sprintf(`{"version":%q,"platform":"linux-test","checksum":"c","size":1,"installedAt":"2026-01-01T00:00:00Z"}`, version)
	if err := os.WriteFile(filepath.Join(dir, "release.json"), []byte(rec), 0o444); err != nil {
		t.Fatal(err)
	}
}

func TestAgentSession(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: plain")
	fx.create(t, `
name: pinned
agents:
  - type: claude-code
    version: 2.1.100
    permissionMode: acceptEdits
    model: opus
    args: ["--verbose"]
`)
	claude := api.SessionRequest{Agent: AgentClaudeCode}

	// Nothing installed: the error says what to do, and nothing is started.
	if _, err := fx.m.SessionStart(ctx, "plain", claude); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "habitat agent install") {
		t.Fatalf("%v", err)
	}
	fx.install(t, "2.1.200")
	if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.200"); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.m.SessionStart(ctx, "pinned", claude); !errors.Is(err, api.ErrNotFound) || !strings.Contains(err.Error(), "habitat agent install 2.1.100") {
		t.Fatalf("%v", err)
	}
	if len(fx.hp.started) != 0 {
		t.Fatalf("started: %+v", fx.hp.started)
	}

	// Without an entry in the manifest: the default version, no settings.
	s, err := fx.m.SessionStart(ctx, "plain", api.SessionRequest{Agent: AgentClaudeCode, Argv: []string{"--continue"}})
	if err != nil || s.Kind != AgentClaudeCode {
		t.Fatalf("%+v, %v", s, err)
	}
	got := fx.hp.started[0]
	if want := []string{"/opt/agents/claude-code/2.1.200/claude", "--continue"}; !reflect.DeepEqual(got.Argv, want) {
		t.Errorf("argv %q", got.Argv)
	}
	// The program never tries to replace itself.
	if got.Kind != AgentClaudeCode || got.Env["DISABLE_UPDATES"] != "1" || got.Env["DISABLE_AUTOUPDATER"] != "1" || len(got.Env) != 2 {
		t.Errorf("%+v", got)
	}

	// With one: its version and settings, then this start's arguments.
	fx.install(t, "2.1.100")
	if _, err := fx.m.SessionStart(ctx, "pinned", api.SessionRequest{Agent: AgentClaudeCode, Argv: []string{"--continue"}}); err != nil {
		t.Fatal(err)
	}
	want := []string{"/opt/agents/claude-code/2.1.100/claude", "--permission-mode", "acceptEdits", "--model", "opus", "--verbose", "--continue"}
	if got := fx.hp.started[1].Argv; !reflect.DeepEqual(got, want) {
		t.Errorf("argv %q", got)
	}

	if _, err := fx.m.SessionStart(ctx, "plain", api.SessionRequest{Agent: "codex"}); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("%v", err)
	}
	if _, err := fx.m.SessionStart(ctx, "plain", api.SessionRequest{Agent: AgentClaudeCode, Argv: make([]string, MaxAgentArgs+1)}); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("%v", err)
	}

	// A version stays while it runs anywhere, however it was started: what
	// counts is the programs of the container's processes, not the sessions.
	if _, err := fx.m.SessionRemove(ctx, "pinned", "1"); err != nil {
		t.Fatal(err)
	}
	fx.hp.result = helper.ExecResult{Stdout: []byte("/usr/bin/bash\n/opt/agents/claude-code/2.1.100/claude\n")}
	if err := fx.m.AgentRemove(ctx, AgentClaudeCode, "2.1.100"); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "is running in an environment") {
		t.Errorf("removed a version in use: %v", err)
	}
	if got := fx.hp.execs[len(fx.hp.execs)-1]; len(got.Argv) != 3 || got.Argv[0] != "/bin/sh" {
		t.Errorf("asked with %q", got.Argv)
	}
	// Another version running, or a name that only starts the same, is not it.
	fx.install(t, "2.1.10")
	if err := fx.m.AgentRemove(ctx, AgentClaudeCode, "2.1.10"); err != nil {
		t.Errorf("%v", err)
	}
	// The default stays, and is not even asked about.
	asked := len(fx.hp.execs)
	if err := fx.m.AgentRemove(ctx, AgentClaudeCode, "2.1.200"); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "default") || len(fx.hp.execs) != asked {
		t.Errorf("removed the default: %v", err)
	}
	// An Environment that cannot be asked, or whose answer is not whole,
	// counts as using it.
	for name, set := range map[string]func(){
		"silent":    func() { fx.hp.silent = true },
		"failed":    func() { fx.hp.result = helper.ExecResult{ExitCode: 1} },
		"timed out": func() { fx.hp.result = helper.ExecResult{TimedOut: true} },
		"truncated": func() { fx.hp.result = helper.ExecResult{StdoutTruncated: true} },
	} {
		set()
		if err := fx.m.AgentRemove(ctx, AgentClaudeCode, "2.1.100"); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "cannot tell") {
			t.Errorf("%s: removed without knowing: %v", name, err)
		}
		fx.hp.silent, fx.hp.result = false, helper.ExecResult{}
	}
	fx.hp.result = helper.ExecResult{Stdout: []byte("/usr/bin/bash\n")}
	if err := fx.m.AgentRemove(ctx, AgentClaudeCode, "2.1.100"); err != nil {
		t.Fatal(err)
	}
	list, err := fx.m.AgentVersions(ctx, AgentClaudeCode)
	if err != nil || len(list) != 1 || list[0].Version != "2.1.200" || !list[0].Default {
		t.Errorf("%+v, %v", list, err)
	}
	if err := fx.m.AgentRemove(ctx, AgentClaudeCode, "2.1.100"); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("%v", err)
	}
	if _, err := fx.m.AgentVersions(ctx, "codex"); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("%v", err)
	}
}

// A container made before agents were mounted cannot see the program. The
// user is told to rebuild it instead of getting "no such file" from inside.
func TestAgentSessionNeedsTheMount(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: old")
	fx.install(t, "2.1.200")
	if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.200"); err != nil {
		t.Fatal(err)
	}
	fx.rt.mu.Lock()
	for _, c := range fx.rt.containers {
		delete(c.spec.Labels, LabelAgents)
	}
	fx.rt.mu.Unlock()
	_, err := fx.m.SessionStart(ctx, "old", api.SessionRequest{Agent: AgentClaudeCode})
	if !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "habitat env rebuild old") || len(fx.hp.started) != 0 {
		t.Fatalf("%v", err)
	}
	if _, err := fx.m.Rebuild(ctx, "old"); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.m.SessionStart(ctx, "old", api.SessionRequest{Agent: AgentClaudeCode}); err != nil {
		t.Fatal(err)
	}
}

// Removing a version that is busy, here being downloaded, waits for that
// version alone: sessions of other versions start meanwhile.
func TestAgentRemoveWaitsForItsVersionOnly(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	fx.install(t, "2.1.200")
	fx.install(t, "2.1.300")
	if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.200"); err != nil {
		t.Fatal(err)
	}
	// A source that never answers keeps the install of 2.1.300 going. Its
	// installation is made incomplete first, so that there is one to do.
	os.Remove(filepath.Join(fx.root, claudecode.StoreDir, "2.1.300", claudecode.Binary))
	reached, release := make(chan struct{}, 1), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	cc := fx.m.cfg.ClaudeCode
	cc.Source, cc.HTTP = srv.URL, srv.Client()
	installed := make(chan error, 1)
	go func() {
		_, err := fx.m.AgentInstall(ctx, AgentClaudeCode, api.InstallAgent{Version: "2.1.300"})
		installed <- err
	}()
	<-reached

	removed := make(chan error, 1)
	short, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	go func() { removed <- fx.m.AgentRemove(short, AgentClaudeCode, "2.1.300") }()
	time.Sleep(100 * time.Millisecond) // the removal is waiting by now

	done := make(chan error, 1)
	go func() {
		_, err := fx.m.SessionStart(ctx, "web", api.SessionRequest{Agent: AgentClaudeCode})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("a session of another version waits for the removal")
	}
	if err := <-removed; !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%v", err)
	}
	close(release)
	if err := <-installed; err == nil {
		t.Error("installed from a source that has nothing")
	}
}
