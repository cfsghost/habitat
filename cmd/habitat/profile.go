package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/cfsghost/habitat/internal/api"
)

// hostInput handles the commands that take files and values of this
// computer: profile create, profile add and env set. The service runs in a
// container and sees neither, so they are read here and sent as JSON on
// standard input; the arguments are replaced with --input -. Values are not
// put in arguments, where other users of this computer could see them.
//
// It returns nil when the command is not one of these.
func hostInput(args []string) ([]byte, []string, error) {
	switch {
	case len(args) >= 2 && args[0] == "profile" && (args[1] == "create" || args[1] == "add"):
		return profileInput(args)
	case len(args) >= 2 && args[0] == "env" && args[1] == "set":
		return setInput(args)
	}
	return nil, args, nil
}

// flagValue returns the value of a flag at args[i], given as --name VALUE
// or --name=VALUE, and how many arguments it took.
func flagValue(args []string, i int, name string) (string, int, bool, error) {
	a := args[i]
	for _, p := range []string{"-" + name, "--" + name} {
		if a == p {
			if i+1 >= len(args) {
				return "", 0, true, fmt.Errorf("%s needs a value", a)
			}
			return args[i+1], 2, true, nil
		}
		if v, ok := strings.CutPrefix(a, p+"="); ok {
			return v, 1, true, nil
		}
	}
	return "", 0, false, nil
}

func profileInput(args []string) ([]byte, []string, error) {
	out := []string{args[0], args[1]}
	var req api.ProfileChange
	q := newQuota()
	for i := 2; i < len(args); {
		if v, n, ok, err := flagValue(args, i, "file"); ok {
			if err != nil {
				return nil, nil, err
			}
			files, err := hostFiles(v, q)
			if err != nil {
				return nil, nil, err
			}
			req.Files = append(req.Files, files...)
			i += n
			continue
		}
		if v, n, ok, err := flagValue(args, i, "env"); ok {
			if err != nil {
				return nil, nil, err
			}
			k, val, err := hostVar(v)
			if err != nil {
				return nil, nil, err
			}
			if req.Vars == nil {
				req.Vars = map[string]string{}
			}
			req.Vars[k] = val
			i += n
			continue
		}
		if strings.HasPrefix(args[i], "-") {
			return nil, nil, fmt.Errorf("unknown option %s for profile %s", args[i], args[1])
		}
		out = append(out, args[i])
		i++
	}
	if args[1] == "add" && len(req.Files) == 0 && len(req.Vars) == 0 {
		return nil, nil, errors.New("say what to add with --file or --env")
	}
	b, err := json.Marshal(req)
	return b, append(out, "--input", "-"), err
}

func setInput(args []string) ([]byte, []string, error) {
	out := []string{args[0], args[1]}
	req := api.ChangeVars{Set: map[string]string{}}
	for _, a := range args[2:] {
		if strings.HasPrefix(a, "-") {
			return nil, nil, fmt.Errorf("unknown option %s for env set", a)
		}
		if len(out) == 2 {
			out = append(out, a) // the environment
			continue
		}
		k, v, err := hostVar(a)
		if err != nil {
			return nil, nil, err
		}
		req.Set[k] = v
	}
	b, err := json.Marshal(req)
	return b, append(out, "--input", "-"), err
}

// hostVar reads KEY=VALUE, or KEY alone to take the value this shell has.
func hostVar(s string) (string, string, error) {
	if k, v, ok := strings.Cut(s, "="); ok {
		return k, v, nil
	}
	v, ok := os.LookupEnv(s)
	if !ok {
		return "", "", fmt.Errorf("%s is not set in this shell: give it as %s=VALUE", s, s)
	}
	return s, v, nil
}

// quota is what a profile can still take: files and bytes. What is read
// counts against it as it is read, so that no more than a profile can hold
// is ever read into memory.
type quota struct {
	files int
	bytes int64
}

func newQuota() *quota {
	return &quota{files: api.MaxProfileFiles, bytes: api.MaxProfileSize}
}

// hostFiles reads a file or folder of this computer, given as SRC or
// SRC:DEST, DEST being its path in the environment's HOME. Without DEST it
// goes where it is under the home folder of this computer.
//
// SRC is found as the system would open it: a symbolic link in it is
// followed before a .. after it is. A symbolic link to a file is read as
// that file. A folder is read with what is in it, without following links
// to other folders. Whatever leads to Claude Code's own files is refused
// before it is read, by the place it really is as much as by its name.
func hostFiles(spec string, q *quota) ([]api.ProfileFile, error) {
	src, dest := spec, ""
	if i := strings.LastIndex(spec, ":"); i > 0 {
		src, dest = spec[:i], spec[i+1:]
	}
	home, _ := os.UserHomeDir()
	if rest, ok := strings.CutPrefix(src, "~"); ok && home != "" && (rest == "" || rest[0] == '/') {
		src = home + rest
	}
	realHome := home
	if home != "" {
		if r, err := filepath.EvalSymlinks(home); err == nil {
			realHome = r
		}
	}
	at, real, err := locate(src)
	if err != nil {
		return nil, err
	}
	if dest == "" {
		rel := relTo(realHome, at)
		if rel == "" || rel == "." {
			return nil, fmt.Errorf("%s is not under your home folder: say where it goes in HOME, as %s:PATH-IN-HOME", src, src)
		}
		dest = filepath.ToSlash(rel)
	}
	dest = path.Clean(strings.TrimPrefix(dest, "~/"))
	// Claude Code's own files are not even read: every environment shares
	// its login and settings, and a profile cannot hold them.
	if claudeFile(dest) || (realHome != "" && claudeFile(relTo(realHome, at))) || claudePlace(real) {
		return nil, fmt.Errorf("%s belongs to Claude Code, whose login and settings every environment shares. A profile cannot hold it", src)
	}
	fi, err := os.Stat(real)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		f, err := hostFile(real, dest, q)
		if err != nil {
			return nil, err
		}
		return []api.ProfileFile{f}, nil
	}
	var out []api.ProfileFile
	err = filepath.WalkDir(real, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(real, p)
		if err != nil {
			return err
		}
		to := path.Join(dest, filepath.ToSlash(rel))
		if claudeFile(to) || claudePlace(p) {
			fmt.Fprintf(os.Stderr, "habitat: skipped %s: Claude Code's own, which a profile cannot hold\n", p)
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		from := p
		if d.Type()&fs.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(p)
			var fi fs.FileInfo
			if err == nil {
				fi, err = os.Stat(target)
			}
			if err != nil || !fi.Mode().IsRegular() {
				fmt.Fprintf(os.Stderr, "habitat: skipped %s: a link that does not lead to a file\n", p)
				return nil
			}
			if claudePlace(target) {
				fmt.Fprintf(os.Stderr, "habitat: skipped %s: it leads to Claude Code's own files, which a profile cannot hold\n", p)
				return nil
			}
			from = target
		} else if !d.Type().IsRegular() {
			fmt.Fprintf(os.Stderr, "habitat: skipped %s: not a regular file\n", p)
			return nil
		}
		f, err := hostFile(from, to, q)
		if err != nil {
			return err
		}
		out = append(out, f)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s has no files", src)
	}
	return out, nil
}

// locate finds src as the system would open it. at is where it is named:
// the folder it is in with every link resolved, and its own name. real is
// what that leads to, with every link resolved. Neither is made by
// shortening the path as written, which would take a .. back across a
// link instead of out of where the link leads.
func locate(src string) (at, real string, err error) {
	real, err = filepath.EvalSymlinks(src)
	if err != nil {
		return "", "", err
	}
	if real, err = filepath.Abs(real); err != nil {
		return "", "", err
	}
	trimmed := strings.TrimRight(src, string(filepath.Separator))
	dir, name := ".", trimmed
	if i := strings.LastIndex(trimmed, string(filepath.Separator)); i >= 0 {
		dir, name = trimmed[:i+1], trimmed[i+1:]
	}
	if name == "" || name == "." || name == ".." {
		// It names a folder by where it leads.
		return real, real, nil
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return "", "", err
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return "", "", err
	}
	return filepath.Join(dir, name), real, nil
}

func hostFile(p, dest string, q *quota) (api.ProfileFile, error) {
	if q.files == 0 {
		return api.ProfileFile{}, fmt.Errorf("a profile holds at most %d files", api.MaxProfileFiles)
	}
	// Opened without waiting, so that a named pipe cannot hold the command
	// up, and checked to be a regular file once open.
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return api.ProfileFile{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return api.ProfileFile{}, err
	}
	if !fi.Mode().IsRegular() {
		return api.ProfileFile{}, fmt.Errorf("%s is not a regular file", p)
	}
	limit := min(int64(api.MaxProfileFileSize), q.bytes)
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return api.ProfileFile{}, err
	}
	if int64(len(b)) > limit {
		if limit < api.MaxProfileFileSize {
			return api.ProfileFile{}, fmt.Errorf("the files are more than %d MiB in all, the most a profile can hold", api.MaxProfileSize>>20)
		}
		return api.ProfileFile{}, fmt.Errorf("%s is larger than %d MiB, the most a profile file can be", p, api.MaxProfileFileSize>>20)
	}
	q.files--
	q.bytes -= int64(len(b))
	return api.ProfileFile{Path: dest, Mode: uint32(fi.Mode().Perm()), Content: b}, nil
}

// claudeFile says whether a path relative to a home folder is Claude Code's
// own: .claude and what is in it, and .claude.json with its backups.
func claudeFile(rel string) bool {
	first, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	return first == ".claude" || strings.HasPrefix(first, ".claude.json")
}

// claudePlace says whether a path, with its links resolved, is in a place
// Claude Code keeps its own files: a folder named .claude, a .claude.json,
// or the folder CLAUDE_CONFIG_DIR names. This holds wherever it is, so that
// a link cannot lead around the names.
func claudePlace(p string) bool {
	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if part == ".claude" || strings.HasPrefix(part, ".claude.json") {
			return true
		}
	}
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			dir = r
		}
		if rel := relTo(dir, p); rel != "" {
			return true
		}
	}
	return false
}

// relTo returns p relative to dir, or "" when it is not under it.
func relTo(dir, p string) string {
	rel, err := filepath.Rel(dir, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return rel
}
