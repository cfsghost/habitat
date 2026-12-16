package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cfsghost/habitat/internal/api"
)

func TestBuiltinTemplates(t *testing.T) {
	list, err := templates()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, x := range list {
		names = append(names, x.Name)
	}
	if !slices.Equal(names, []string{"aws", "docker", "gcloud", "github", "gitlab", "kube", "npm"}) {
		t.Errorf("templates: %v", names)
	}
}

func TestTemplateRules(t *testing.T) {
	ok := "name: x\nfiles: [.npmrc]\n"
	if _, err := parseTemplate([]byte(ok)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"name: x\nfiles: [.claude/settings.json]\n",
		"name: x\nfiles: [.claude.json]\n",
		"name: x\nfiles: [.claude*]\n",
		"name: x\nfiles: ['*']\n",
		"name: x\nfiles: ['.c[l]aude/x']\n",
		"name: x\nfiles: [.Claude/x]\n",
		"name: x\nfiles: [.CLAUDE.json]\n",
		"name: x\nfiles: [../x]\n",
		"name: x\nfiles: [/etc/passwd]\n",
		"name: x\nfiles: [~/x]\n",
		"name: x\nfiles: [a/./b]\n",
		"name: x\nvars: [CLAUDE_CODE_OAUTH_TOKEN]\n",
		"name: x\nvars: [anthropic_api_key]\n",
		"name: x\nvars: [HABITAT_X]\n",
		"name: x\nvars: [A-B]\n",
		"name: X\nfiles: [.npmrc]\n",
		"name: x\n",
		"name: x\nfiles: [.npmrc]\nsecret: y\n",
		"name: x\nfiles: [.npmrc]\nchecks: [{file: .npmrc, pattern: '(', note: n}]\n",
		"name: x\nfiles: [.npmrc]\nchecks: [{file: .npmrc, pattern: 'a'}]\n",
	} {
		if _, err := parseTemplate([]byte(bad)); err == nil {
			t.Errorf("accepted: %q", bad)
		}
	}
}

func TestProfileFromTemplates(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GH_TOKEN", "gh")
	t.Setenv("GITHUB_TOKEN", "")
	os.Unsetenv("GITHUB_TOKEN")
	t.Setenv("GITLAB_TOKEN", "gl")
	write := func(p, s string) {
		os.MkdirAll(filepath.Dir(filepath.Join(home, p)), 0o700)
		os.WriteFile(filepath.Join(home, p), []byte(s), 0o600)
	}
	write(".gitconfig", "[user]\n\tname = me\n[credential]\n\thelper = osxkeychain\n")
	write(".ssh/config", "Host *\n  UseKeychain yes\n  IdentityFile "+home+"/.ssh/id_ed25519\n")
	write(".ssh/id_ed25519", "key")
	write(".config/gh/hosts.yml", "github.com:\n  user: me\n")
	write(".claude/settings.json", "SECRET")
	// A key that is a link to Claude Code's files is left out.
	os.Symlink(filepath.Join(home, ".claude/settings.json"), filepath.Join(home, ".ssh/id_claude"))
	own := filepath.Join(t.TempDir(), "gitconfig")
	os.WriteFile(own, []byte("[user]\n\tname = own\n"), 0o600)

	// Without a terminal to ask on, nothing is read without --yes.
	if _, _, err := hostInput([]string{"profile", "create", "--template", "github"}); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("no --yes: %v", err)
	}
	in, args, err := hostInput([]string{"profile", "create", "--template", "github", "--template", "gitlab", "--yes", "--file", own + ":.gitconfig", "--env", "GH_TOKEN=mine"})
	if err != nil {
		t.Fatal(err)
	}
	// Named as its first template.
	if !slices.Equal(args, []string{"profile", "create", "github", "--input", "-"}) {
		t.Errorf("args = %q", args)
	}
	if strings.Contains(string(in), "U0VDUkVU") { // SECRET in base64
		t.Fatal("Claude Code's file was read")
	}
	var req api.ProfileChange
	if err := json.Unmarshal(in, &req); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	var paths []string
	for _, f := range req.Files {
		got[f.Path] = string(f.Content)
		paths = append(paths, f.Path)
	}
	// Taken once though both templates take it, and the one given by hand.
	if !slices.Equal(paths, []string{".gitconfig", ".ssh/config", ".ssh/id_ed25519", ".config/gh/hosts.yml"}) || got[".gitconfig"] != "[user]\n\tname = own\n" {
		t.Errorf("files: %v", paths)
	}
	if len(req.Vars) != 2 || req.Vars["GH_TOKEN"] != "mine" || req.Vars["GITLAB_TOKEN"] != "gl" {
		t.Errorf("vars: %v", req.Vars)
	}

	if _, _, err := hostInput([]string{"profile", "create", "x", "--template", "npm", "--yes"}); err == nil || !strings.Contains(err.Error(), "nothing template npm takes") {
		t.Errorf("nothing there: %v", err)
	}
	for _, bad := range [][]string{
		{"profile", "create", "x", "--template", "nope", "--yes"},
		{"profile", "create", "--file", own + ":x"},
		{"profile", "create", "a", "b", "--template", "github", "--yes"},
	} {
		if _, _, err := hostInput(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func TestTemplateChecks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	gh, err := findTemplate("github")
	if err != nil {
		t.Fatal(err)
	}
	gl, err := findTemplate("gitlab")
	if err != nil {
		t.Fatal(err)
	}
	// Both say the same of .ssh/config: it is said once.
	var w bytes.Buffer
	checkFiles(&w, []*template{gh, gl}, []api.ProfileFile{
		{Path: ".ssh/config", Content: []byte("Host *\n  UseKeychain yes\n")},
		{Path: ".gitconfig", Content: []byte("[core]\n\texcludesfile = " + home + "/.gitignore\n")},
		{Path: ".config/gh/hosts.yml", Content: []byte("github.com:\n  user: me\n")},
		{Path: ".npmrc", Content: []byte("UseKeychain\n")},
	}, nil)
	out := w.String()
	for _, want := range []string{".ssh/config, line 2: UseKeychain", ".gitconfig, line 2: it names a path of this computer", ".config/gh/hosts.yml: gh keeps its token"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if strings.Count(out, "\n") != 3 {
		t.Errorf("notes:\n%s", out)
	}
	// Not when the profile has the token the note asks for.
	w.Reset()
	checkFiles(&w, []*template{gh}, []api.ProfileFile{{Path: ".config/gh/hosts.yml", Content: []byte("user: me\n")}}, map[string]string{"GH_TOKEN": "t"})
	if w.Len() != 0 {
		t.Errorf("notes: %s", w.String())
	}
	var b bytes.Buffer
	showTemplate(&b, gh)
	if !strings.Contains(b.String(), "Nothing of it is on this computer") {
		t.Error(b.String())
	}
	if done, err := hostOnly([]string{"profile", "template", "show", "nope"}); !done || err == nil {
		t.Error("an unknown template")
	}
	if done, _ := hostOnly([]string{"profile", "list"}); done {
		t.Error("profile list is the service's")
	}
}
