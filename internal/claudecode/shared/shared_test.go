package shared

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPrepare(t *testing.T) {
	root := t.TempDir()
	uid, gid := os.Getuid(), os.Getgid()
	if err := Prepare(root, uid, gid); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, StoreDir)
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("%v %v", fi, err)
	}
	if fi, err := os.Stat(filepath.Join(dir, Sessions)); err != nil || !fi.IsDir() {
		t.Fatalf("%v %v", fi, err)
	}
	var s map[string]any
	data, _ := os.ReadFile(filepath.Join(dir, settingsFile))
	if json.Unmarshal(data, &s) != nil || s["remoteControlAtStartup"] != true || s["tui"] != "fullscreen" || len(s) != 2 {
		t.Fatalf("settings: %s", data)
	}

	// What is there is the user's: it is not written again.
	os.WriteFile(filepath.Join(dir, settingsFile), []byte(`{"remoteControlAtStartup": false}`), 0o600)
	// Something in the way of the mount point is cleared.
	os.Remove(filepath.Join(dir, Sessions))
	os.Symlink("/etc", filepath.Join(dir, Sessions))
	if err := Prepare(root, uid, gid); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, settingsFile)); !strings.Contains(string(data), "false") {
		t.Errorf("settings were replaced: %s", data)
	}
	if fi, err := os.Lstat(filepath.Join(dir, Sessions)); err != nil || !fi.IsDir() {
		t.Errorf("%v %v", fi, err)
	}
	if _, err := os.Stat("/etc"); err != nil {
		t.Fatal("followed the link")
	}
}

// The settings file appears whole or not at all, and nothing else is left.
func TestPrepareLeavesNoHalfFile(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, StoreDir)
	done := make(chan error)
	for range 8 {
		go func() { done <- Prepare(root, os.Getuid(), os.Getgid()) }()
	}
	for range 8 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Errorf("left in the directory: %v", entries)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, settingsFile)); string(data) != firstSettings {
		t.Errorf("settings: %q", data)
	}
}

// An entry or a list of projects that is null is taken as an empty one.
func TestTrustNull(t *testing.T) {
	for _, content := range []string{`{"projects":null,"x":1}`, `{"projects":{"/workspace/a":null},"x":1}`} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, stateFile), []byte(content), 0o600)
		if changed, err := Trust(dir, "/workspace/a"); err != nil || !changed {
			t.Fatalf("%s: %v %v", content, changed, err)
		}
		data, _ := os.ReadFile(filepath.Join(dir, stateFile))
		if string(data) != `{"projects":{"/workspace/a":{"hasTrustDialogAccepted":true}},"x":1}` {
			t.Errorf("%s became %s", content, data)
		}
	}
}

// A settings file that is a link is not written through.
func TestPrepareDoesNotFollowLinks(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, StoreDir)
	os.MkdirAll(dir, 0o700)
	outside := filepath.Join(root, "outside")
	os.Symlink(outside, filepath.Join(dir, settingsFile))
	if err := Prepare(root, os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(outside); err == nil {
		t.Error("wrote through a link")
	}
}

func TestTrust(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, stateFile)
	read := func() map[string]any {
		t.Helper()
		var v map[string]any
		data, err := os.ReadFile(file)
		if err != nil || json.Unmarshal(data, &v) != nil {
			t.Fatalf("%v: %s", err, data)
		}
		return v
	}
	// No file yet.
	if changed, err := Trust(dir, "/workspace/a"); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if read()["projects"].(map[string]any)["/workspace/a"].(map[string]any)["hasTrustDialogAccepted"] != true {
		t.Fatal(read())
	}
	// Everything else in the file stays as it was, to the character.
	const rest = `"big":12345678901234567890,"text":"a<b>&c","userID":"x"`
	os.WriteFile(file, []byte(`{`+rest+`,"projects":{"/workspace/a":{"hasTrustDialogAccepted":false,"allowedTools":["Bash"]},"/workspace/b":{"n":1.50}}}`), 0o640)
	os.Chmod(file, 0o640)
	if changed, err := Trust(dir, "/workspace/a"); err != nil || !changed {
		t.Fatal(changed, err)
	}
	data, _ := os.ReadFile(file)
	for _, want := range []string{`"big":12345678901234567890`, `"text":"a<b>&c"`, `"allowedTools":["Bash"]`, `"/workspace/b":{"n":1.50}`, `"hasTrustDialogAccepted":true`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("missing %s in %s", want, data)
		}
	}
	if fi, _ := os.Stat(file); fi.Mode().Perm() != 0o640 {
		t.Errorf("mode %v", fi.Mode())
	}
	// Already trusted: the file is left alone.
	old := time.Now().Add(-time.Hour)
	os.Chtimes(file, old, old)
	if changed, err := Trust(dir, "/workspace/a"); err != nil || changed {
		t.Fatal(changed, err)
	}
	if fi, _ := os.Stat(file); !fi.ModTime().Equal(old) {
		t.Error("rewritten without need")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("left files behind: %v", entries)
	}
}

func TestTrustRefusals(t *testing.T) {
	for name, content := range map[string]string{
		"not JSON":          `{"projects":`,
		"projects a list":   `{"projects":[]}`,
		"entry not a table": `{"projects":{"/workspace/a":3}}`,
		"nothing at all":    `null`,
	} {
		dir := t.TempDir()
		file := filepath.Join(dir, stateFile)
		os.WriteFile(file, []byte(content), 0o600)
		if changed, err := Trust(dir, "/workspace/a"); err == nil || changed {
			t.Errorf("%s: accepted", name)
		}
		if data, _ := os.ReadFile(file); string(data) != content {
			t.Errorf("%s: file changed", name)
		}
	}
	dir := t.TempDir()
	if _, err := Trust(dir, "relative"); err == nil {
		t.Error("relative path accepted")
	}
	// A link in place of the file is not followed.
	target := filepath.Join(t.TempDir(), "elsewhere")
	os.WriteFile(target, []byte(`{}`), 0o600)
	os.Symlink(target, filepath.Join(dir, stateFile))
	if _, err := Trust(dir, "/workspace/a"); err == nil {
		t.Error("followed a link")
	}
	if data, _ := os.ReadFile(target); string(data) != `{}` {
		t.Error("wrote through a link")
	}
}

func TestParseStatus(t *testing.T) {
	st, err := ParseStatus([]byte(`{"loggedIn": true, "authMethod": "claude.ai", "apiProvider": "firstParty",
		"email": "someone@example.com", "orgId": "x", "subscriptionType": "max", "loginExpiresAt": "2027-01-08T22:47:45.505Z"}`))
	if err != nil || !st.LoggedIn || st.Method != "claude.ai" || st.Subscription != "max" ||
		!st.ExpiresAt.Equal(time.Date(2027, 1, 8, 22, 47, 45, 505e6, time.UTC)) {
		t.Fatalf("%+v %v", st, err)
	}
	st, err = ParseStatus([]byte(`{"loggedIn": false, "authMethod": "none", "loginExpiresAt": null}`))
	if err != nil || st.LoggedIn || st.Method != "none" || !st.ExpiresAt.IsZero() {
		t.Fatalf("%+v %v", st, err)
	}
	// Fields in a form that is not expected are dropped, not passed on.
	st, err = ParseStatus([]byte(`{"loggedIn": true, "authMethod": "\u001b[31mred", "subscriptionType": {"a":1}, "loginExpiresAt": 12}`))
	if err != nil || !st.LoggedIn || st.Method != "" || st.Subscription != "" || !st.ExpiresAt.IsZero() {
		t.Fatalf("%+v %v", st, err)
	}
	for _, bad := range []string{"", "Not logged in", `{"authMethod":"claude.ai"}`, `[]`} {
		if _, err := ParseStatus([]byte(bad)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
