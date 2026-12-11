package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/cfsghost/habitat/internal/api"
	attachpkg "github.com/cfsghost/habitat/internal/attach"
	"github.com/cfsghost/habitat/internal/helper"
	"github.com/cfsghost/habitat/internal/stream"
)

const sessionUsage = `usage:
  habitat session start <environment> [--name NAME] [--detach] [-- <command> [arguments...]]
  habitat session start <environment> --claude [--name NAME] [--detach] [-- <arguments for Claude Code...>]
  habitat session list [<environment>]
  habitat session attach <environment> <session>
  habitat session stop <environment> <session>

A session is a program on a terminal of its own in an environment: a shell
unless a command is given. It keeps running when you leave it. <session> is
its ID or its name. While attached, press Ctrl-] and then d to leave the
session running, and Ctrl-] twice to send a Ctrl-] to the program.

With --claude the session runs Claude Code, at the version and with the
settings of the environment's manifest, or at the default version.`

func ctlSession(c *api.Client, args []string) error {
	if len(args) == 0 {
		return errors.New("missing session command\n" + sessionUsage)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd, args := args[0], args[1:]
	switch cmd {
	case "start":
		fs := flag.NewFlagSet("session start", flag.ContinueOnError)
		name := fs.String("name", "", "a name to refer to the session by")
		detach := fs.Bool("detach", false, "start the session and do not attach to it")
		fs.BoolVar(detach, "d", false, "short for --detach")
		claude := fs.Bool("claude", false, "run Claude Code")
		fs.SetOutput(io.Discard)
		// Flags may come before or after the environment. What follows the
		// environment and is not a flag, or follows "--", is the command.
		if err := fs.Parse(args); err != nil {
			return fmt.Errorf("%v\n%s", err, sessionUsage)
		}
		if fs.NArg() == 0 {
			return errors.New("expected an environment name\n" + sessionUsage)
		}
		env := fs.Arg(0)
		if err := fs.Parse(fs.Args()[1:]); err != nil {
			return fmt.Errorf("%v\n%s", err, sessionUsage)
		}
		req := api.SessionRequest{Name: *name, Argv: fs.Args(), Term: os.Getenv("TERM")}
		if *claude {
			req.Agent = "claude-code"
		}
		req.Rows, req.Cols = terminalSize()
		s, err := c.StartSession(ctx, env, req)
		if err != nil {
			return err
		}
		if *detach {
			fmt.Printf("Session %s started in %s. Attach with: habitat session attach %s %s\n", s.ID, env, env, s.ID)
			return nil
		}
		return attach(c, env, s.ID)
	case "list", "ls":
		if len(args) > 1 {
			return errors.New("expected at most one environment name\n" + sessionUsage)
		}
		env := ""
		if len(args) == 1 {
			env = args[0]
		}
		list, err := c.Sessions(ctx, env)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Println("No sessions. Start one with: habitat session start <environment>")
			return nil
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "ENVIRONMENT\tID\tNAME\tKIND\tSTATE\tATTACHED\tSTARTED\tCOMMAND")
		for _, s := range list {
			state := s.State
			if s.State == helper.SessionEnded {
				state = fmt.Sprintf("ended (%d)", s.ExitCode)
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", s.Environment, s.ID, s.Name, s.Kind, state, s.Attached, s.StartedAt, s.Command)
		}
		return w.Flush()
	case "attach":
		if len(args) != 2 {
			return errors.New("expected an environment name and a session\n" + sessionUsage)
		}
		return attach(c, args[0], args[1])
	case "stop", "rm":
		if len(args) != 2 {
			return errors.New("expected an environment name and a session\n" + sessionUsage)
		}
		s, err := c.RemoveSession(ctx, args[0], args[1])
		if err != nil {
			return err
		}
		fmt.Printf("Session %s in %s: %s\n", s.ID, args[0], attachpkg.Ending(stream.Status{Ended: true, ExitCode: s.ExitCode, Signal: s.Signal}))
		return nil
	default:
		return fmt.Errorf("unknown session command %q\n%s", cmd, sessionUsage)
	}
}

// The command line on the user's machine says, with these, that it speaks
// frames over this command's standard input and output, and how large its
// terminal is.
const (
	streamVar = "HABITAT_STREAM"
	sizeVar   = "HABITAT_TERMINAL_SIZE" // "<rows>,<columns>"
)

// How long the user's side may be silent before it is taken to be gone. It
// pings more often than this. Docker does not end a command it started with
// exec when the one who asked for it goes away, so without this every closed
// terminal would leave a process behind here, attached to the session.
const silenceLimit = 15 * time.Second

func terminalSize() (rows, cols uint16) {
	if w, h, err := term.GetSize(int(os.Stdin.Fd())); err == nil {
		return uint16(h), uint16(w)
	}
	var r, c uint16
	if n, _ := fmt.Sscanf(os.Getenv(sizeVar), "%d,%d", &r, &c); n == 2 {
		return r, c
	}
	return 0, 0
}

// attach connects the user to a session: directly, when this command has the
// user's terminal, or by passing frames on to the command line on the user's
// machine, which then has it.
func attach(c *api.Client, env, session string) error {
	dial, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	conn, err := c.Attach(dial, env, session)
	cancel()
	if err != nil {
		return err
	}
	if os.Getenv(streamVar) == "" {
		code, err := attachpkg.Run(conn, env, session, 0)
		if err == nil && code != 0 {
			os.Exit(code)
		}
		return err
	}
	return relay(conn, env, session, silenceLimit)
}

func relay(session stream.Conn, env, id string, limit time.Duration) error {
	defer session.Close()
	ctx := context.Background()
	if _, err := fmt.Fprintf(os.Stdout, "%s%s %s\n", stream.Hello, env, id); err != nil {
		return nil
	}
	user := stream.IO(os.Stdin, os.Stdout, nil)
	heard := make(chan struct{}, 1)
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		for {
			f, err := user.Recv(ctx)
			if err != nil {
				return
			}
			select {
			case heard <- struct{}{}:
			default:
			}
			if f.Type == stream.Ping {
				continue
			}
			if session.Send(ctx, f) != nil {
				return
			}
		}
	}()
	go func() {
		t := time.NewTimer(limit)
		for {
			select {
			case <-heard:
				t.Reset(limit)
				continue
			case <-t.C:
			case <-gone:
			}
			// Nobody is there any more. The session stays.
			session.Close()
			os.Exit(0)
		}
	}()
	for {
		f, err := session.Recv(ctx)
		if err != nil {
			return nil // the other side sees the stream end without an Exit
		}
		if user.Send(ctx, f) != nil || f.Type == stream.Exit {
			return nil
		}
	}
}
