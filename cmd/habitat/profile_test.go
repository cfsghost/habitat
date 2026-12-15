package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cfsghost/habitat/internal/api"
)

func TestProfileInput(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HABITAT_TEST_TOKEN", "from shell")
	os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	os.WriteFile(filepath.Join(home, ".ssh/id_ed25519"), []byte("key"), 0o600)
	os.WriteFile(filepath.Join(home, ".ssh/config"), []byte("Host *"), 0o644)
	os.Symlink(home, filepath.Join(home, ".ssh/loop"))
	other := filepath.Join(t.TempDir(), "npmrc")
	os.WriteFile(other, []byte("npm"), 0o600)

	in, args, err := hostInput([]string{"profile", "create", "dev", "--file", "~/.ssh", "--file=" + other + ":.npmrc", "--env", "HABITAT_TEST_TOKEN", "--env", "A=b=c"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(args, []string{"profile", "create", "dev", "--input", "-"}) {
		t.Errorf("args = %q", args)
	}
	var req api.ProfileChange
	if err := json.Unmarshal(in, &req); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range req.Files {
		paths = append(paths, f.Path)
	}
	if !slices.Equal(paths, []string{".ssh/config", ".ssh/id_ed25519", ".npmrc"}) || req.Files[1].Mode != 0o600 || string(req.Files[2].Content) != "npm" {
		t.Errorf("files = %+v", req.Files)
	}
	if req.Vars["HABITAT_TEST_TOKEN"] != "from shell" || req.Vars["A"] != "b=c" {
		t.Errorf("vars = %v", req.Vars)
	}

	// Claude Code's files are refused before they are read, or left out of
	// a folder. They are readable here, so only the check keeps them out.
	os.MkdirAll(filepath.Join(home, ".claude"), 0o700)
	os.WriteFile(filepath.Join(home, ".claude/.credentials.json"), []byte("SECRET"), 0o600)
	os.WriteFile(filepath.Join(home, ".claude.json"), []byte("SECRET"), 0o600)
	for _, f := range []string{"~/.claude.json", "~/.claude/.credentials.json:x", other + ":.claude/x", "~/.claude", other + ":./.claude.json"} {
		if _, _, err := hostInput([]string{"profile", "create", "dev", "--file", f}); err == nil || !strings.Contains(err.Error(), "belongs to Claude Code") {
			t.Errorf("%s: %v", f, err)
		}
	}
	os.Mkdir(filepath.Join(home, "all"), 0o700)
	os.Symlink(filepath.Join(home, ".claude"), filepath.Join(home, "all/link"))
	os.MkdirAll(filepath.Join(home, "all/.claude"), 0o700)
	os.WriteFile(filepath.Join(home, "all/.claude/x"), []byte("INNER"), 0o600)
	os.WriteFile(filepath.Join(home, "all/ok"), []byte("ok"), 0o644)
	// Base64 of SECRET and INNER, as JSON carries file contents.
	for f, marks := range map[string][]string{home + ":.": {"U0VDUkVU"}, "~/all:.": {"U0VDUkVU", "SU5ORVI"}, "~/all:./": {"U0VDUkVU", "SU5ORVI"}} {
		in, _, err := hostInput([]string{"profile", "create", "dev", "--file", f})
		if err != nil || strings.Contains(string(in), marks[0]) || strings.Contains(string(in), marks[len(marks)-1]) {
			t.Errorf("%s: Claude Code's files were read: %v", f, err)
		}
	}
	in, _, _ = hostInput([]string{"profile", "create", "dev", "--file", "~/all:."})
	json.Unmarshal(in, &req)
	if len(req.Files) != 1 || req.Files[0].Path != "ok" {
		t.Errorf("files = %+v", req.Files)
	}

	// Nor through a link to them, given or found in a folder, wherever the
	// link is and whatever it is named.
	os.WriteFile(filepath.Join(home, ".claude/settings.json"), []byte("SECRET"), 0o600)
	os.Mkdir(filepath.Join(home, "dots"), 0o700)
	os.Symlink(filepath.Join(home, ".claude/settings.json"), filepath.Join(home, "dots/settings"))
	os.Symlink(filepath.Join(home, ".claude.json"), filepath.Join(home, "dots/state"))
	os.WriteFile(filepath.Join(home, "dots/ok"), []byte("ok"), 0o644)
	os.Symlink(filepath.Join(home, ".claude/settings.json"), filepath.Join(other, "../settings"))
	for _, f := range []string{"~/dots/settings", "~/dots/state:x", filepath.Join(other, "../settings") + ":x"} {
		if _, _, err := hostInput([]string{"profile", "create", "dev", "--file", f}); err == nil || !strings.Contains(err.Error(), "belongs to Claude Code") {
			t.Errorf("%s: %v", f, err)
		}
	}
	in, _, err = hostInput([]string{"profile", "create", "dev", "--file", "~/dots"})
	req = api.ProfileChange{}
	json.Unmarshal(in, &req)
	if err != nil || strings.Contains(string(in), "U0VDUkVU") || len(req.Files) != 1 || req.Files[0].Path != "dots/ok" {
		t.Errorf("a folder with links to Claude Code's files: %+v, %v", req.Files, err)
	}
	// The folder CLAUDE_CONFIG_DIR names is Claude Code's as well.
	conf := t.TempDir()
	os.WriteFile(filepath.Join(conf, "settings.json"), []byte("SECRET"), 0o600)
	t.Setenv("CLAUDE_CONFIG_DIR", conf)
	if _, _, err := hostInput([]string{"profile", "create", "dev", "--file", conf + "/settings.json:x"}); err == nil || !strings.Contains(err.Error(), "belongs to Claude Code") {
		t.Errorf("CLAUDE_CONFIG_DIR: %v", err)
	}

	// A .. after a link goes out of where the link leads, as the system
	// would have it, not back across the link.
	os.MkdirAll(filepath.Join(home, "a/b"), 0o700)
	os.WriteFile(filepath.Join(home, "a/f"), []byte("real"), 0o600)
	os.WriteFile(filepath.Join(home, "f"), []byte("written"), 0o600)
	os.Symlink(filepath.Join(home, "a/b"), filepath.Join(home, "lnk"))
	want, _ := os.ReadFile(home + "/lnk/../f") // as written: Join would shorten it
	in, _, err = hostInput([]string{"profile", "create", "dev", "--file", home + "/lnk/../f"})
	req = api.ProfileChange{}
	json.Unmarshal(in, &req)
	if err != nil || len(req.Files) != 1 || string(req.Files[0].Content) != string(want) || req.Files[0].Path != "a/f" {
		t.Errorf("lnk/../f: %+v, %v (the system reads %q)", req.Files, err, want)
	}

	// What all the files of one command come to is counted as they are read.
	big := t.TempDir()
	for i := range 5 {
		os.WriteFile(filepath.Join(big, string(rune('a'+i))), make([]byte, api.MaxProfileFileSize), 0o600)
	}
	if _, _, err := hostInput([]string{"profile", "create", "dev", "--file", big + ":x", "--file", big + ":y"}); err == nil || !strings.Contains(err.Error(), "in all") {
		t.Errorf("10 MiB: %v", err)
	}

	// A named pipe is refused at once, given or found in a folder.
	pipes := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(pipes, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(pipes, "ok"), []byte("ok"), 0o600)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, _, err := hostInput([]string{"profile", "create", "dev", "--file", pipes + "/pipe:x"}); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("a named pipe: %v", err)
		}
		in, _, err := hostInput([]string{"profile", "create", "dev", "--file", pipes + ":p"})
		req := api.ProfileChange{}
		json.Unmarshal(in, &req)
		if err != nil || len(req.Files) != 1 || req.Files[0].Path != "p/ok" {
			t.Errorf("a folder with a named pipe: %+v, %v", req.Files, err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("waited on a named pipe")
	}

	for _, bad := range [][]string{
		{"profile", "create", "dev", "--file", other},            // not under HOME, no destination
		{"profile", "create", "dev", "--env", "HABITAT_NOT_SET"}, // not in this shell
		{"profile", "add", "dev"},
		{"profile", "add", "dev", "--path", "x"},
		{"env", "set", "web", "--force"},
	} {
		if _, _, err := hostInput(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}

	in, args, err = hostInput([]string{"env", "set", "web", "X=1", "HABITAT_TEST_TOKEN"})
	var set api.ChangeVars
	json.Unmarshal(in, &set)
	if err != nil || !slices.Equal(args, []string{"env", "set", "web", "--input", "-"}) || set.Set["X"] != "1" || set.Set["HABITAT_TEST_TOKEN"] != "from shell" {
		t.Errorf("%q %+v %v", args, set, err)
	}
	if in, args, _ := hostInput([]string{"env", "list"}); in != nil || len(args) != 2 {
		t.Error("other commands are left alone")
	}
}
