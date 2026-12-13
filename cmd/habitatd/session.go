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
  habitat session list [--all] [<environment>]
  habitat session attach <environment> <session>
  habitat session stop <environment> <session>
  habitat session upgrade <environment> <session>

A session is a program on a terminal of its own in an environment: a shell
unless a command is given. It keeps running when you leave it. <session> is
its ID or its name. While attached, press Ctrl-] and then d to leave the
session running, and Ctrl-] twice to send a Ctrl-] to the program.

With --claude the session runs Claude Code, at the version and with the
settings of the environment's manifest, or at the default version. When
another version becomes the one it should run, Habitat moves the session
to it, in the same conversation, once it is idle and nobody is attached;
session upgrade moves it now, whatever it is doing.`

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
		// Sessions that have ended are a record of how they ended, for when
		// one is missed. They are shown only when asked for.
		all := false
		for i := 0; i < len(args); i++ {
			if args[i] == "--all" || args[i] == "-a" {
				all = true
				args = append(args[:i], args[i+1:]...)
				i--
			}
		}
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
		ended := 0
		if !all {
			running := list[:0]
			for _, s := range list {
				if s.State == helper.SessionEnded {
					ended++
					continue
				}
				running = append(running, s)
			}
			list = running
		}
		more := ""
		if ended > 0 {
			more = fmt.Sprintf("%d ended. To see how they ended: habitat session list --all", ended)
		}
		if len(list) == 0 {
			if more != "" {
				fmt.Println("No running sessions (" + more + ")")
				return nil
			}
			fmt.Println("No sessions. Start one with: habitat session start <environment>")
			return nil
		}
		if more != "" {
			defer fmt.Println("(" + more + ")")
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		// An agent's version and conversation are shown when there is an
		// agent session to show them for.
		agents := false
		for _, s := range list {
			agents = agents || s.AgentVersion != "" || s.Conversation != ""
		}
		head, dash := "", func(v string) string {
			if v == "" {
				return "-"
			}
			return v
		}
		if agents {
			head = "AGENT VERSION\tACTIVITY\tCONVERSATION\t"
		}
		fmt.Fprintln(w, "ENVIRONMENT\tID\tNAME\tKIND\tSTATE\tATTACHED\tSTARTED\t"+head+"COMMAND")
		for _, s := range list {
			state := s.State
			if s.State == helper.SessionEnded {
				state = fmt.Sprintf("ended (%d)", s.ExitCode)
			}
			agent := ""
			if agents {
				agent = dash(s.AgentVersion) + "\t" + dash(s.Activity) + "\t" + dash(s.Conversation) + "\t"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s%s\n", s.Environment, s.ID, s.Name, s.Kind, state, s.Attached, s.StartedAt, agent, s.Command)
		}
		if err := w.Flush(); err != nil {
			return err
		}
		// Sessions that wait to be moved to another version, and why.
		for _, s := range list {
			if s.UpgradeTo == "" {
				continue
			}
			if s.UpgradeNever {
				fmt.Printf("Session %s in %s stays on its version of Claude Code, not %s: %s. To move it, end it and start it again with: habitat session start %s --claude -- --resume <conversation>\n", s.ID, s.Environment, s.UpgradeTo, s.UpgradeWait, s.Environment)
				continue
			}
			why := "at the next look, within 30 seconds"
			if s.UpgradeWait != "" {
				why = "once it is idle; for now " + s.UpgradeWait
			}
			fmt.Printf("Session %s in %s moves to Claude Code %s %s. To move it now: habitat session upgrade %s %s\n", s.ID, s.Environment, s.UpgradeTo, why, s.Environment, s.ID)
		}
		return nil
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
		fmt.Println(stopMessage(args[0], s))
		return nil
	case "upgrade":
		if len(args) != 2 {
			return errors.New("expected an environment name and a session\n" + sessionUsage)
		}
		s, err := c.UpgradeSession(ctx, args[0], args[1])
		if err != nil {
			return err
		}
		fmt.Printf("Session %s in %s now runs Claude Code %s, in conversation %s. Attach with: habitat session attach %s %s\n", s.ID, args[0], s.AgentVersion, s.Conversation, args[0], s.ID)
		return nil
	default:
		return fmt.Errorf("unknown session command %q\n%s", cmd, sessionUsage)
	}
}

// stopMessage says what `session stop` did, in a way that does not read as a
// failure: stopping is what was asked for, so the signal that did it is not
// news, and neither is the exit code of a session that ended well.
//
// Which of the two things the request did is what the helper answered. An
// older helper does not say, and ends a running session without taking it
// off the list; then the message says what is known and what to do.
//
// What it says to do names the session by the ID that was answered, after a
// look at the list. Not by the name the user gave: a name can be used again,
// and then means the running session, which the same command would stop.
func stopMessage(environment string, s api.Session) string {
	switch s.Outcome {
	case "stopped":
		return fmt.Sprintf("Stopped session %s in %s.", s.ID, environment)
	case "removed":
		how := "it had ended normally"
		switch {
		case s.Signal != "":
			how = "it had been stopped"
		case s.ExitCode != 0:
			how = fmt.Sprintf("it had ended with an error, exit code %d", s.ExitCode)
		}
		return fmt.Sprintf("Removed session %s from the list of %s (%s).", s.ID, environment, how)
	}
	return fmt.Sprintf("Session %s in %s is not running (%s). This environment was started by an older Habitat, which may keep the session listed.\n"+
		"To clear it, first look: habitat session list --all %s\n"+
		"If session %s is there as ended, remove it by its ID: habitat session stop %s %s\n"+
		"Once the environment has been stopped and started again (habitat env stop %s, then habitat env start %s), one command does both.",
		s.ID, environment, attachpkg.Ending(stream.Status{Ended: true, ExitCode: s.ExitCode, Signal: s.Signal}),
		environment, s.ID, environment, s.ID, environment, environment)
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
