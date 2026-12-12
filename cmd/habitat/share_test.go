package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestShareInput(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(root, "project"), 0o755)
	os.Mkdir(filepath.Join(root, "-odd"), 0o755)
	os.WriteFile(filepath.Join(root, "file"), nil, 0o644)
	os.Symlink(filepath.Join(root, "project"), filepath.Join(root, "link"))
	// A link to a folder elsewhere: its ".." is not the folder it is in.
	away := filepath.Join(root, "away", "deep")
	os.MkdirAll(away, 0o755)
	os.Symlink(away, filepath.Join(root, "project", "far"))
	t.Chdir(root)
	local := func() (string, error) { return "unix:///var/run/docker.sock", nil }
	dockerEndpoint = local
	t.Cleanup(func() { dockerEndpoint = local })
	project := filepath.Join(root, "project")

	for _, c := range []struct {
		args, want []string
	}{
		// The folder becomes its full path, wherever the options are.
		{[]string{"share", "add", "web", "project"}, []string{"share", "add", "web", project}},
		{[]string{"share", "add", "--rw", "web", "./project/", "/data"}, []string{"share", "add", "--rw", "web", project, "/data"}},
		{[]string{"share", "add", "web", "--workspace", project}, []string{"share", "add", "web", "--workspace", project}},
		// A link is followed here, so that the real folder is what is checked.
		{[]string{"share", "add", "web", "link"}, []string{"share", "add", "web", project}},
		{[]string{"share", "add", "web", "project/far/.."}, []string{"share", "add", "web", filepath.Join(root, "away")}},
		{[]string{"share", "add", "web", root + "/project/far/../deep"}, []string{"share", "add", "web", away}},
		{[]string{"share", "add", "web", "project/../project/."}, []string{"share", "add", "web", project}},
		{[]string{"share", "add", "web", "--", "-odd"}, []string{"share", "add", "web", "--", filepath.Join(root, "-odd")}},
		// Nothing else is touched.
		{[]string{"share", "list", "project"}, []string{"share", "list", "project"}},
		{[]string{"share", "remove", "web", "project"}, []string{"share", "remove", "web", "project"}},
		{[]string{"env", "create", "project"}, []string{"env", "create", "project"}},
		{[]string{"share", "add", "web"}, []string{"share", "add", "web"}},
	} {
		got, err := shareInput(config{}, c.args)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%v: %v, %v; want %v", c.args, got, err, c.want)
		}
	}
	for _, c := range []struct {
		arg, want string
	}{
		{"missing", "does not exist"},
		{"file", "is a file"},
		{"project/far/../missing", "does not exist"},
	} {
		if _, err := shareInput(config{}, []string{"share", "add", "web", c.arg}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.arg, err)
		}
	}
	// With Docker on another computer the folder checked here is not the
	// one that would be mounted.
	for _, host := range []string{"ssh://me@server", "tcp://10.0.0.5:2376", ""} {
		dockerEndpoint = func() (string, error) { return host, nil }
		if _, err := shareInput(config{}, []string{"share", "add", "web", "project"}); err == nil || !strings.Contains(err.Error(), "not on this computer") {
			t.Errorf("%q: %v", host, err)
		}
		// Other commands do not ask.
		if _, err := shareInput(config{}, []string{"share", "list", "web"}); err != nil {
			t.Errorf("%q: %v", host, err)
		}
	}
}
