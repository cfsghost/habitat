package main

import (
	"bufio"
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"

	"go.yaml.in/yaml/v3"
	"golang.org/x/term"

	"github.com/cfsghost/habitat/internal/api"
)

// A template says what of this computer a profile for a tool is made of:
// files of HOME and variables. It holds no content: what it names is read
// when a profile is made from it, as --file and --env are, and under the
// same rules.
type template struct {
	Name        string          `yaml:"name"`
	Description string          `yaml:"description"`
	Files       []string        `yaml:"files"`
	Vars        []string        `yaml:"vars"`
	Checks      []templateCheck `yaml:"checks"`
}

// A templateCheck points out what is known to work on this computer and
// not in an environment, in a file the profile takes. It changes nothing.
type templateCheck struct {
	File    string `yaml:"file"`
	Pattern string `yaml:"pattern"`
	// Missing says the note is for a file that does not have the pattern.
	Missing bool `yaml:"missing"`
	// Unless names variables of which any, in the profile, makes the note
	// needless.
	Unless []string `yaml:"unless"`
	Note   string   `yaml:"note"`
	re     *regexp.Regexp
}

//go:embed templates/*.yaml
var builtinTemplates embed.FS

var (
	templateNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	templateVarRE  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

// templates returns the templates Habitat comes with, by name.
func templates() ([]*template, error) {
	names, err := fs.Glob(builtinTemplates, "templates/*.yaml")
	if err != nil {
		return nil, err
	}
	var out []*template
	for _, n := range names {
		b, err := builtinTemplates.ReadFile(n)
		if err != nil {
			return nil, err
		}
		t, err := parseTemplate(b)
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", path.Base(n), err)
		}
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b *template) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func findTemplate(name string) (*template, error) {
	list, err := templates()
	if err != nil {
		return nil, err
	}
	for _, t := range list {
		if t.Name == name {
			return t, nil
		}
	}
	return nil, fmt.Errorf("no template named %q. To see them: habitat profile templates", name)
}

// parseTemplate reads a template and holds it to the rules: what it names
// is in HOME, and none of it is Claude Code's.
func parseTemplate(b []byte) (*template, error) {
	var t template
	d := yaml.NewDecoder(bytes.NewReader(b))
	d.KnownFields(true)
	if err := d.Decode(&t); err != nil {
		return nil, err
	}
	if !templateNameRE.MatchString(t.Name) {
		return nil, fmt.Errorf("name %q: lowercase letters, digits and -, at most 32", t.Name)
	}
	if len(t.Files) == 0 && len(t.Vars) == 0 {
		return nil, errors.New("it names no files and no variables")
	}
	for _, f := range t.Files {
		if err := templatePath(f); err != nil {
			return nil, err
		}
	}
	for _, v := range t.Vars {
		if !templateVarRE.MatchString(v) {
			return nil, fmt.Errorf("variable %q is not a valid name", v)
		}
		for _, p := range []string{"CLAUDE_", "ANTHROPIC_", "HABITAT_"} {
			if strings.HasPrefix(strings.ToUpper(v), p) {
				return nil, fmt.Errorf("variable %s: those starting with %s are not a profile's", v, p)
			}
		}
	}
	for i := range t.Checks {
		c := &t.Checks[i]
		if err := templatePath(c.File); err != nil || c.Note == "" {
			return nil, fmt.Errorf("check of %q: it needs a file in HOME and a note", c.File)
		}
		for _, v := range c.Unless {
			if !templateVarRE.MatchString(v) {
				return nil, fmt.Errorf("check of %s: variable %q is not a valid name", c.File, v)
			}
		}
		var err error
		if c.re, err = regexp.Compile(c.Pattern); err != nil || c.Pattern == "" {
			return nil, fmt.Errorf("check of %s: pattern %q: %v", c.File, c.Pattern, err)
		}
	}
	return &t, nil
}

// templatePath holds a path of a template to the rules: relative to HOME,
// written plainly, not Claude Code's. It may end in / for a folder and use
// the wildcards of path.Match.
func templatePath(p string) error {
	q := strings.TrimSuffix(p, "/")
	if q == "" || path.IsAbs(q) || path.Clean(q) != q || q == "." || q == ".." || strings.HasPrefix(q, "../") || strings.HasPrefix(q, "~") {
		return fmt.Errorf("path %q: it must be a plain path in HOME", p)
	}
	if _, err := path.Match(q, ""); err != nil {
		return fmt.Errorf("path %q: %v", p, err)
	}
	// Wildcards only below the first folder, which then cannot be .claude.
	first, _, _ := strings.Cut(q, "/")
	if claudeFile(q) || strings.HasPrefix(strings.ToLower(first), ".claude") || strings.ContainsAny(first, `*?[\`) {
		return fmt.Errorf("path %q: it could be Claude Code's own, which a profile cannot hold. Wildcards are for below the first folder", p)
	}
	return nil
}

// found is what of a template is on this computer.
type found struct {
	src, dest string
	real      string // what it leads to, when a link is on the way
	dir       bool
	files     int
	size      int64
}

// find looks for what the template names in home, by names and sizes
// alone: nothing is read.
func (t *template) find(home string) (items []found, missing []string, set, unset []string) {
	for _, f := range t.Files {
		wantDir := strings.HasSuffix(f, "/")
		pattern := filepath.Join(home, filepath.FromSlash(strings.TrimSuffix(f, "/")))
		matches, _ := filepath.Glob(pattern)
		n := 0
		for _, m := range matches {
			dest := filepath.ToSlash(relTo(home, m))
			if dest == "" || claudeFile(dest) {
				continue
			}
			fi, err := os.Stat(m)
			if err != nil || fi.IsDir() != wantDir || (!wantDir && !fi.Mode().IsRegular()) {
				continue
			}
			it := found{src: m, dest: dest, dir: wantDir, files: 1, size: fi.Size()}
			if wantDir {
				it.files, it.size = 0, 0
				filepath.WalkDir(m, func(p string, d fs.DirEntry, err error) error {
					if err != nil {
						return nil
					}
					if d.IsDir() && claudeFile(d.Name()) {
						return filepath.SkipDir
					}
					if d.Type().IsRegular() {
						if fi, err := d.Info(); err == nil {
							it.files++
							it.size += fi.Size()
						}
					}
					return nil
				})
				if it.files == 0 {
					continue
				}
			}
			items = append(items, it)
			n++
		}
		if n == 0 {
			missing = append(missing, f)
		}
	}
	for _, v := range t.Vars {
		if _, ok := os.LookupEnv(v); ok {
			set = append(set, v)
		} else {
			unset = append(unset, v)
		}
	}
	return items, missing, set, unset
}

// hostOnly runs the commands about templates, which need nothing but this
// computer. It says whether args was one of them.
func hostOnly(args []string) (bool, error) {
	if len(args) < 2 || args[0] != "profile" {
		return false, nil
	}
	switch {
	case args[1] == "templates":
		if len(args) != 2 {
			return true, errors.New("profile templates takes no arguments")
		}
		return true, listTemplates(os.Stdout)
	case args[1] == "template":
		if len(args) != 4 || args[2] != "show" {
			return true, errors.New("usage: habitat profile template show <template>")
		}
		t, err := findTemplate(args[3])
		if err != nil {
			return true, err
		}
		showTemplate(os.Stdout, t)
		return true, nil
	}
	return false, nil
}

func listTemplates(w io.Writer) error {
	list, err := templates()
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tON THIS COMPUTER\tDESCRIPTION")
	for _, t := range list {
		items, _, set, _ := t.find(home)
		on := "nothing"
		if len(items) > 0 || len(set) > 0 {
			files := 0
			for _, it := range items {
				files += it.files
			}
			on = count(files, "file") + ", " + count(len(set), "variable")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", t.Name, on, t.Description)
	}
	tw.Flush()
	fmt.Fprintln(w, "\nTo see what one takes: habitat profile template show <template>")
	fmt.Fprintln(w, "To make a profile from one: habitat profile create <template> --template <template>")
	return nil
}

func showTemplate(w io.Writer, t *template) {
	home, _ := os.UserHomeDir()
	items, missing, set, unset := t.find(home)
	fmt.Fprintf(w, "Template %s: %s\n", t.Name, t.Description)
	printFound(w, home, items, set)
	if len(missing) > 0 {
		fmt.Fprintf(w, "Not on this computer: %s\n", strings.Join(missing, ", "))
	}
	if len(unset) > 0 {
		fmt.Fprintf(w, "Not set in this shell: %s\n", strings.Join(unset, ", "))
	}
	fmt.Fprintf(w, "Nothing has been read. To make a profile of it: habitat profile create %s --template %s\n", t.Name, t.Name)
}

func printFound(w io.Writer, home string, items []found, set []string) {
	if len(items) == 0 && len(set) == 0 {
		fmt.Fprintln(w, "Nothing of it is on this computer.")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if len(items) > 0 {
		fmt.Fprintln(tw, "  FILE OF THIS COMPUTER\tIN HOME\tSIZE")
	}
	for _, it := range items {
		src, dest := tilde(home, it.src), it.dest
		size := humanSize(it.size)
		if it.dir {
			src, dest = src+"/", dest+"/"
		}
		if it.real != "" {
			src += " -> " + tilde(home, it.real)
		}
		if it.dir {
			size = fmt.Sprintf("%s in %s", size, count(it.files, "file"))
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\n", src, dest, size)
	}
	tw.Flush()
	if len(set) > 0 {
		fmt.Fprintf(w, "Variables of this shell: %s\n", strings.Join(set, ", "))
	}
}

func tilde(home, p string) string {
	if rel := relTo(home, p); home != "" && rel != "" {
		return "~/" + filepath.ToSlash(rel)
	}
	return p
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// templateItems returns what the templates find on this computer, by names
// and sizes alone. What several of them take is taken once.
func templateItems(list []*template) (items []found, set []string) {
	home, _ := os.UserHomeDir()
	seen := map[string]bool{}
	for _, t := range list {
		it, _, s, _ := t.find(home)
		for _, x := range it {
			if !seen[x.dest] {
				seen[x.dest] = true
				items = append(items, x)
			}
		}
		for _, v := range s {
			if !seen["$"+v] {
				seen["$"+v] = true
				set = append(set, v)
			}
		}
	}
	return items, set
}

// confirm asks on the terminal, and refuses when there is none to ask on.
func confirm(question string) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return errors.New("there is no terminal to ask on: give --yes to read them without asking")
	}
	fmt.Fprintf(os.Stderr, "%s [y/N] ", question)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
		return errors.New("nothing was read")
	}
	return nil
}

// checkFiles points out what in the files is known to work on this
// computer and not in an environment. It changes nothing.
func checkFiles(w io.Writer, list []*template, files []api.ProfileFile, vars map[string]string) {
	home, _ := os.UserHomeDir()
	said := map[string]bool{}
	note := func(format string, a ...any) {
		if line := fmt.Sprintf(format, a...); !said[line] {
			said[line] = true
			fmt.Fprint(w, line)
		}
	}
	for _, f := range files {
		for _, t := range list {
			for _, c := range t.Checks {
				if ok, _ := path.Match(c.File, f.Path); !ok || slices.ContainsFunc(c.Unless, func(v string) bool { return vars[v] != "" }) {
					continue
				}
				loc := c.re.FindIndex(f.Content)
				switch {
				case c.Missing && loc == nil:
					note("habitat: note: %s: %s\n", f.Path, c.Note)
				case !c.Missing && loc != nil:
					line := bytes.Count(f.Content[:loc[0]], []byte("\n")) + 1
					note("habitat: note: %s, line %d: %s\n", f.Path, line, c.Note)
				}
			}
		}
		if home != "" {
			if i := bytes.Index(f.Content, []byte(home+"/")); i >= 0 {
				line := bytes.Count(f.Content[:i], []byte("\n")) + 1
				note("habitat: note: %s, line %d: it names a path of this computer, %s/..., which the environment does not have\n", f.Path, line, home)
			}
		}
	}
}

// uniqueFiles keeps one file for each path in HOME: the last given.
func uniqueFiles(files []api.ProfileFile) []api.ProfileFile {
	at := map[string]int{}
	var out []api.ProfileFile
	for _, f := range files {
		if i, ok := at[f.Path]; ok {
			out[i] = f
			continue
		}
		at[f.Path] = len(out)
		out = append(out, f)
	}
	return out
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}
