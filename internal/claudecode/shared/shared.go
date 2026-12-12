// Package shared is Claude Code's configuration directory. There is one for
// all Environments (design 6.2): it holds the login the user made with Claude
// Code's own login flow, the user-level settings, and the conversation
// history, and it is mounted read-write into every Environment.
//
// Habitat decides where the directory is and which containers mount it, and
// nothing more. It never opens the login kept there. Every program in every
// Environment can write to the directory, so whatever is in it is untrusted:
// Habitat creates two entries when they are missing and reads none. The one
// change to a file that Claude Code also writes, marking a workspace as
// trusted, is made inside the Environment by the helper, as the Environment's
// user (Trust).
//
// This package is part of the helper program, so it stays small.
package shared

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

const (
	// StoreDir is the directory in the data volume.
	StoreDir = "agent-state/claude-code"
	// MountDir is where it is mounted in a container. It is not below HOME or
	// the workspace: a mount point there could be replaced from inside.
	MountDir = "/opt/agent-state/claude-code"
	// Sessions is a folder in the directory in which Claude Code keeps files
	// named by process ID alone. Process IDs repeat from one container to the
	// next, so each Environment gets a directory of its own mounted over it.
	Sessions = "sessions"
	// EnvSessions is that directory, in the Environment's own directory.
	EnvSessions = "claude-code-sessions"

	settingsFile = "settings.json"
	stateFile    = ".claude.json"

	// The settings Habitat starts with. remoteControlAtStartup turns Remote
	// Control on for every session; it is a user-level setting, which Claude
	// Code ignores in a project's settings. tui chooses the fullscreen
	// renderer, so that Claude Code does not ask about it in some sessions
	// and not in others.
	firstSettings = "{\n  \"remoteControlAtStartup\": true,\n  \"tui\": \"fullscreen\"\n}\n"

	maxState = 64 << 20
)

// Env is what every container that mounts the directory has in its
// environment: where the directory is, and that Claude Code must not try to
// replace itself, since its program is on a read-only mount and its version
// is Habitat's to choose (design 5.5). None of it is secret.
func Env() map[string]string {
	return map[string]string{
		"CLAUDE_CONFIG_DIR":   MountDir,
		"DISABLE_UPDATES":     "1",
		"DISABLE_AUTOUPDATER": "1",
	}
}

// Prepare makes the directory ready to be mounted: it belongs to the
// Environments' user and is closed to everyone else, it has the folder the
// per-Environment directory is mounted over, and it has a settings file. The
// settings file is written only when there is none, so that what the user or
// Claude Code changed in it afterwards stays: turning Remote Control off
// there is the user's to decide.
//
// The directory itself sits in one only Habitat can write to, so it cannot
// have been swapped for something else. Its entries can; they are reached
// through a root that does not follow a link out of the directory.
func Prepare(dataRoot string, uid, gid int) error {
	dir := filepath.Join(dataRoot, StoreDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if err := os.Lchown(dir, uid, gid); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	// Anything but a directory here would make Docker refuse the mount, and
	// with it the start of every Environment.
	if fi, err := root.Lstat(Sessions); err == nil && !fi.IsDir() {
		if err := root.Remove(Sessions); err != nil {
			return err
		}
	}
	switch err := root.Mkdir(Sessions, 0o700); {
	case err == nil:
		if err := root.Lchown(Sessions, uid, gid); err != nil {
			return err
		}
	case !errors.Is(err, fs.ErrExist):
		return err
	}

	return firstFile(root, settingsFile, firstSettings, uid, gid)
}

// firstFile gives the directory a file when it has none by that name. The
// file is completed under another name and then given this one, so that a
// Habitat stopped half way leaves no empty or half-written file which the
// next one would take for the user's. An existing file, whatever is in it,
// is not replaced.
func firstFile(root *os.Root, name, content string, uid, gid int) error {
	if _, err := root.Lstat(name); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	tmp := "." + name + ".habitat-" + hex.EncodeToString(b)
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		return err
	}
	if err := f.Chown(uid, gid); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// A link fails if the name was taken in the meantime; a rename would
	// replace what took it.
	if err := root.Link(tmp, name); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// PrepareEnvironment makes the directory that is mounted over Sessions in one
// Environment. envDir belongs to Habitat.
func PrepareEnvironment(envDir string, uid, gid int) error {
	p := filepath.Join(envDir, EnvSessions)
	if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if fi, err := os.Lstat(p); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", p)
	}
	return os.Lchown(p, uid, gid)
}

// Trust records in Claude Code's state file that the folder at workspace is
// trusted, which is what answering its question about the folder records. It
// reports whether the file was changed. It runs inside the Environment, as
// its user, on the directory as mounted there.
//
// Claude Code rewrites the same file while it runs, and nothing here can stop
// it: a change it makes between the last look at the file and the replacement
// would be lost. The caller therefore calls Trust only while no Claude Code
// runs in any Environment, and one call at a time (see the Manager's trust).
// What is left is a Claude Code started by hand in that instant. Against it
// the change is made on a copy that then takes the file's place, so no reader
// sees half a file, it is started over if the file changed in the meantime,
// and nothing is written when the folder is already trusted.
func Trust(configDir, workspace string) (bool, error) {
	if !filepath.IsAbs(workspace) {
		return false, fmt.Errorf("%q is not an absolute path", workspace)
	}
	root, err := os.OpenRoot(configDir)
	if err != nil {
		return false, err
	}
	defer root.Close()
	var last error
	for range 5 {
		changed, again, err := trustOnce(root, workspace)
		if !again {
			return changed, err
		}
		last = err
	}
	return false, fmt.Errorf("the state file keeps changing: %v", last)
}

func trustOnce(root *os.Root, workspace string) (changed, again bool, err error) {
	state := map[string]json.RawMessage{}
	mode := fs.FileMode(0o600)
	before, err := root.Lstat(stateFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		before = nil
	case err != nil:
		return false, false, err
	case !before.Mode().IsRegular() || before.Size() > maxState:
		return false, false, errors.New("the state file is not an ordinary file of a usable size")
	default:
		data, err := root.ReadFile(stateFile)
		if err != nil {
			return false, false, err
		}
		if err := json.Unmarshal(data, &state); err != nil {
			return false, false, fmt.Errorf("the state file cannot be read: %v", err)
		}
		// "null" is JSON too, and leaves no table to write into.
		if state == nil {
			return false, false, errors.New("the state file is not what Claude Code writes")
		}
		mode = before.Mode().Perm()
	}
	projects := map[string]json.RawMessage{}
	if raw, ok := state["projects"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if err := json.Unmarshal(raw, &projects); err != nil {
			return false, false, errors.New("the state file's list of projects is not what Claude Code writes")
		}
	}
	project := map[string]json.RawMessage{}
	if raw, ok := projects[workspace]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if err := json.Unmarshal(raw, &project); err != nil {
			return false, false, errors.New("the state file's entry for this folder is not what Claude Code writes")
		}
	}
	const key = "hasTrustDialogAccepted"
	if bytes.Equal(bytes.TrimSpace(project[key]), []byte("true")) {
		return false, false, nil
	}
	project[key] = json.RawMessage("true")
	if projects[workspace], err = encode(project); err != nil {
		return false, false, err
	}
	if state["projects"], err = encode(projects); err != nil {
		return false, false, err
	}
	out, err := encode(state)
	if err != nil {
		return false, false, err
	}

	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return false, false, err
	}
	tmp := stateFile + ".habitat-" + hex.EncodeToString(b)
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return false, false, err
	}
	keep := false
	defer func() {
		f.Close()
		if !keep {
			root.Remove(tmp)
		}
	}()
	if _, err := f.Write(out); err != nil {
		return false, false, err
	}
	if err := f.Chmod(mode); err != nil { // whatever the umask is
		return false, false, err
	}
	if err := f.Close(); err != nil {
		return false, false, err
	}
	// Has Claude Code written the file since it was read here?
	now, err := root.Lstat(stateFile)
	switch {
	case before == nil && errors.Is(err, fs.ErrNotExist):
	case before == nil || err != nil || !os.SameFile(before, now) || !now.ModTime().Equal(before.ModTime()) || now.Size() != before.Size():
		return false, true, errors.New("it was written while being changed")
	}
	if err := root.Rename(tmp, stateFile); err != nil {
		return false, false, err
	}
	keep = true
	return true, false, nil
}

// encode writes JSON without changing characters inside strings, so that what
// is not touched stays byte for byte what Claude Code wrote.
func encode(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// Status is what Claude Code says about the login, in its own words. Habitat
// has no other knowledge of the login.
type Status struct {
	LoggedIn bool
	// Method is how the user signed in, such as "claude.ai".
	Method string
	// Subscription is the kind of plan, when Claude Code names one.
	Subscription string
	// ExpiresAt is when the login has to be made again, when Claude Code
	// names a time. It is the date recorded on this machine; a login that
	// was ended early elsewhere still shows it.
	ExpiresAt time.Time
}

var word = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ -]{0,63}$`)

// ParseStatus reads the output of `claude auth status`. The output was made
// inside a container that mounts the shared directory, where a setting can
// make Claude Code run other programs, so it is not trusted: only the four
// fields above are taken, each only in the form it is expected in. Who the
// account belongs to is in the output too and is left there.
func ParseStatus(out []byte) (Status, error) {
	var raw struct {
		LoggedIn     *bool           `json:"loggedIn"`
		Method       json.RawMessage `json:"authMethod"`
		Subscription json.RawMessage `json:"subscriptionType"`
		ExpiresAt    json.RawMessage `json:"loginExpiresAt"`
	}
	dec := json.NewDecoder(io.LimitReader(bytes.NewReader(out), 1<<20))
	if err := dec.Decode(&raw); err != nil || raw.LoggedIn == nil {
		return Status{}, errors.New("Claude Code did not report the state of the login in the form expected")
	}
	text := func(r json.RawMessage) string {
		var s string
		if json.Unmarshal(r, &s) != nil || !word.MatchString(s) {
			return ""
		}
		return s
	}
	st := Status{LoggedIn: *raw.LoggedIn, Method: text(raw.Method), Subscription: text(raw.Subscription)}
	var when string
	if json.Unmarshal(raw.ExpiresAt, &when) == nil {
		if t, err := time.Parse(time.RFC3339, when); err == nil {
			st.ExpiresAt = t.UTC()
		}
	}
	if !st.LoggedIn {
		st.ExpiresAt = time.Time{}
	}
	return st, nil
}
