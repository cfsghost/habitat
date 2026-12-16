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
	var specs []string
	var tmpl []*template
	yes := false
	for i := 2; i < len(args); {
		if v, n, ok, err := flagValue(args, i, "file"); ok {
			if err != nil {
				return nil, nil, err
			}
			specs = append(specs, v)
			i += n
			continue
		}
		if v, n, ok, err := flagValue(args, i, "template"); ok {
			if err != nil {
				return nil, nil, err
			}
			t, err := findTemplate(v)
			if err != nil {
				return nil, nil, err
			}
			tmpl = append(tmpl, t)
			i += n
			continue
		}
		if args[i] == "--yes" || args[i] == "-yes" || args[i] == "-y" {
			yes = true
			i++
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
	if args[1] == "add" && len(specs) == 0 && len(req.Vars) == 0 && len(tmpl) == 0 {
		return nil, nil, errors.New("say what to add with --file, --env or --template")
	}
	if len(out) == 2 && len(tmpl) > 0 {
		out = append(out, tmpl[0].Name) // named as its template
	}
	if len(out) != 3 {
		return nil, nil, fmt.Errorf("expected exactly one profile name, got %d", len(out)-2)
	}
	own := req.Vars
	req.Vars = nil
	// Everything is found and looked at first, and read only after that,
	// once whoever runs the command has seen what it is where that is asked.
	g := &guard{}
	var srcs []source
	var shown []found
	var set []string
	if len(tmpl) > 0 {
		shown, set = templateItems(tmpl)
		if len(shown) == 0 && len(set) == 0 {
			var names []string
			for _, t := range tmpl {
				names = append(names, t.Name)
			}
			return nil, nil, fmt.Errorf("nothing template %s takes is on this computer. To see what it takes: habitat profile template show %s", strings.Join(names, " or "), tmpl[0].Name)
		}
		home, _ := os.UserHomeDir()
		kept := shown[:0]
		for _, it := range shown {
			src, err := resolveSource(it.src+":"+it.dest, g)
			if errors.Is(err, errClaudeFile) {
				fmt.Fprintf(os.Stderr, "habitat: skipped %s: it belongs to Claude Code, whose login and settings every environment shares\n", tilde(home, it.src))
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			if src.link {
				it.real = src.real
			}
			kept = append(kept, it)
			srcs = append(srcs, src)
		}
		shown = kept
	}
	var links []source
	for _, spec := range specs {
		src, err := resolveSource(spec, g)
		if err != nil {
			return nil, nil, err
		}
		if src.link {
			links = append(links, src)
		}
		srcs = append(srcs, src)
	}
	// A link can lead somewhere else than its name says: where it leads is
	// shown before anything is read.
	if len(tmpl) > 0 || len(links) > 0 {
		home, _ := os.UserHomeDir()
		fmt.Fprintf(os.Stderr, "For profile %s, from this computer:\n", out[2])
		if len(tmpl) > 0 {
			printFound(os.Stderr, home, shown, set)
		}
		if len(links) > 0 {
			fmt.Fprintln(os.Stderr, "Links, and the files they lead to, which are what is read:")
			for _, l := range links {
				fmt.Fprintf(os.Stderr, "  %s -> %s\n", tilde(home, l.src), tilde(home, l.real))
			}
		}
		if !yes {
			if err := confirm(fmt.Sprintf("Read these into profile %s?", out[2])); err != nil {
				return nil, nil, err
			}
		}
	}
	q := newQuota()
	for _, src := range srcs {
		files, err := src.read(q, g)
		if err != nil {
			return nil, nil, err
		}
		req.Files = append(req.Files, files...)
	}
	// What is given by hand takes the place of what templates take for the
	// same path or variable.
	if len(set) > 0 || len(own) > 0 {
		req.Vars = map[string]string{}
	}
	for _, v := range set {
		req.Vars[v] = os.Getenv(v)
	}
	for k, v := range own {
		req.Vars[k] = v
	}
	req.Files = uniqueFiles(req.Files)
	checkFiles(os.Stderr, tmpl, req.Files, req.Vars)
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

var (
	errClaudeFile = errors.New("belongs to Claude Code, whose login and settings every environment shares. A profile cannot hold it")
	errNoFiles    = errors.New("has no files")
)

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

// source is a file or folder of this computer to read into a profile,
// found and looked at, and not read yet.
type source struct {
	src  string // as it was given
	dest string // its path in HOME
	real string // what it is, with every link followed
	link bool   // a link is on the way to it
}

// resolveSource finds a file or folder of this computer, given as SRC or
// SRC:DEST, DEST being its path in the environment's HOME. Without DEST it
// goes where it is under the home folder of this computer.
//
// SRC is followed as the system would follow it: a symbolic link in it is
// followed before a .. after it is. It is refused when it is Claude Code's,
// by the place it really is as much as by its name, and when the way to it
// passes through a folder an environment can change: there, an agent could
// put a link that leads to any other file of this computer.
func resolveSource(spec string, g *guard) (source, error) {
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
	at, err := locate(src)
	if err != nil {
		return source{}, err
	}
	real, passed, _, err := trace(src)
	if err != nil {
		return source{}, err
	}
	if dest == "" {
		rel := relTo(realHome, at)
		if rel == "" || rel == "." {
			return source{}, fmt.Errorf("%s is not under your home folder: say where it goes in HOME, as %s:PATH-IN-HOME", src, src)
		}
		dest = filepath.ToSlash(rel)
	}
	dest = path.Clean(strings.TrimPrefix(dest, "~/"))
	// Claude Code's own files are not even read: every environment shares
	// its login and settings, and a profile cannot hold them.
	if claudeFile(dest) || (realHome != "" && claudeFile(relTo(realHome, at))) || claudePlace(real) {
		return source{}, fmt.Errorf("%s %w", src, errClaudeFile)
	}
	if err := g.check(src, append(passed, real)...); err != nil {
		return source{}, err
	}
	if _, err := os.Stat(real); err != nil {
		return source{}, err
	}
	// The file named being a link is shown. Links in the folders on the way,
	// such as /var on macOS, are not: at already has them followed.
	return source{src: src, dest: dest, real: real, link: real != at}, nil
}

// read reads the source. A folder is read with what is in it, leaving out
// what an environment can change, links that lead out of the folder, and
// Claude Code's files.
func (s source) read(q *quota, g *guard) ([]api.ProfileFile, error) {
	fi, err := os.Stat(s.real)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		f, err := hostFile(s.real, s.dest, q)
		if err != nil {
			return nil, err
		}
		return []api.ProfileFile{f}, nil
	}
	root := s.real
	var out []api.ProfileFile
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		to := path.Join(s.dest, filepath.ToSlash(rel))
		skip := func(why string) error {
			fmt.Fprintf(os.Stderr, "habitat: skipped %s: %s\n", p, why)
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if claudeFile(to) || claudePlace(p) {
			return skip("Claude Code's own, which a profile cannot hold")
		}
		if w := g.writable(p); w != "" {
			return skip("an environment can change " + w)
		}
		if d.IsDir() {
			return nil
		}
		from := p
		if d.Type()&fs.ModeSymlink != 0 {
			target, passed, _, err := trace(p)
			var fi fs.FileInfo
			if err == nil {
				fi, err = os.Stat(target)
			}
			switch {
			case err != nil || !fi.Mode().IsRegular():
				return skip("a link that does not lead to a file")
			case claudePlace(target):
				return skip("it leads to Claude Code's own files, which a profile cannot hold")
			case !inside(target, root):
				return skip("a link that leads out of the folder. To take that file, name it with --file")
			}
			for _, x := range passed {
				if w := g.writable(x); w != "" {
					return skip("the way to it passes through " + w + ", which an environment can change")
				}
			}
			from = target
		} else if !d.Type().IsRegular() {
			return skip("not a regular file")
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
		return nil, fmt.Errorf("%s %w", s.src, errNoFiles)
	}
	return out, nil
}

// trace follows p as the system does, one name at a time, and returns
// what it leads to, every path it passed on the way, links and what they
// lead to included, and how many links it followed.
func trace(p string) (real string, passed []string, links int, err error) {
	if !filepath.IsAbs(p) {
		wd, err := os.Getwd()
		if err != nil {
			return "", nil, 0, err
		}
		p = wd + string(filepath.Separator) + p
	}
	sep := string(filepath.Separator)
	dest, rest := sep, p
	for rest != "" {
		var name string
		name, rest, _ = strings.Cut(rest, sep)
		switch name {
		case "", ".":
			continue
		case "..":
			// dest has no links in it, so its parent is the one the
			// system goes to.
			dest = filepath.Dir(dest)
			continue
		}
		next := filepath.Join(dest, name)
		passed = append(passed, next)
		fi, err := os.Lstat(next)
		if err != nil {
			return "", nil, 0, err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			dest = next
			continue
		}
		if links++; links > 40 {
			return "", nil, 0, fmt.Errorf("%s: too many links", p)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", nil, 0, err
		}
		if filepath.IsAbs(target) {
			dest = sep
		}
		rest = target + sep + rest
	}
	return dest, passed, links, nil
}

// locate returns where src is named: the folder it is in with every link
// resolved, and its own name. It is not made by shortening the path as
// written, which would take a .. back across a link instead of out of
// where the link leads.
func locate(src string) (string, error) {
	trimmed := strings.TrimRight(src, string(filepath.Separator))
	dir, name := ".", trimmed
	if i := strings.LastIndex(trimmed, string(filepath.Separator)); i >= 0 {
		dir, name = trimmed[:i+1], trimmed[i+1:]
	}
	if name == "" || name == "." || name == ".." {
		// It names a folder by where it leads.
		real, _, _, err := trace(src)
		return real, err
	}
	dir, _, _, err := trace(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// guard knows the folders of this computer that a container of Habitat
// can change: what an agent may have put there is not to be trusted.
type guard struct {
	folders []folder
	loaded  bool
	memo    map[string]string // what writable said of a folder
}

// folder is a folder of this computer, known by what it is and not only by
// how it is written: on a file system that does not tell letter cases or
// forms of the same letter apart, one folder has many names.
type folder struct {
	path string
	fi   os.FileInfo // nil when it cannot be looked at
}

func newFolder(p string) folder {
	fi, err := os.Stat(p)
	if err != nil || !fi.IsDir() {
		return folder{path: p}
	}
	return folder{path: p, fi: fi}
}

// is returns the one of folders that p is, or nil. It is compared by what
// it is, which holds on any file system, and by how it is written, for a
// folder that cannot be looked at.
func is(p string, folders []folder) *folder {
	var fi os.FileInfo
	for i := range folders {
		if folders[i].path == p {
			return &folders[i]
		}
		if folders[i].fi == nil {
			continue
		}
		if fi == nil {
			var err error
			if fi, err = os.Stat(p); err != nil || !fi.IsDir() {
				return nil
			}
		}
		if os.SameFile(fi, folders[i].fi) {
			return &folders[i]
		}
	}
	return nil
}

// within returns the one of folders that p is, or is in, or nil. p is
// expected to have no links in the folders above it.
func within(p string, folders []folder) *folder {
	for a := filepath.Clean(p); ; a = filepath.Dir(a) {
		if f := is(a, folders); f != nil {
			return f
		}
		if a == filepath.Dir(a) {
			return nil
		}
	}
}

// writableFolders asks Docker which folders of this computer the
// containers Habitat made have mounted for writing. Docker is asked, not
// the Habitat service, so that a share that was removed and is still
// mounted until the environment is rebuilt is counted too.
var writableFolders = func() ([]string, error) {
	ids, err := docker("ps", "-aq", "--filter", "label=io.habitat.role")
	if err != nil || ids == "" {
		return nil, err
	}
	args := []string{"inspect", "--type", "container", "--format", `{{range .Mounts}}{{if and (eq .Type "bind") .RW}}{{.Source}}{{"\n"}}{{end}}{{end}}`}
	out, err := docker(append(args, strings.Fields(ids)...)...)
	if err != nil {
		// One may have been removed since it was listed: the others are
		// asked one at a time, and only one that is gone is passed over.
		var all []string
		for _, id := range strings.Fields(ids) {
			o, err := docker(append(args, id)...)
			if isNoSuchContainer(err) || isNoSuchObject(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			all = append(all, o)
		}
		out = strings.Join(all, "\n")
	}
	var folders []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			folders = append(folders, line)
		}
	}
	return folders, nil
}

func isNoSuchObject(err error) bool {
	var de *dockerError
	return errors.As(err, &de) && strings.Contains(strings.ToLower(de.msg), "no such object")
}

func (g *guard) load() error {
	if g.loaded {
		return nil
	}
	folders, err := writableFolders()
	if err != nil {
		return fmt.Errorf("cannot tell which folders environments can change, so nothing is read: %w", err)
	}
	for _, f := range folders {
		g.folders = append(g.folders, newFolder(f))
		// Docker Desktop names the folders of a Mac under /host_mnt.
		if c, ok := strings.CutPrefix(f, "/host_mnt/"); ok {
			g.folders = append(g.folders, newFolder("/"+c))
		}
	}
	g.loaded = true
	return nil
}

// writable returns the folder an environment can change that p is in, or
// "". load must have been called.
func (g *guard) writable(p string) string {
	p = filepath.Clean(p)
	if w, ok := g.memo[p]; ok {
		return w
	}
	w := ""
	if f := is(p, g.folders); f != nil {
		w = f.path
	} else if d := filepath.Dir(p); d != p {
		w = g.writable(d)
	}
	if g.memo == nil {
		g.memo = map[string]string{}
	}
	g.memo[p] = w
	return w
}

// check refuses src when any of the paths on the way to it is in a folder
// an environment can change.
func (g *guard) check(src string, paths ...string) error {
	if err := g.load(); err != nil {
		return err
	}
	for _, p := range paths {
		if w := g.writable(p); w != "" {
			return fmt.Errorf("%s is not read: the way to it passes through %s, which an environment can change. An agent there could make it lead to any other file of this computer, such as a key. Copy what you need out of it yourself and name the copy", src, w)
		}
	}
	return nil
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
	return claudeName(first)
}

// claudeName says whether a name is one of Claude Code's: .claude, or
// .claude.json and its backups. Letter case is not looked at, since many
// file systems do not tell .Claude from .claude. On one that does, a
// .Claude is not read either, which costs nothing.
func claudeName(name string) bool {
	name = strings.ToLower(name)
	return name == ".claude" || strings.HasPrefix(name, ".claude.json")
}

// claudePlace says whether a path, with its links resolved, is in a place
// Claude Code keeps its own files: a folder named .claude, a .claude.json,
// or the folder CLAUDE_CONFIG_DIR names. This holds wherever it is, so that
// a link cannot lead around the names.
func claudePlace(p string) bool {
	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if claudeName(part) {
			return true
		}
	}
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			dir = r
		}
		return within(p, []folder{newFolder(dir)}) != nil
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
