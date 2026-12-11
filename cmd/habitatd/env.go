package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"go.yaml.in/yaml/v3"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/environment"
)

const envUsage = `usage:
  habitat env create <name> [--image IMAGE] [--cpus N] [--memory SIZE] [--description TEXT]
  habitat env create -f <manifest.yaml>     (use -f - to read the manifest from standard input)
  habitat env list
  habitat env show <name>
  habitat env start <name>
  habitat env stop <name>
  habitat env rebuild <name>
  habitat env delete <name> --yes`

// errFailed makes the command exit non-zero after the outcome was printed.
var errFailed = errors.New("the environment is not running")

func ctlEnv(ctx context.Context, c *api.Client, args []string) error {
	if len(args) == 0 {
		return errors.New("missing environment command\n" + envUsage)
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "create":
		return envCreate(ctx, c, args)
	case "list", "ls":
		envs, err := c.Environments(ctx)
		if err != nil {
			return err
		}
		if len(envs) == 0 {
			fmt.Println("No environments. Create one with: habitat env create <name>")
			return nil
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tPHASE\tDESIRED\tIMAGE\tLAST ERROR")
		for _, e := range envs {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", e.Name, e.Phase, e.DesiredState, e.Image, e.LastError)
		}
		return w.Flush()
	case "show":
		name, err := oneName(args)
		if err != nil {
			return err
		}
		e, err := c.Environment(ctx, name)
		if err != nil {
			return err
		}
		printEnv(e)
		return nil
	case "start", "stop", "rebuild":
		name, err := oneName(args)
		if err != nil {
			return err
		}
		e, err := c.EnvironmentAction(ctx, name, cmd)
		if err != nil {
			return err
		}
		return report(e, cmd != "stop")
	case "delete", "rm":
		fs := flag.NewFlagSet("env delete", flag.ContinueOnError)
		yes := fs.Bool("yes", false, "confirm that the environment's data is removed")
		name, err := parseWithName(fs, args)
		if err != nil {
			return err
		}
		if !*yes {
			return fmt.Errorf("deleting %q removes its workspace, HOME and tools for good. Repeat the command with --yes to confirm", name)
		}
		if err := c.DeleteEnvironment(ctx, name); err != nil {
			return err
		}
		fmt.Printf("Environment %s deleted.\n", name)
		return nil
	default:
		return fmt.Errorf("unknown environment command %q\n%s", cmd, envUsage)
	}
}

func envCreate(ctx context.Context, c *api.Client, args []string) error {
	fs := flag.NewFlagSet("env create", flag.ContinueOnError)
	file := fs.String("f", "", "manifest file; - reads standard input")
	image := fs.String("image", "", "image built on the Habitat base image")
	cpus := fs.Float64("cpus", 0, "CPU limit, for example 2 or 0.5")
	memory := fs.String("memory", "", "memory limit, for example 4g")
	desc := fs.String("description", "", "description")
	name, err := parseWithName(fs, args)
	if err != nil && !(*file != "" && fs.NArg() == 0) {
		return err
	}
	var manifest []byte
	if *file != "" {
		if name != "" || *image != "" || *cpus != 0 || *memory != "" || *desc != "" {
			return errors.New("-f cannot be combined with a name or other options: put them in the manifest")
		}
		if *file != "-" {
			return errors.New("the manifest is read from standard input here: use -f -")
		}
		manifest, err = io.ReadAll(io.LimitReader(os.Stdin, environment.MaxManifestSize+1))
		if err != nil {
			return fmt.Errorf("read manifest: %w", err)
		}
	} else {
		manifest, err = yaml.Marshal(environment.Manifest{
			Name:        name,
			Description: *desc,
			Image:       *image,
			Agents:      []environment.Agent{{Type: environment.AgentClaudeCode}},
			Resources:   environment.Resources{CPUs: *cpus, Memory: *memory},
		})
		if err != nil {
			return err
		}
	}
	e, err := c.CreateEnvironment(ctx, string(manifest))
	if err != nil {
		return err
	}
	return report(e, true)
}

// report prints the outcome of an operation. When the Environment was meant
// to end up running and did not, it returns errFailed.
func report(e api.Environment, wantRunning bool) error {
	switch {
	case e.Phase == environment.PhaseFailed:
		fmt.Printf("Environment %s: %s\n  %s\n", e.Name, e.Phase, e.LastError)
		if wantRunning {
			fmt.Printf("Fix the cause, then run: habitat env start %s\n", e.Name)
			return errFailed
		}
	default:
		fmt.Printf("Environment %s: %s\n", e.Name, e.Phase)
	}
	if wantRunning && e.Phase != environment.PhaseRunning {
		return errFailed
	}
	return nil
}

func printEnv(e api.Environment) {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	row := func(k, v string) {
		if v != "" {
			fmt.Fprintf(w, "%s:\t%s\n", k, v)
		}
	}
	row("Name", e.Name)
	row("Description", e.Description)
	row("ID", e.ID)
	row("Phase", e.Phase)
	row("Desired state", e.DesiredState)
	row("Image", e.Image)
	row("Workspace", environment.WorkspaceRoot+"/"+e.Name)
	row("Container", e.ContainerID)
	row("Last error", e.LastError)
	row("Created", e.CreatedAt)
	row("Updated", e.UpdatedAt)
	w.Flush()
}

func oneName(args []string) (string, error) {
	if len(args) != 1 {
		return "", errors.New("expected exactly one environment name\n" + envUsage)
	}
	return args[0], nil
}

// parseWithName parses flags that may come before or after the single name.
func parseWithName(fs *flag.FlagSet, args []string) (string, error) {
	fs.SetOutput(io.Discard)
	var names []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return "", fmt.Errorf("%v\n%s", err, envUsage)
		}
		if fs.NArg() == 0 {
			break
		}
		names = append(names, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(names) != 1 {
		return "", errors.New("expected exactly one environment name\n" + envUsage)
	}
	return names[0], nil
}
