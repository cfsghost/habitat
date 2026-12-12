package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/environment"
)

const shareUsage = `usage:
  habitat share add <environment> <host-folder> [<path-in-environment>] [--rw]
                          open a folder of this computer to the environment,
                          read-only unless --rw is given. Without a path it
                          appears next to the workspace, under its own name
  habitat share add <environment> <host-folder> --workspace [--ro]
                          use the folder as the environment's workspace
  habitat share list <environment>
  habitat share remove <environment> <path-in-environment>
  habitat share remove <environment> --workspace

A share is mounted when the environment's container is made. To apply a
change to a running environment: habitat env rebuild <environment>
(this ends the sessions in it).`

func ctlShare(ctx context.Context, c *api.Client, args []string) error {
	if len(args) == 0 {
		return errors.New("missing share command\n" + shareUsage)
	}
	cmd, args := args[0], args[1:]
	fs := flag.NewFlagSet("share "+cmd, flag.ContinueOnError)
	switch cmd {
	case "add":
		rw := fs.Bool("rw", false, "let the environment change the folder")
		ro := fs.Bool("ro", false, "with --workspace: the environment cannot change the folder")
		ws := fs.Bool("workspace", false, "use the folder as the environment's workspace")
		pos, err := positionals(fs, args)
		if err != nil {
			return err
		}
		if len(pos) < 2 || len(pos) > 3 {
			return errors.New("expected an environment, a folder of this computer and, if you like, a path in the environment\n" + shareUsage)
		}
		if *ro && !*ws {
			return errors.New("a share is read-only already unless --rw is given; --ro is for --workspace")
		}
		req := api.AddShare{HostPath: pos[1], Write: *rw, ReadOnly: *ro, Workspace: *ws}
		if len(pos) == 3 {
			req.Target = pos[2]
		}
		s, err := c.AddShare(ctx, pos[0], req)
		if err != nil {
			return err
		}
		if s.Workspace {
			fmt.Printf("%s is now the workspace of %s, at %s (%s).\n", s.HostPath, pos[0], s.Target, access(s))
		} else {
			fmt.Printf("Shared %s with %s at %s (%s).\n", s.HostPath, pos[0], s.Target, access(s))
		}
		if s.Unknown {
			fmt.Printf("Docker did not answer, so Habitat cannot tell whether it is mounted. It is not before the container is replaced (this ends the sessions in it):\n  habitat env rebuild %s\n", pos[0])
		} else if !s.Mounted {
			pending(ctx, c, pos[0], "It is")
		}
		return nil
	case "list", "ls":
		pos, err := positionals(fs, args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("expected exactly one environment name\n" + shareUsage)
		}
		list, err := c.Shares(ctx, pos[0])
		if err != nil {
			return err
		}
		if len(list.Shares) == 0 {
			fmt.Printf("No folder of this computer is shared with %s. To share one: habitat share add %s <folder>\n", pos[0], pos[0])
		} else {
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "IN ENVIRONMENT\tHOST FOLDER\tACCESS\tMOUNTED")
			waiting := false
			for _, s := range list.Shares {
				at, mounted := s.Target, "yes"
				if s.Workspace {
					at += " (workspace)"
				}
				if s.Unknown {
					mounted = "unknown"
				} else if !s.Mounted {
					mounted, waiting = "not yet", true
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", at, s.HostPath, access(s), mounted)
			}
			w.Flush()
			if waiting {
				pending(ctx, c, pos[0], "What is not mounted yet is")
			}
		}
		if list.Unknown {
			fmt.Printf("Docker did not answer, so Habitat cannot tell what the container of %s has mounted. A share that was removed may still be mounted in it. Ask again: habitat share list %s\n", pos[0], pos[0])
		} else if list.Removed > 0 {
			fmt.Printf("%d removed share(s) are still mounted in the running container. To take them out (this ends the sessions in it): habitat env rebuild %s\n", list.Removed, pos[0])
		}
		return nil
	case "remove", "rm":
		ws := fs.Bool("workspace", false, "remove the folder used as the workspace")
		pos, err := positionals(fs, args)
		if err != nil {
			return err
		}
		if len(pos) < 1 || len(pos) > 2 || (len(pos) == 2) == *ws {
			return errors.New("expected an environment and either a path in it, as habitat share list shows it, or --workspace\n" + shareUsage)
		}
		target := environment.WorkspaceRoot + "/" + pos[0]
		if !*ws {
			target = pos[1]
			if target == environment.WorkspaceRoot+"/"+pos[0] {
				return fmt.Errorf("that is the workspace of %s. To stop using a folder of this computer as it: habitat share remove %s --workspace", pos[0], pos[0])
			}
		}
		s, err := c.RemoveShare(ctx, pos[0], target)
		if err != nil {
			return err
		}
		if s.Workspace {
			fmt.Printf("%s is no longer the workspace of %s. Its own workspace, kept by Habitat, is used again.\n", s.HostPath, pos[0])
		} else {
			fmt.Printf("%s is no longer shared with %s.\n", s.HostPath, pos[0])
		}
		if s.Unknown {
			fmt.Printf("Docker did not answer, so Habitat cannot tell whether a running container still has it mounted. Until you know, take it that the agent can still reach the folder.\nTo see: habitat share list %s\nTo be sure (this ends the sessions in it): habitat env rebuild %s\n", pos[0], pos[0])
		} else if s.Mounted {
			fmt.Printf("The running container still has it until it is replaced (this ends the sessions in it):\n  habitat env rebuild %s\n", pos[0])
		}
		return nil
	default:
		return fmt.Errorf("unknown share command %q\n%s", cmd, shareUsage)
	}
}

func access(s api.Share) string {
	if s.ReadOnly {
		return "read-only"
	}
	return "read-write"
}

// pending says when a share that is not mounted yet will be.
func pending(ctx context.Context, c *api.Client, name, subject string) {
	e, err := c.Environment(ctx, name)
	if err == nil && e.Phase != environment.PhaseRunning {
		fmt.Printf("%s mounted when the environment starts: habitat env start %s\n", subject, name)
		return
	}
	fmt.Printf("%s mounted when the container is replaced (this ends the sessions in it):\n  habitat env rebuild %s\n", subject, name)
}

// positionals parses options that may come before, between or after the
// other arguments, and returns those.
func positionals(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, fmt.Errorf("%v\n%s", err, shareUsage)
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	return pos, nil
}
