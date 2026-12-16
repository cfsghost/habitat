package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/cfsghost/habitat/internal/api"
)

const profileUsage = `usage:
  habitat profile list
  habitat profile show <profile>
  habitat profile create <profile> [--file PATH[:PATH-IN-HOME]]... [--env KEY[=VALUE]]...
  habitat profile add <profile> [--file PATH[:PATH-IN-HOME]]... [--env KEY[=VALUE]]...
                          a file or folder of this computer goes into HOME at
                          PATH-IN-HOME, by default where it is under your home
                          folder. --env KEY takes the value this shell has
  habitat profile remove <profile> [--file PATH-IN-HOME]... [--env KEY]...
  habitat profile capture <profile> --from <environment> [--path PATH-IN-HOME]... [--env KEY]... [--all-env]
                          copy files and variables of an environment into the
                          profile, which is made if there is none
  habitat profile delete <profile> --yes
  habitat profile apply <profile> <environment> [--force]
                          copy the profile into the environment. Without
                          --force nothing is changed if the environment has
                          any of its files or variables with other content

A profile is copied, not linked: changing it later does not change the
environments it was applied to. Apply it again to bring them up to date.`

// strings collects a flag given more than once.
type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

// readInput reads the JSON that the host CLI made of the files and values
// of this computer, which this container cannot see.
func readInput(v any) error {
	limit := int64(api.MaxProfileSize*4/3 + api.MaxVarsSize + 2<<20)
	b, err := io.ReadAll(io.LimitReader(os.Stdin, limit+1))
	if err != nil {
		return err
	}
	if int64(len(b)) > limit {
		return errors.New("the input is too large")
	}
	return json.Unmarshal(b, v)
}

func ctlProfile(ctx context.Context, c *api.Client, args []string) error {
	if len(args) == 0 {
		return errors.New("missing profile command\n" + profileUsage)
	}
	cmd, args := args[0], args[1:]
	fs := flag.NewFlagSet("profile "+cmd, flag.ContinueOnError)
	switch cmd {
	case "list", "ls":
		list, err := c.Profiles(ctx)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Println("No profiles. Make one with: habitat profile create <name> --file ~/.ssh/id_ed25519 --env GITHUB_TOKEN")
			return nil
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tFILES\tSIZE\tVARIABLES\tUPDATED")
		for _, p := range list {
			fmt.Fprintf(w, "%s\t%d\t%s\t%d\t%s\n", p.Name, p.Files, size(p.Size), p.Vars, p.UpdatedAt)
		}
		return w.Flush()
	case "show":
		pos, err := positionals(fs, args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("expected exactly one profile name\n" + profileUsage)
		}
		p, err := c.Profile(ctx, pos[0])
		if err != nil {
			return err
		}
		printProfile(p)
		return nil
	case "create", "add":
		input := fs.String("input", "", "")
		var files, vars stringList
		fs.Var(&files, "file", "")
		fs.Var(&vars, "env", "")
		pos, err := positionals(fs, args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("expected exactly one profile name\n" + profileUsage)
		}
		if len(files) > 0 || len(vars) > 0 || *input != "-" {
			return errors.New("files and values of your computer are read by the habitat command on it: run this there")
		}
		var req api.ProfileChange
		if err := readInput(&req); err != nil {
			return fmt.Errorf("read input: %w", err)
		}
		req.Create = cmd == "create"
		p, err := c.ChangeProfile(ctx, pos[0], req)
		if err != nil {
			return err
		}
		verb := "Updated"
		if req.Create {
			verb = "Created"
		}
		fmt.Printf("%s profile %s: %s, %s.\n", verb, p.Name, count(len(p.Files), "file"), count(len(p.Vars), "variable"))
		return nil
	case "remove", "rm":
		var files, vars stringList
		fs.Var(&files, "file", "")
		fs.Var(&vars, "env", "")
		pos, err := positionals(fs, args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("expected exactly one profile name\n" + profileUsage)
		}
		if len(files) == 0 && len(vars) == 0 {
			return errors.New("say what to remove with --file or --env\n" + profileUsage)
		}
		p, err := c.ChangeProfile(ctx, pos[0], api.ProfileChange{RemoveFiles: files, RemoveVars: vars})
		if err != nil {
			return err
		}
		fmt.Printf("Updated profile %s: %s, %s.\n", p.Name, count(len(p.Files), "file"), count(len(p.Vars), "variable"))
		return nil
	case "capture":
		from := fs.String("from", "", "the environment to copy from")
		all := fs.Bool("all-env", false, "every variable of the environment")
		var paths, vars stringList
		fs.Var(&paths, "path", "")
		fs.Var(&vars, "env", "")
		pos, err := positionals(fs, args)
		if err != nil {
			return err
		}
		if len(pos) != 1 || *from == "" {
			return errors.New("expected a profile name and --from <environment>\n" + profileUsage)
		}
		res, err := c.CaptureProfile(ctx, pos[0], api.CaptureProfile{From: *from, Paths: paths, Vars: vars, AllVars: *all})
		if err != nil {
			return err
		}
		for _, p := range res.Taken {
			fmt.Printf("  copied   %s\n", p)
		}
		for _, p := range res.Skipped {
			fmt.Printf("  skipped  %s\n", p)
		}
		fmt.Printf("Profile %s: %s, %s.\n", res.Profile.Name, count(len(res.Profile.Files), "file"), count(len(res.Profile.Vars), "variable"))
		return nil
	case "delete":
		yes := fs.Bool("yes", false, "confirm")
		pos, err := positionals(fs, args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("expected exactly one profile name\n" + profileUsage)
		}
		if !*yes {
			return fmt.Errorf("deleting profile %q removes the keys and values kept in it. Environments it was applied to keep their copy. Repeat the command with --yes to confirm", pos[0])
		}
		if err := c.DeleteProfile(ctx, pos[0]); err != nil {
			return err
		}
		fmt.Printf("Profile %s deleted.\n", pos[0])
		return nil
	case "apply":
		force := fs.Bool("force", false, "replace what differs")
		pos, err := positionals(fs, args)
		if err != nil {
			return err
		}
		if len(pos) != 2 {
			return errors.New("expected a profile and an environment\n" + profileUsage)
		}
		res, err := c.ApplyProfile(ctx, pos[1], api.ApplyProfile{Profile: pos[0], Force: *force})
		if err != nil {
			return err
		}
		for _, p := range res.Written {
			fmt.Printf("  wrote      ~/%s\n", p)
		}
		for _, p := range res.Unchanged {
			fmt.Printf("  unchanged  ~/%s\n", p)
		}
		for _, k := range res.Vars {
			fmt.Printf("  set        %s\n", k)
		}
		fmt.Printf("Applied profile %s to %s.\n", pos[0], pos[1])
		if len(res.Vars) > 0 {
			fmt.Println("Variables reach the sessions and commands started from now on.")
		}
		return nil
	default:
		return fmt.Errorf("unknown profile command %q\n%s", cmd, profileUsage)
	}
}

func printProfile(p api.Profile) {
	fmt.Printf("Profile %s (updated %s)\n", p.Name, p.UpdatedAt)
	if len(p.Files) == 0 {
		fmt.Println("Files: none")
	} else {
		fmt.Println("Files, in HOME:")
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		for _, f := range p.Files {
			fmt.Fprintf(w, "  %s\t%04o\t%s\n", f.Path, f.Mode, size(int64(f.Size)))
		}
		w.Flush()
	}
	if len(p.Vars) == 0 {
		fmt.Println("Variables: none")
	} else {
		fmt.Printf("Variables: %s\n", strings.Join(p.Vars, ", "))
	}
}

func size(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// envVars handles env vars, env set and env unset.
func envVars(ctx context.Context, c *api.Client, cmd string, args []string) error {
	fs := flag.NewFlagSet("env "+cmd, flag.ContinueOnError)
	input := fs.String("input", "", "")
	pos, err := positionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return errors.New("expected an environment name\n" + envUsage)
	}
	name := pos[0]
	var v api.Vars
	switch cmd {
	case "vars":
		if len(pos) != 1 {
			return errors.New("expected exactly one environment name\n" + envUsage)
		}
		v, err = c.Vars(ctx, name)
	case "set":
		if len(pos) != 1 || *input != "-" {
			return errors.New("values are read by the habitat command on your computer: run this there")
		}
		var req api.ChangeVars
		if err := readInput(&req); err != nil {
			return fmt.Errorf("read input: %w", err)
		}
		if len(req.Set) == 0 {
			return errors.New("say what to set: KEY=VALUE, or KEY to take the value this shell has\n" + envUsage)
		}
		v, err = c.ChangeVars(ctx, name, req)
	case "unset":
		if len(pos) < 2 {
			return errors.New("say which variables to unset\n" + envUsage)
		}
		v, err = c.ChangeVars(ctx, name, api.ChangeVars{Unset: pos[1:]})
	}
	if err != nil {
		return err
	}
	if len(v.Names) == 0 {
		fmt.Printf("Environment %s has no variables of its own.\n", name)
	} else {
		fmt.Printf("Variables of %s: %s\n", name, strings.Join(v.Names, ", "))
	}
	if cmd != "vars" {
		fmt.Println("They reach the sessions and commands started from now on.")
	}
	return nil
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}
