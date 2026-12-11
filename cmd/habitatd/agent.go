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

	"github.com/cfsghost/habitat/internal/api"
	attachpkg "github.com/cfsghost/habitat/internal/attach"
)

const agentUsage = `usage:
  habitat agent install [<version>|latest|stable] [--default]
  habitat agent list
  habitat agent default <version>
  habitat agent remove <version>
  habitat agent login
  habitat agent status
  habitat agent logout

The agent is Claude Code. A version is downloaded once from Anthropic, checked
against Anthropic's signed release manifest, and shared read-only by every
environment. The first version installed becomes the default; an environment
uses the default unless its manifest names a version.

login runs Claude Code's own login: it shows an address to open in a browser
and asks for the code the browser then shows. One login serves every
environment. Habitat does not see or keep what the login leaves behind; it
only runs the command. status asks Claude Code whether it is signed in and
until when.`

const claude = "claude-code"

func ctlAgent(c *api.Client, args []string) error {
	if len(args) == 0 {
		return errors.New("missing agent command\n" + agentUsage)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd, args := args[0], args[1:]
	switch cmd {
	case "install":
		fs := flag.NewFlagSet("agent install", flag.ContinueOnError)
		def := fs.Bool("default", false, "make it the default version")
		fs.SetOutput(io.Discard)
		// The flag may come before or after the version.
		if err := fs.Parse(args); err != nil {
			return fmt.Errorf("%v\n%s", err, agentUsage)
		}
		want := "latest"
		if fs.NArg() > 0 {
			want = fs.Arg(0)
			if err := fs.Parse(fs.Args()[1:]); err != nil || fs.NArg() != 0 {
				return errors.New("expected at most one version\n" + agentUsage)
			}
		}
		fmt.Printf("Installing Claude Code (%s). The download is a few hundred megabytes...\n", want)
		long, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		v, err := c.InstallAgent(long, claude, api.InstallAgent{Version: want, Default: *def})
		if err != nil {
			return err
		}
		note := ""
		if v.Default {
			note = " It is the default version."
		}
		fmt.Printf("Claude Code %s is installed and verified (%s, %d MB).%s\n", v.Version, v.Platform, v.Size>>20, note)
		return nil
	case "list", "ls":
		if len(args) != 0 {
			return errors.New("unexpected argument\n" + agentUsage)
		}
		list, err := c.AgentVersions(ctx, claude)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Println("No version of Claude Code is installed. Install one with: habitat agent install")
			return nil
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "AGENT\tVERSION\tDEFAULT\tPLATFORM\tSIZE\tINSTALLED")
		for _, v := range list {
			mark := ""
			if v.Default {
				mark = "yes"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d MB\t%s\n", claude, v.Version, mark, v.Platform, v.Size>>20, v.InstalledAt)
		}
		return w.Flush()
	case "default":
		if len(args) != 1 {
			return errors.New("expected a version\n" + agentUsage)
		}
		v, err := c.SetAgentDefault(ctx, claude, args[0])
		if err != nil {
			return err
		}
		fmt.Printf("Claude Code %s is now the default version. Sessions that already run keep theirs.\n", v.Version)
		return nil
	case "remove", "rm":
		if len(args) != 1 {
			return errors.New("expected a version\n" + agentUsage)
		}
		// Every running environment is asked whether it still uses it.
		long, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := c.RemoveAgentVersion(long, claude, args[0]); err != nil {
			return err
		}
		fmt.Printf("Claude Code %s is removed.\n", args[0])
		return nil
	case "login":
		if len(args) != 0 {
			return errors.New("unexpected argument\n" + agentUsage)
		}
		req := api.LoginRequest{Term: os.Getenv("TERM")}
		req.Rows, req.Cols = terminalSize()
		// A container is started for it.
		dial, cancel := context.WithTimeout(context.Background(), time.Minute)
		conn, err := c.AgentLogin(dial, claude, req)
		cancel()
		if err != nil {
			return err
		}
		code := 0
		if os.Getenv(streamVar) == "" {
			if code, err = attachpkg.Run(conn, attachpkg.Login, "login", 0); err != nil {
				return err
			}
		} else if err := relay(conn, attachpkg.Login, "login", silenceLimit); err != nil {
			return err
		}
		if code != 0 {
			os.Exit(code)
		}
		return nil
	case "status":
		if len(args) != 0 {
			return errors.New("unexpected argument\n" + agentUsage)
		}
		long, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		l, err := c.AgentLoginStatus(long, claude)
		if err != nil {
			return err
		}
		if !l.LoggedIn {
			fmt.Println("Claude Code is not signed in. Sign in with: habitat agent login")
			os.Exit(1)
		}
		how := ""
		if l.Method != "" {
			how = " with " + l.Method
		}
		if l.Subscription != "" {
			how += " (" + l.Subscription + ")"
		}
		fmt.Printf("Claude Code is signed in%s.\n", how)
		if t, err := time.Parse(time.RFC3339, l.ExpiresAt); err == nil {
			days := int(time.Until(t).Hours() / 24)
			switch {
			case time.Until(t) <= 0:
				fmt.Printf("The login was due to be made again on %s. Sign in again with: habitat agent login\n", t.Format("2006-01-02"))
			case days < 1:
				fmt.Printf("The login has to be made again today (%s).\n", t.Format(time.RFC3339))
			default:
				fmt.Printf("The login has to be made again by %s, in %d days.\n", t.Format("2006-01-02"), days)
			}
		} else {
			fmt.Println("Claude Code names no date by which the login has to be made again.")
		}
		return nil
	case "logout":
		if len(args) != 0 {
			return errors.New("unexpected argument\n" + agentUsage)
		}
		long, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if err := c.AgentLogout(long, claude); err != nil {
			return err
		}
		fmt.Println("Claude Code is signed out, in every environment.")
		return nil
	default:
		return fmt.Errorf("unknown agent command %q\n%s", cmd, agentUsage)
	}
}
