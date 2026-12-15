package environment

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/store"
)

// A Profile is a set of files for an Environment's HOME and of environment
// variables, kept by Habitat so that it can be copied into Environments
// (design 6.4). Applying one copies it: the Environment can change what it
// got, and a later change of the Profile does not reach it.
//
// Profiles hold what the tools in an Environment need, keys and tokens
// included. The agent in an Environment can read all of it, as those tools
// must. What a Profile cannot hold is Claude Code's own login and settings,
// which every Environment shares (design 6.2).

// MaxManifestProfiles bounds the profiles a manifest can name.
const MaxManifestProfiles = 16

var varNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// reservedVars are set by the container or by Habitat. Setting them for
// every process would break the shell or the sessions.
var reservedVars = map[string]bool{
	"HOME": true, "PATH": true, "USER": true, "LOGNAME": true, "SHELL": true,
	"TERM": true, "PWD": true, "HOSTNAME": true,
}

// ValidateVarName checks the name of an environment variable that a
// Profile or an Environment sets.
func ValidateVarName(k string) error {
	if !varNameRE.MatchString(k) {
		return invalid("%q is not a valid variable name: use letters, digits and underscores, not starting with a digit", k)
	}
	if reservedVars[k] {
		return invalid("%s cannot be set: the environment sets it itself. To add to PATH, put programs in %s/bin", k, ToolsDir)
	}
	for _, p := range []string{"CLAUDE_", "ANTHROPIC_"} {
		if strings.HasPrefix(k, p) {
			return invalid("%s cannot be set: variables starting with %s belong to Claude Code, whose login and settings every environment shares", k, p)
		}
	}
	if strings.HasPrefix(k, "HABITAT_") {
		return invalid("%s cannot be set: variables starting with HABITAT_ belong to Habitat", k)
	}
	return nil
}

func validVar(k, v string) error {
	if err := ValidateVarName(k); err != nil {
		return err
	}
	if len(v) > api.MaxVarValue || strings.ContainsRune(v, 0) {
		return invalid("the value of %s is longer than %d bytes or contains a NUL", k, api.MaxVarValue)
	}
	return nil
}

func checkVars(vars map[string]string) error {
	size := 0
	for k, v := range vars {
		size += len(k) + len(v)
	}
	if len(vars) > api.MaxVars || size > api.MaxVarsSize {
		return invalid("at most %d variables of %d bytes in all can be set", api.MaxVars, api.MaxVarsSize)
	}
	return nil
}

// ValidateHomePath checks the path of a file in HOME, as a Profile names it:
// relative, with slashes, and with nothing to shorten.
func ValidateHomePath(p string) error {
	if p == "" || len(p) > 1024 || !utf8.ValidString(p) || strings.ContainsRune(p, 0) ||
		strings.HasPrefix(p, "/") || path.Clean(p) != p || p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return invalid("%q is not a valid path: give one relative to HOME, such as .ssh/config", p)
	}
	if strings.Count(p, "/") >= 32 {
		return invalid("%q is nested too deeply", p)
	}
	first, _, _ := strings.Cut(p, "/")
	if first == ".claude" || strings.HasPrefix(first, ".claude.json") {
		return invalid("%s belongs to Claude Code, whose login and settings every environment shares. A profile cannot hold it", p)
	}
	return nil
}

func validProfileName(name string) error {
	if err := ValidateName(name); err != nil {
		return invalid("profile %s", strings.TrimPrefix(err.Error(), api.ErrInvalid.Error()+": "))
	}
	return nil
}

// fileMode keeps the permission bits and lets the owner read the file.
func fileMode(m uint32) uint32 {
	m &= 0o777
	if m == 0 {
		m = 0o600
	}
	return m | 0o400
}

// checkProfile checks the limits of a whole Profile, and that no file of it
// is in the place of a folder another one needs.
func checkProfile(p *store.Profile) error {
	if len(p.Files) > api.MaxProfileFiles {
		return invalid("a profile holds at most %d files", api.MaxProfileFiles)
	}
	var size int64
	paths := map[string]bool{}
	for _, f := range p.Files {
		size += int64(len(f.Content))
		paths[f.Path] = true
	}
	if size > api.MaxProfileSize {
		return invalid("the files of a profile are at most %d MiB in all", api.MaxProfileSize>>20)
	}
	for _, f := range p.Files {
		for d := path.Dir(f.Path); d != "."; d = path.Dir(d) {
			if paths[d] {
				return invalid("%s is a file of the profile, so it cannot also be the folder of %s", d, f.Path)
			}
		}
	}
	return checkVars(p.Vars)
}

func profileNotFound(name string) error {
	return fmt.Errorf("%w: no profile named %q. To see them: habitat profile list", api.ErrNotFound, name)
}

func (m *Manager) loadProfile(ctx context.Context, name string) (store.Profile, error) {
	if err := validProfileName(name); err != nil {
		return store.Profile{}, err
	}
	p, err := m.st.Profile(ctx, name)
	if errors.Is(err, store.ErrNoProfile) {
		return p, profileNotFound(name)
	}
	return p, err
}

func profileView(p *store.Profile) api.Profile {
	v := api.Profile{
		Name:      p.Name,
		Files:     []api.ProfileFileInfo{},
		Vars:      sortedKeys(p.Vars),
		CreatedAt: p.CreatedAt.Format(time.RFC3339),
		UpdatedAt: p.UpdatedAt.Format(time.RFC3339),
	}
	for _, f := range p.Files {
		v.Files = append(v.Files, api.ProfileFileInfo{Path: f.Path, Mode: f.Mode, Size: len(f.Content)})
	}
	return v
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// putFile adds f to p, replacing a file with the same path.
func putFile(p *store.Profile, f store.ProfileFile) {
	i, found := slices.BinarySearchFunc(p.Files, f.Path, func(x store.ProfileFile, t string) int { return strings.Compare(x.Path, t) })
	if found {
		p.Files[i] = f
		return
	}
	p.Files = slices.Insert(p.Files, i, f)
}

// Profiles lists every Profile.
func (m *Manager) Profiles(ctx context.Context) ([]api.ProfileInfo, error) {
	list, err := m.st.Profiles(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]api.ProfileInfo, 0, len(list))
	for _, p := range list {
		out = append(out, api.ProfileInfo{Name: p.Name, Files: p.Files, Size: p.Size, Vars: p.Vars, UpdatedAt: p.UpdatedAt.Format(time.RFC3339)})
	}
	return out, nil
}

// Profile returns one Profile, without file contents or variable values.
func (m *Manager) Profile(ctx context.Context, name string) (api.Profile, error) {
	p, err := m.loadProfile(ctx, name)
	if err != nil {
		return api.Profile{}, err
	}
	return profileView(&p), nil
}

// ProfileChange makes a Profile or changes one: what it is to lose is
// taken out, then what it is to get is put in.
func (m *Manager) ProfileChange(ctx context.Context, name string, req api.ProfileChange) (api.Profile, error) {
	if err := validProfileName(name); err != nil {
		return api.Profile{}, err
	}
	for _, f := range req.Files {
		if err := ValidateHomePath(f.Path); err != nil {
			return api.Profile{}, err
		}
		if len(f.Content) > api.MaxProfileFileSize {
			return api.Profile{}, invalid("%s is larger than %d MiB", f.Path, api.MaxProfileFileSize>>20)
		}
	}
	for k, v := range req.Vars {
		if err := validVar(k, v); err != nil {
			return api.Profile{}, err
		}
	}
	m.profileMu.Lock()
	defer m.profileMu.Unlock()
	p := store.Profile{Name: name, Vars: map[string]string{}}
	if !req.Create {
		var err error
		if p, err = m.loadProfile(ctx, name); err != nil {
			return api.Profile{}, err
		}
	}
	for _, r := range req.RemoveFiles {
		r = strings.TrimSuffix(r, "/")
		n := len(p.Files)
		p.Files = slices.DeleteFunc(p.Files, func(f store.ProfileFile) bool {
			return f.Path == r || strings.HasPrefix(f.Path, r+"/")
		})
		if len(p.Files) == n {
			return api.Profile{}, invalid("profile %q has no file %s", name, r)
		}
	}
	for _, k := range req.RemoveVars {
		if _, ok := p.Vars[k]; !ok {
			return api.Profile{}, invalid("profile %q has no variable %s", name, k)
		}
		delete(p.Vars, k)
	}
	for _, f := range req.Files {
		putFile(&p, store.ProfileFile{Path: f.Path, Mode: fileMode(f.Mode), Content: f.Content})
	}
	for k, v := range req.Vars {
		p.Vars[k] = v
	}
	if err := checkProfile(&p); err != nil {
		return api.Profile{}, err
	}
	if err := m.st.SaveProfile(ctx, &p, req.Create); err != nil {
		if errors.Is(err, store.ErrProfileExists) {
			return api.Profile{}, fmt.Errorf("%w: a profile named %q already exists. To add to it: habitat profile add %s", api.ErrConflict, name, name)
		}
		if errors.Is(err, store.ErrNoProfile) {
			return api.Profile{}, profileNotFound(name)
		}
		return api.Profile{}, err
	}
	return profileView(&p), nil
}

// ProfileDelete deletes a Profile. What it gave Environments stays there.
func (m *Manager) ProfileDelete(ctx context.Context, name string) error {
	if err := validProfileName(name); err != nil {
		return err
	}
	m.profileMu.Lock()
	defer m.profileMu.Unlock()
	ok, err := m.st.DeleteProfile(ctx, name)
	if err == nil && !ok {
		return profileNotFound(name)
	}
	return err
}

// ProfileCapture copies files from an Environment's HOME and variables of
// the Environment into a Profile, which is made if there is none.
func (m *Manager) ProfileCapture(ctx context.Context, name string, req api.CaptureProfile) (api.CaptureResult, error) {
	var res api.CaptureResult
	if err := validProfileName(name); err != nil {
		return res, err
	}
	if len(req.Paths) == 0 && len(req.Vars) == 0 && !req.AllVars {
		return res, invalid("say what to take: files of HOME with --path, variables with --env or --all-env")
	}
	for _, p := range req.Paths {
		if err := ValidateHomePath(strings.TrimSuffix(p, "/")); err != nil {
			return res, err
		}
	}
	var files []store.ProfileFile
	vars := map[string]string{}
	// The Environment's lock keeps it from being deleted while it is read.
	_, err := m.operate(ctx, req.From, func(ctx context.Context, e *store.Environment) error {
		if e.Phase == PhaseDeleting {
			return fmt.Errorf("%w: environment %q is being deleted", api.ErrConflict, e.Name)
		}
		var err error
		if files, res.Taken, res.Skipped, err = m.readHome(e, req.Paths); err != nil {
			return err
		}
		have, err := m.st.EnvironmentVars(ctx, e.ID)
		if err != nil {
			return err
		}
		for _, k := range req.Vars {
			v, ok := have[k]
			if !ok {
				return invalid("environment %q has no variable %s. To see its variables: habitat env vars %s", e.Name, k, e.Name)
			}
			vars[k] = v
		}
		if req.AllVars {
			for k, v := range have {
				vars[k] = v
			}
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	m.profileMu.Lock()
	defer m.profileMu.Unlock()
	p, err := m.st.Profile(ctx, name)
	create := errors.Is(err, store.ErrNoProfile)
	if err != nil && !create {
		return res, err
	}
	for _, f := range files {
		putFile(&p, f)
	}
	for k, v := range vars {
		p.Vars[k] = v
	}
	if err := checkProfile(&p); err != nil {
		return res, err
	}
	if err := m.st.SaveProfile(ctx, &p, create); err != nil {
		return res, err
	}
	res.Profile = profileView(&p)
	return res, nil
}

// readHome reads files from the Environment's HOME. A folder is read with
// what is in it. Symbolic links and what is not a regular file are left out
// and said so.
//
// HOME is the agent's to change, so it is read through os.Root: nothing in
// it, a symbolic link included, can make this read outside of it.
func (m *Manager) readHome(e *store.Environment, paths []string) (files []store.ProfileFile, taken, skipped []string, err error) {
	if len(paths) == 0 {
		return nil, nil, nil, nil
	}
	root, err := os.OpenRoot(filepath.Join(m.dir(e.ID), "home"))
	if err != nil {
		return nil, nil, nil, err
	}
	defer root.Close()
	seen := map[string]bool{}
	// What is read counts against the most a profile can hold as it is
	// read, so that no more than that is ever held in memory.
	var total int64
	read := func(p string) error {
		if seen[p] {
			return nil
		}
		seen[p] = true
		if len(files) == api.MaxProfileFiles {
			return invalid("a profile holds at most %d files", api.MaxProfileFiles)
		}
		limit := min(int64(api.MaxProfileFileSize), api.MaxProfileSize-total)
		content, mode, err := readRegular(root, p, limit)
		if errors.Is(err, errNotRegular) {
			skipped = append(skipped, p+" (not a regular file)")
			return nil
		}
		if errors.Is(err, errTooLarge) {
			if limit < api.MaxProfileFileSize {
				return invalid("the files are more than %d MiB in all, the most a profile can hold", api.MaxProfileSize>>20)
			}
			return invalid("%s is larger than %d MiB", p, api.MaxProfileFileSize>>20)
		}
		if err != nil {
			return err
		}
		total += int64(len(content))
		files = append(files, store.ProfileFile{Path: p, Mode: fileMode(mode), Content: content})
		taken = append(taken, p)
		return nil
	}
	for _, p := range paths {
		p = strings.TrimSuffix(p, "/")
		fi, err := root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, nil, invalid("%s is not in the HOME of %s", p, e.Name)
		}
		if err != nil {
			return nil, nil, nil, err
		}
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			skipped = append(skipped, p+" (a symbolic link)")
		case fi.Mode().IsRegular():
			if err := read(p); err != nil {
				return nil, nil, nil, err
			}
		case fi.IsDir():
			err := fs.WalkDir(root.FS(), p, func(q string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if q != p && ValidateHomePath(q) != nil {
					skipped = append(skipped, q+" (a profile cannot hold it)")
					if d.IsDir() {
						return fs.SkipDir
					}
					return nil
				}
				switch {
				case d.IsDir():
					return nil
				case d.Type()&fs.ModeSymlink != 0:
					skipped = append(skipped, q+" (a symbolic link)")
					return nil
				case !d.Type().IsRegular():
					skipped = append(skipped, q+" (not a regular file)")
					return nil
				}
				return read(q)
			})
			if err != nil {
				return nil, nil, nil, err
			}
		default:
			skipped = append(skipped, p+" (not a regular file)")
		}
	}
	return files, taken, skipped, nil
}

var (
	errNotRegular = errors.New("not a regular file")
	errTooLarge   = errors.New("too large")
)

// readRegular reads a regular file of root, at most limit bytes. It is
// opened without waiting, so that a named pipe put in its place cannot hold
// the caller up, and it is checked to be a regular file once open.
func readRegular(root *os.Root, p string, limit int64) ([]byte, uint32, error) {
	f, err := root.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() {
		return nil, 0, errNotRegular
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, 0, err
	}
	if int64(len(b)) > limit {
		return nil, 0, errTooLarge
	}
	return b, uint32(fi.Mode().Perm()), nil
}

// ProfileApply copies a Profile into an Environment.
func (m *Manager) ProfileApply(ctx context.Context, name string, req api.ApplyProfile) (api.ApplyResult, error) {
	var res api.ApplyResult
	p, err := m.loadProfile(ctx, req.Profile)
	if err != nil {
		return res, err
	}
	_, err = m.operate(ctx, name, func(ctx context.Context, e *store.Environment) error {
		if e.Phase == PhaseDeleting {
			return fmt.Errorf("%w: environment %q is being deleted", api.ErrConflict, e.Name)
		}
		res, err = m.applyProfile(ctx, e, &p, req.Force)
		return err
	})
	return res, err
}

// applyProfile copies a Profile's files into the Environment's HOME and its
// variables into the Environment's. A file or variable that the
// Environment has with other content is replaced only with force; without,
// nothing is changed and the differences are reported. It is called with
// the Environment's lock held.
func (m *Manager) applyProfile(ctx context.Context, e *store.Environment, p *store.Profile, force bool) (api.ApplyResult, error) {
	res := api.ApplyResult{Written: []string{}, Vars: []string{}}
	have, err := m.st.EnvironmentVars(ctx, e.ID)
	if err != nil {
		return res, err
	}
	var differ []string
	vars := map[string]string{}
	for k, v := range have {
		vars[k] = v
	}
	for _, k := range sortedKeys(p.Vars) {
		v := p.Vars[k]
		if old, ok := have[k]; ok && old == v {
			continue
		} else if ok && !force {
			differ = append(differ, "variable "+k+" has another value")
			continue
		}
		vars[k] = v
		res.Vars = append(res.Vars, k)
	}
	if err := checkVars(vars); err != nil {
		return res, err
	}
	var root *os.Root
	var write []store.ProfileFile
	if len(p.Files) > 0 {
		// HOME is filled from the image when the container is first made,
		// and only if it is empty: files put in before would stop that.
		if e.Phase != PhaseRunning || !m.running(ctx, e) {
			return res, fmt.Errorf("%w: environment %q is not running, and files are copied into it only while it runs. Start it with: habitat env start %s", api.ErrConflict, e.Name, e.Name)
		}
		if root, err = os.OpenRoot(filepath.Join(m.dir(e.ID), "home")); err != nil {
			return res, err
		}
		defer root.Close()
		for _, f := range p.Files {
			same, why, err := compareHomeFile(root, f)
			switch {
			case err != nil:
				return res, err
			case same:
				res.Unchanged = append(res.Unchanged, f.Path)
				continue
			case why == "":
			case strings.HasPrefix(why, "!"):
				// Not even with force: what is there is not a file to replace.
				return res, fmt.Errorf("%w: %s %s in environment %q. Move it out of the way first", api.ErrConflict, f.Path, why[1:], e.Name)
			case !force:
				differ = append(differ, f.Path+" "+why)
				continue
			}
			write = append(write, f)
			res.Written = append(res.Written, f.Path)
		}
	}
	if len(differ) > 0 {
		const shown = 20
		list := differ
		more := ""
		if len(list) > shown {
			more = fmt.Sprintf("\n  and %d more", len(list)-shown)
			list = list[:shown]
		}
		return res, fmt.Errorf("%w: environment %q already has these, with other content:\n  %s%s\nNothing was changed. To replace them with those of the profile: habitat profile apply %s %s --force",
			api.ErrConflict, e.Name, strings.Join(list, "\n  "), more, p.Name, e.Name)
	}
	for _, f := range write {
		if err := m.writeHomeFile(root, f); err != nil {
			return res, fmt.Errorf("copy %s into environment %q: %w", f.Path, e.Name, err)
		}
	}
	if len(res.Vars) > 0 {
		if err := m.st.SaveEnvironmentVars(ctx, e.ID, vars); err != nil {
			return res, err
		}
	}
	m.log.Info("profile applied", "profile", p.Name, "environment", e.Name, "files", len(res.Written), "vars", len(res.Vars))
	return res, nil
}

// compareHomeFile says whether HOME has f as it is. If not, why says what
// is there instead, empty when nothing is; it starts with "!" when what is
// there cannot be replaced by a file.
func compareHomeFile(root *os.Root, f store.ProfileFile) (same bool, why string, err error) {
	// Each folder on the way must be one, or be made one.
	for d := path.Dir(f.Path); d != "."; d = path.Dir(d) {
		fi, err := root.Stat(d)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, "", err
		}
		if !fi.IsDir() {
			return false, "!cannot be made: " + d + " is not a folder", nil
		}
	}
	fi, err := root.Lstat(f.Path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, "", nil
	case err != nil:
		return false, "", err
	case fi.IsDir():
		return false, "!is a folder", nil
	case fi.Mode()&fs.ModeSymlink != 0:
		return false, "is a symbolic link", nil
	case !fi.Mode().IsRegular():
		return false, "is not a regular file", nil
	}
	content, mode, err := readRegular(root, f.Path, api.MaxProfileFileSize)
	switch {
	case errors.Is(err, errTooLarge), errors.Is(err, errNotRegular):
		return false, "differs", nil
	case err != nil:
		return false, "", err
	case !bytes.Equal(content, f.Content):
		return false, "differs", nil
	case mode != f.Mode:
		return false, fmt.Sprintf("has mode %04o, not %04o", mode, f.Mode), nil
	}
	return true, "", nil
}

// writeHomeFile puts f into HOME, owned by the Environment's user. It is
// written to a new file first and then renamed into place, which replaces
// a symbolic link there instead of writing where it points.
func (m *Manager) writeHomeFile(root *os.Root, f store.ProfileFile) error {
	dir := path.Dir(f.Path)
	if dir != "." {
		parts := strings.Split(dir, "/")
		for i := range parts {
			d := strings.Join(parts[:i+1], "/")
			err := root.Mkdir(d, 0o700)
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			if err != nil {
				return err
			}
			if err := root.Lchown(d, m.cfg.UID, m.cfg.GID); err != nil {
				return err
			}
		}
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	tmp := path.Join(dir, ".habitat-"+hex.EncodeToString(b)+".tmp")
	out, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = out.Write(f.Content)
	if err == nil {
		err = out.Chown(m.cfg.UID, m.cfg.GID)
	}
	if err == nil {
		err = out.Chmod(fs.FileMode(f.Mode))
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = root.Rename(tmp, f.Path)
	}
	if err != nil {
		root.Remove(tmp)
	}
	return err
}

// Vars returns the names of the Environment's variables.
func (m *Manager) Vars(ctx context.Context, name string) (api.Vars, error) {
	e, err := m.byName(ctx, name)
	if err != nil {
		return api.Vars{}, err
	}
	vars, err := m.st.EnvironmentVars(ctx, e.ID)
	if err != nil {
		return api.Vars{}, err
	}
	return api.Vars{Names: sortedKeys(vars)}, nil
}

// VarsChange sets and unsets variables of an Environment. They reach the
// sessions and commands started after.
func (m *Manager) VarsChange(ctx context.Context, name string, req api.ChangeVars) (api.Vars, error) {
	for k, v := range req.Set {
		if err := validVar(k, v); err != nil {
			return api.Vars{}, err
		}
	}
	var out api.Vars
	_, err := m.operate(ctx, name, func(ctx context.Context, e *store.Environment) error {
		vars, err := m.st.EnvironmentVars(ctx, e.ID)
		if err != nil {
			return err
		}
		for _, k := range req.Unset {
			if _, ok := vars[k]; !ok {
				return invalid("environment %q has no variable %s", e.Name, k)
			}
			delete(vars, k)
		}
		for k, v := range req.Set {
			vars[k] = v
		}
		if err := checkVars(vars); err != nil {
			return err
		}
		if err := m.st.SaveEnvironmentVars(ctx, e.ID, vars); err != nil {
			return err
		}
		out.Names = sortedKeys(vars)
		return nil
	})
	return out, err
}

// processEnv is what a session or command in the Environment starts with:
// the Environment's variables, and over them what Habitat sets itself.
func (m *Manager) processEnv(ctx context.Context, e *store.Environment, own map[string]string) (map[string]string, error) {
	vars, err := m.st.EnvironmentVars(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	for k, v := range own {
		vars[k] = v
	}
	if len(vars) == 0 {
		return nil, nil
	}
	return vars, nil
}

// applyManifestProfiles copies the profiles a new Environment's manifest
// names into it, in order, each replacing what the one before gave. What
// cannot be done is returned as warnings: the Environment exists all the
// same.
func (m *Manager) applyManifestProfiles(ctx context.Context, e *store.Environment, profiles []store.Profile) []string {
	if len(profiles) == 0 {
		return nil
	}
	if e.Phase != PhaseRunning {
		names := make([]string, len(profiles))
		for i, p := range profiles {
			names[i] = p.Name
		}
		return []string{fmt.Sprintf("profiles %s were not applied, because the environment is not running. Once it runs: habitat profile apply <profile> %s", strings.Join(names, ", "), e.Name)}
	}
	var warnings []string
	for i := range profiles {
		if _, err := m.applyProfile(ctx, e, &profiles[i], true); err != nil {
			warnings = append(warnings, fmt.Sprintf("profile %s was not applied: %v", profiles[i].Name, err))
		}
	}
	return warnings
}
