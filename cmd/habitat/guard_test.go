package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cfsghost/habitat/internal/api"
)

// The tests do not ask Docker: no folder is open to an environment unless a
// test says so.
func TestMain(m *testing.M) {
	writableFolders = func() ([]string, error) { return nil, nil }
	os.Exit(m.Run())
}

func openTo(t *testing.T, folders []string, err error) {
	t.Helper()
	old := writableFolders
	writableFolders = func() ([]string, error) { return folders, err }
	t.Cleanup(func() { writableFolders = old })
}

func profileFiles(t *testing.T, args []string) map[string]string {
	t.Helper()
	in, _, err := hostInput(args)
	if err != nil {
		t.Fatal(err)
	}
	var req api.ProfileChange
	if err := json.Unmarshal(in, &req); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range req.Files {
		got[f.Path] = string(f.Content)
	}
	return got
}

// A folder an environment can change is where an agent can put a link to
// any file of this computer: nothing is read through it.
func TestProfileRefusesWhatEnvironmentsCanChange(t *testing.T) {
	home, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("HOME", home)
	shared := filepath.Join(home, "work")
	os.MkdirAll(filepath.Join(shared, "proj"), 0o755)
	os.MkdirAll(filepath.Join(home, ".aws"), 0o700)
	os.WriteFile(filepath.Join(home, ".aws/credentials"), []byte("secret"), 0o600)
	// What an agent put there.
	os.Symlink(filepath.Join(home, ".aws/credentials"), filepath.Join(shared, "proj/.npmrc"))
	os.WriteFile(filepath.Join(shared, "plain"), []byte("x"), 0o644)
	// A link of the user's own that leads into it.
	os.Symlink(filepath.Join(shared, "proj/.npmrc"), filepath.Join(home, ".npmrc"))
	os.Symlink(shared, filepath.Join(home, "w"))
	openTo(t, []string{shared}, nil)

	for _, args := range [][]string{
		{"profile", "create", "x", "--file", shared + "/proj/.npmrc:.npmrc", "--yes"},
		{"profile", "create", "x", "--file", shared + "/plain:p", "--yes"},
		{"profile", "create", "x", "--file", "~/.npmrc", "--yes"},
		{"profile", "create", "x", "--file", "~/w/plain:p", "--yes"},
		{"profile", "create", "x", "--file", "~/w/../.aws/credentials", "--yes"},
		{"profile", "create", "x", "--template", "npm", "--yes"},
	} {
		_, _, err := hostInput(args)
		if err == nil || !strings.Contains(err.Error(), "which an environment can change") {
			t.Errorf("%q: %v", args, err)
		}
	}

	// A folder with one in it is read without it.
	got := profileFiles(t, []string{"profile", "create", "x", "--file", home + ":h", "--yes"})
	if got["h/.aws/credentials"] != "secret" {
		t.Errorf("home: %v", got)
	}
	for p := range got {
		if strings.HasPrefix(p, "h/work") || p == "h/.npmrc" || strings.HasPrefix(p, "h/w/") {
			t.Errorf("read %s", p)
		}
	}

	// Not knowing is refusing.
	openTo(t, nil, errors.New("no Docker"))
	if _, _, err := hostInput([]string{"profile", "create", "x", "--file", "~/.aws/credentials", "--yes"}); err == nil || !strings.Contains(err.Error(), "cannot tell which folders") {
		t.Errorf("no answer: %v", err)
	}
}

// In a folder, a link is followed only when it leads to a file in the folder.
func TestProfileFolderLinks(t *testing.T) {
	home, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config/tool")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "a"), []byte("a"), 0o600)
	os.Symlink("a", filepath.Join(dir, "in"))
	os.WriteFile(filepath.Join(home, "secret"), []byte("s"), 0o600)
	os.Symlink(filepath.Join(home, "secret"), filepath.Join(dir, "out"))
	os.Symlink("../tool/a", filepath.Join(dir, "round"))

	got := profileFiles(t, []string{"profile", "create", "x", "--file", "~/.config/tool"})
	want := map[string]string{".config/tool/a": "a", ".config/tool/in": "a", ".config/tool/round": "a"}
	if len(got) != len(want) {
		t.Errorf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q", k, got[k])
		}
	}
}

// A file named that is a link is read only once whoever runs the command
// has seen where it leads.
func TestProfileShowsWhereLinksLead(t *testing.T) {
	home, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("HOME", home)
	os.WriteFile(filepath.Join(home, "real"), []byte("r"), 0o600)
	os.Symlink("real", filepath.Join(home, ".npmrc"))

	if _, _, err := hostInput([]string{"profile", "create", "x", "--file", "~/.npmrc"}); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Errorf("not asked: %v", err)
	}
	got := profileFiles(t, []string{"profile", "create", "x", "--file", "~/.npmrc", "--yes"})
	if !maps(got, map[string]string{".npmrc": "r"}) {
		t.Errorf("got %v", got)
	}
	// The file itself is not a link: nothing to ask.
	if _, _, err := hostInput([]string{"profile", "create", "x", "--file", "~/real:.npmrc"}); err != nil {
		t.Error(err)
	}
}

func maps(a, b map[string]string) bool {
	ka, kb := make([]string, 0, len(a)), make([]string, 0, len(b))
	for k := range a {
		ka = append(ka, k+"="+a[k])
	}
	for k := range b {
		kb = append(kb, k+"="+b[k])
	}
	slices.Sort(ka)
	slices.Sort(kb)
	return slices.Equal(ka, kb)
}

// caseBlind says whether the file system of dir takes one letter case for
// the other, as macOS does unless told otherwise.
func caseBlind(t *testing.T, dir string) bool {
	t.Helper()
	os.WriteFile(filepath.Join(dir, "case-probe"), nil, 0o600)
	defer os.Remove(filepath.Join(dir, "case-probe"))
	_, err := os.Stat(filepath.Join(dir, "CASE-PROBE"))
	return err == nil
}

// Claude Code's names are told in any letter case.
func TestProfileClaudeNamesInAnyCase(t *testing.T) {
	home, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("HOME", home)
	os.MkdirAll(filepath.Join(home, ".Claude"), 0o700)
	os.WriteFile(filepath.Join(home, ".Claude/.credentials.json"), []byte("TOKEN"), 0o600)
	os.WriteFile(filepath.Join(home, ".CLAUDE.json"), []byte("{}"), 0o600)
	os.WriteFile(filepath.Join(home, "f"), []byte("f"), 0o600)
	for _, spec := range []string{"~/.Claude/.credentials.json:a", "~/.CLAUDE.json:b", "~/.Claude:c", "~/f:.CLAUDE/f"} {
		_, _, err := hostInput([]string{"profile", "create", "x", "--file", spec, "--yes"})
		if !errors.Is(err, errClaudeFile) {
			t.Errorf("%s: %v", spec, err)
		}
	}
	got := profileFiles(t, []string{"profile", "create", "x", "--file", "~:h", "--yes"})
	if !maps(got, map[string]string{"h/f": "f"}) {
		t.Errorf("home: %v", got)
	}
}

// A folder is told by what it is, not by how it is written: on a file
// system blind to letter case, ~/work is ~/Work.
func TestProfileFoldersByWhatTheyAre(t *testing.T) {
	home, _ := filepath.EvalSymlinks(t.TempDir())
	if !caseBlind(t, home) {
		t.Skip("this file system tells letter cases apart")
	}
	t.Setenv("HOME", home)
	os.MkdirAll(filepath.Join(home, "Work/proj"), 0o755)
	os.WriteFile(filepath.Join(home, "Work/proj/f"), []byte("x"), 0o644)
	os.MkdirAll(filepath.Join(home, "Conf"), 0o700)
	os.WriteFile(filepath.Join(home, "Conf/settings.json"), []byte("{}"), 0o600)
	os.WriteFile(filepath.Join(home, "g"), []byte("g"), 0o600)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "Conf"))
	openTo(t, []string{filepath.Join(home, "Work")}, nil)

	if _, _, err := hostInput([]string{"profile", "create", "x", "--file", "~/work/proj/f:c", "--yes"}); err == nil || !strings.Contains(err.Error(), "which an environment can change") {
		t.Errorf("share: %v", err)
	}
	if _, _, err := hostInput([]string{"profile", "create", "x", "--file", "~/conf/settings.json:s", "--yes"}); !errors.Is(err, errClaudeFile) {
		t.Errorf("CLAUDE_CONFIG_DIR: %v", err)
	}
	os.Symlink("work/proj/f", filepath.Join(home, "lnk"))
	if _, _, err := hostInput([]string{"profile", "create", "x", "--file", "~/lnk", "--yes"}); err == nil || !strings.Contains(err.Error(), "which an environment can change") {
		t.Errorf("link: %v", err)
	}
	got := profileFiles(t, []string{"profile", "create", "x", "--file", "~:h", "--yes"})
	if !maps(got, map[string]string{"h/g": "g"}) {
		t.Errorf("home: %v", got)
	}
}
