package environment

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/store"
)

func (fx *fixture) home(t *testing.T, env string) string {
	t.Helper()
	e, err := fx.st.EnvironmentByName(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(fx.m.dir(e.ID), "home")
}

func (fx *fixture) profile(t *testing.T, name string, req api.ProfileChange) {
	t.Helper()
	req.Create = true
	if _, err := fx.m.ProfileChange(ctx, name, req); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, p string) (string, os.FileMode) {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(p)
	return string(b), fi.Mode().Perm()
}

var github = api.ProfileChange{
	Files: []api.ProfileFile{
		{Path: ".ssh/id_ed25519", Mode: 0o600, Content: []byte("private key")},
		{Path: ".gitconfig", Mode: 0o644, Content: []byte("[user]\n\tname = dev\n")},
	},
	Vars: map[string]string{"GITHUB_TOKEN": "ghp_x"},
}

func TestProfileAppliedAtCreate(t *testing.T) {
	fx := setup(t)
	fx.profile(t, "github", github)
	fx.profile(t, "npm", api.ProfileChange{
		Files: []api.ProfileFile{{Path: ".npmrc", Mode: 0o600, Content: []byte("//registry/:_authToken=n")}},
		Vars:  map[string]string{"NPM_TOKEN": "n", "GITHUB_TOKEN": "from npm"},
	})
	e := fx.create(t, "name: web\nprofiles: [github, npm]\n")
	if len(e.Warnings) != 0 || !slices.Equal(e.Profiles, []string{"github", "npm"}) {
		t.Fatalf("%+v", e)
	}
	home := fx.home(t, "web")
	if s, m := readFile(t, filepath.Join(home, ".ssh/id_ed25519")); s != "private key" || m != 0o600 {
		t.Errorf("key: %q %v", s, m)
	}
	if fi, _ := os.Stat(filepath.Join(home, ".ssh")); fi.Mode().Perm() != 0o700 {
		t.Errorf(".ssh is %v", fi.Mode())
	}
	if s, _ := readFile(t, filepath.Join(home, ".npmrc")); !strings.Contains(s, "_authToken") {
		t.Errorf(".npmrc: %q", s)
	}
	// The later profile wins.
	vars, _ := fx.st.EnvironmentVars(ctx, e.ID)
	if vars["GITHUB_TOKEN"] != "from npm" || vars["NPM_TOKEN"] != "n" {
		t.Errorf("vars = %v", vars)
	}

	// They reach sessions and commands, under what Habitat sets.
	if _, err := fx.m.SessionStart(ctx, "web", api.SessionRequest{}); err != nil {
		t.Fatal(err)
	}
	if env := fx.hp.started[0].Env; env["NPM_TOKEN"] != "n" {
		t.Errorf("session env = %v", env)
	}
	if _, err := fx.m.Exec(ctx, "web", api.ExecRequest{Argv: []string{"true"}}); err != nil {
		t.Fatal(err)
	}
	if env := fx.hp.execs[len(fx.hp.execs)-1].Env; env["GITHUB_TOKEN"] != "from npm" {
		t.Errorf("exec env = %v", env)
	}
	own, err := fx.m.processEnv(ctx, fx.mustGet(t, "web"), map[string]string{"NPM_TOKEN": "habitat's"})
	if err != nil || own["NPM_TOKEN"] != "habitat's" {
		t.Errorf("what Habitat sets must win: %v, %v", own, err)
	}
}

func (fx *fixture) mustGet(t *testing.T, name string) *store.Environment {
	t.Helper()
	e, err := fx.st.EnvironmentByName(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	return &e
}

func TestCreateWithAMissingProfileMakesNothing(t *testing.T) {
	fx := setup(t)
	if _, err := fx.m.Create(ctx, []byte("name: web\nprofiles: [nope]\n")); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if list, _ := fx.m.List(ctx); len(list) != 0 || fx.rt.count() != 0 {
		t.Errorf("left behind: %+v", list)
	}
}

func TestProfileApplyConflicts(t *testing.T) {
	fx := setup(t)
	fx.profile(t, "github", github)
	fx.create(t, "name: web")
	home := fx.home(t, "web")
	os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("mine"), 0o644)
	if _, err := fx.m.VarsChange(ctx, "web", api.ChangeVars{Set: map[string]string{"GITHUB_TOKEN": "mine"}}); err != nil {
		t.Fatal(err)
	}

	_, err := fx.m.ProfileApply(ctx, "web", api.ApplyProfile{Profile: "github"})
	if !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), ".gitconfig differs") || !strings.Contains(err.Error(), "GITHUB_TOKEN") {
		t.Fatalf("err = %v", err)
	}
	// Nothing was changed: not even the file that was not in the way.
	if _, err := os.Stat(filepath.Join(home, ".ssh/id_ed25519")); !os.IsNotExist(err) {
		t.Errorf("written although refused: %v", err)
	}
	if s, _ := readFile(t, filepath.Join(home, ".gitconfig")); s != "mine" {
		t.Errorf(".gitconfig = %q", s)
	}

	res, err := fx.m.ProfileApply(ctx, "web", api.ApplyProfile{Profile: "github", Force: true})
	if err != nil || len(res.Written) != 2 || !slices.Equal(res.Vars, []string{"GITHUB_TOKEN"}) {
		t.Fatalf("%+v, %v", res, err)
	}
	if s, _ := readFile(t, filepath.Join(home, ".gitconfig")); !strings.Contains(s, "name = dev") {
		t.Errorf(".gitconfig = %q", s)
	}
	// Again: all of it is there already.
	res, err = fx.m.ProfileApply(ctx, "web", api.ApplyProfile{Profile: "github"})
	if err != nil || len(res.Written) != 0 || len(res.Unchanged) != 2 || len(res.Vars) != 0 {
		t.Fatalf("%+v, %v", res, err)
	}
	// A folder in the way is not replaced, even with force.
	os.Remove(filepath.Join(home, ".gitconfig"))
	os.Mkdir(filepath.Join(home, ".gitconfig"), 0o755)
	if _, err := fx.m.ProfileApply(ctx, "web", api.ApplyProfile{Profile: "github", Force: true}); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "is a folder") {
		t.Errorf("err = %v", err)
	}
	// Changing the profile does not change the environment.
	fx.m.ProfileChange(ctx, "github", api.ProfileChange{Vars: map[string]string{"GITHUB_TOKEN": "new"}})
	if vars, _ := fx.st.EnvironmentVars(ctx, fx.mustGet(t, "web").ID); vars["GITHUB_TOKEN"] != "ghp_x" {
		t.Errorf("vars = %v", vars)
	}
}

func TestProfileApplyDoesNotFollowLinks(t *testing.T) {
	fx := setup(t)
	fx.profile(t, "github", github)
	fx.create(t, "name: web")
	home := fx.home(t, "web")
	outside := t.TempDir()
	target := filepath.Join(outside, "gitconfig")
	os.WriteFile(target, []byte("outside"), 0o644)

	// A link in place of a file is replaced, not written through.
	os.Symlink(target, filepath.Join(home, ".gitconfig"))
	if _, err := fx.m.ProfileApply(ctx, "web", api.ApplyProfile{Profile: "github"}); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("err = %v", err)
	}
	if _, err := fx.m.ProfileApply(ctx, "web", api.ApplyProfile{Profile: "github", Force: true}); err != nil {
		t.Fatal(err)
	}
	if s, _ := readFile(t, target); s != "outside" {
		t.Errorf("written through the link: %q", s)
	}
	if fi, _ := os.Lstat(filepath.Join(home, ".gitconfig")); !fi.Mode().IsRegular() {
		t.Errorf(".gitconfig is %v", fi.Mode())
	}

	// A link in place of a folder leads nowhere.
	os.RemoveAll(filepath.Join(home, ".ssh"))
	os.Symlink(outside, filepath.Join(home, ".ssh"))
	if _, err := fx.m.ProfileApply(ctx, "web", api.ApplyProfile{Profile: "github", Force: true}); err == nil {
		t.Error("applied through a link to a folder outside HOME")
	}
	if _, err := os.Stat(filepath.Join(outside, "id_ed25519")); !os.IsNotExist(err) {
		t.Errorf("a file was written outside HOME: %v", err)
	}
}

func TestProfileApplyNeedsARunningEnvironment(t *testing.T) {
	fx := setup(t)
	fx.profile(t, "github", github)
	fx.profile(t, "vars", api.ProfileChange{Vars: map[string]string{"A": "1"}})
	fx.create(t, "name: web")
	if _, err := fx.m.Stop(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.m.ProfileApply(ctx, "web", api.ApplyProfile{Profile: "github"}); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "not running") {
		t.Errorf("err = %v", err)
	}
	if res, err := fx.m.ProfileApply(ctx, "web", api.ApplyProfile{Profile: "vars"}); err != nil || !slices.Equal(res.Vars, []string{"A"}) {
		t.Errorf("%+v, %v", res, err)
	}
}

func TestProfileCapture(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	home := fx.home(t, "web")
	os.MkdirAll(filepath.Join(home, ".config/gh"), 0o700)
	os.WriteFile(filepath.Join(home, ".config/gh/hosts.yml"), []byte("github.com: {}"), 0o600)
	os.Symlink("/etc/passwd", filepath.Join(home, ".config/gh/link"))
	if err := syscall.Mkfifo(filepath.Join(home, ".config/gh/pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[user]"), 0o644)
	fx.m.VarsChange(ctx, "web", api.ChangeVars{Set: map[string]string{"GITHUB_TOKEN": "t", "OTHER": "o"}})

	res, err := fx.m.ProfileCapture(ctx, "github", api.CaptureProfile{From: "web", Paths: []string{".config/gh/", ".gitconfig"}, Vars: []string{"GITHUB_TOKEN"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Taken, []string{".config/gh/hosts.yml", ".gitconfig"}) || len(res.Skipped) != 2 {
		t.Errorf("%+v", res)
	}
	p, err := fx.st.Profile(ctx, "github")
	if err != nil || len(p.Files) != 2 || p.Files[0].Mode != 0o600 || string(p.Files[0].Content) != "github.com: {}" || len(p.Vars) != 1 || p.Vars["GITHUB_TOKEN"] != "t" {
		t.Fatalf("%+v, %v", p, err)
	}

	// Into another environment, made from it.
	fx.create(t, "name: api\nprofiles: [github]\n")
	if s, _ := readFile(t, filepath.Join(fx.home(t, "api"), ".config/gh/hosts.yml")); s != "github.com: {}" {
		t.Errorf("hosts.yml = %q", s)
	}

	for name, req := range map[string]api.CaptureProfile{
		"claude":     {From: "web", Paths: []string{".claude"}},
		"outside":    {From: "web", Paths: []string{"../x"}},
		"missing":    {From: "web", Paths: []string{".nothing"}},
		"no var":     {From: "web", Vars: []string{"NOPE"}},
		"no env":     {From: "nope", Paths: []string{".gitconfig"}},
		"nothing":    {From: "web"},
		"top a link": {From: "web", Paths: []string{".config/gh/link"}},
	} {
		res, err := fx.m.ProfileCapture(ctx, "other", req)
		if name == "top a link" {
			if err != nil || len(res.Taken) != 0 || len(res.Skipped) != 1 {
				t.Errorf("%s: %+v, %v", name, res, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestProfileRules(t *testing.T) {
	fx := setup(t)
	for name, req := range map[string]api.ProfileChange{
		"claude dir":     {Files: []api.ProfileFile{{Path: ".claude/settings.json"}}},
		"claude json":    {Files: []api.ProfileFile{{Path: ".claude.json"}}},
		"absolute":       {Files: []api.ProfileFile{{Path: "/etc/x"}}},
		"dot dot":        {Files: []api.ProfileFile{{Path: "a/../../x"}}},
		"not clean":      {Files: []api.ProfileFile{{Path: "./x"}}},
		"too large":      {Files: []api.ProfileFile{{Path: "x", Content: make([]byte, api.MaxProfileFileSize+1)}}},
		"file as folder": {Files: []api.ProfileFile{{Path: "a"}, {Path: "a/b"}}},
		"PATH":           {Vars: map[string]string{"PATH": "/x"}},
		"oauth token":    {Vars: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "x"}},
		"api key":        {Vars: map[string]string{"ANTHROPIC_API_KEY": "x"}},
		"habitat":        {Vars: map[string]string{"HABITAT_X": "x"}},
		"bad name":       {Vars: map[string]string{"1X": "x"}},
		"nul":            {Vars: map[string]string{"X": "a\x00b"}},
	} {
		req.Create = true
		if _, err := fx.m.ProfileChange(ctx, "p", req); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := fx.m.ProfileChange(ctx, "Bad_Name", api.ProfileChange{Create: true}); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("profile name: %v", err)
	}
	fx.profile(t, "p", github)
	if _, err := fx.m.ProfileChange(ctx, "p", api.ProfileChange{Create: true}); !errors.Is(err, api.ErrConflict) {
		t.Errorf("second create: %v", err)
	}
	p, err := fx.m.ProfileChange(ctx, "p", api.ProfileChange{RemoveFiles: []string{".ssh"}, RemoveVars: []string{"GITHUB_TOKEN"}})
	if err != nil || len(p.Files) != 1 || p.Files[0].Path != ".gitconfig" || len(p.Vars) != 0 {
		t.Errorf("%+v, %v", p, err)
	}
	if _, err := fx.m.ProfileChange(ctx, "p", api.ProfileChange{RemoveFiles: []string{".ssh"}}); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("removing what is not there: %v", err)
	}
	if err := fx.m.ProfileDelete(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	if err := fx.m.ProfileDelete(ctx, "p"); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("second delete: %v", err)
	}
	if _, err := fx.m.Create(ctx, []byte("name: web\nprofiles: [a, a]\n")); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("a profile twice: %v", err)
	}
}

func TestVars(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	v, err := fx.m.VarsChange(ctx, "web", api.ChangeVars{Set: map[string]string{"B": "2", "A": "1"}})
	if err != nil || !slices.Equal(v.Names, []string{"A", "B"}) {
		t.Fatalf("%+v, %v", v, err)
	}
	if v, err = fx.m.VarsChange(ctx, "web", api.ChangeVars{Unset: []string{"B"}}); err != nil || !slices.Equal(v.Names, []string{"A"}) {
		t.Fatalf("%+v, %v", v, err)
	}
	if _, err := fx.m.VarsChange(ctx, "web", api.ChangeVars{Unset: []string{"B"}}); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("unset of what is not there: %v", err)
	}
	if _, err := fx.m.VarsChange(ctx, "web", api.ChangeVars{Set: map[string]string{"HOME": "/"}}); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("HOME: %v", err)
	}
	if v, err := fx.m.Vars(ctx, "web"); err != nil || !slices.Equal(v.Names, []string{"A"}) {
		t.Errorf("%+v, %v", v, err)
	}
	if _, err := fx.m.Vars(ctx, "nope"); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("missing environment: %v", err)
	}
	// Without variables nothing is sent.
	fx.create(t, "name: api")
	fx.m.SessionStart(ctx, "api", api.SessionRequest{})
	if env := fx.hp.started[len(fx.hp.started)-1].Env; env != nil {
		t.Errorf("env = %v", env)
	}
}

// What capture reads counts against the most a profile can hold as it is
// read, and nothing is kept when it is more.
func TestProfileCaptureStopsAtTheLimit(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: web")
	big := filepath.Join(fx.home(t, "web"), "big")
	os.MkdirAll(big, 0o700)
	for i := range api.MaxProfileSize>>20 + 1 {
		os.WriteFile(filepath.Join(big, fmt.Sprint(i)), make([]byte, api.MaxProfileFileSize), 0o600)
	}
	_, err := fx.m.ProfileCapture(ctx, "big", api.CaptureProfile{From: "web", Paths: []string{"big"}})
	if err == nil || !strings.Contains(err.Error(), "in all") {
		t.Fatalf("%v", err)
	}
	if _, err := fx.st.Profile(ctx, "big"); !errors.Is(err, store.ErrNoProfile) {
		t.Errorf("a profile was made: %v", err)
	}
}
