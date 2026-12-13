// Command helper runs inside each Environment container as its main process.
// It keeps the container on standby and does what Habitat asks over the
// Environment's own socket (design section 9.2).
//
//	helper serve --socket PATH
//	helper claude-code trust --config DIR --workspace PATH
//	helper version
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cfsghost/habitat/internal/claudecode/shared"
	"github.com/cfsghost/habitat/internal/helper"
	"github.com/cfsghost/habitat/internal/version"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "version":
		fmt.Printf("habitat helper %s (commit %s), protocols %v\n", version.Version, version.Commit, helper.Protocols)
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ExitOnError)
		socket := fs.String("socket", "", "path of the Unix socket to listen on")
		fs.Parse(os.Args[2:])
		if *socket == "" || fs.NArg() != 0 {
			usage()
		}
		// The helper is not for root: everything it starts runs as itself.
		if os.Getuid() == 0 {
			fmt.Fprintln(os.Stderr, "helper: refusing to run as root")
			os.Exit(1)
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		srv := &helper.Server{Log: slog.New(slog.NewJSONHandler(os.Stderr, nil))}
		if err := srv.Serve(ctx, *socket); err != nil {
			fmt.Fprintln(os.Stderr, "helper:", err)
			os.Exit(1)
		}
	case "claude-code":
		// Run by Habitat, through the helper that serves, before an agent
		// session starts.
		if len(os.Args) == 3 && os.Args[2] == "hook" {
			// Run by Claude Code as a hook, in a session Habitat started.
			// It must never get in Claude Code's way: it prints nothing,
			// because Claude Code adds what some hooks print to the
			// conversation, and it does not fail.
			if file := os.Getenv(helper.ActivityVar); file != "" {
				helper.RecordHook(os.Stdin, file, time.Now())
			}
			return
		}
		if len(os.Args) < 3 || os.Args[2] != "trust" {
			usage()
		}
		fs := flag.NewFlagSet("claude-code trust", flag.ExitOnError)
		config := fs.String("config", "", "Claude Code's configuration directory")
		workspace := fs.String("workspace", "", "the folder to mark as trusted")
		fs.Parse(os.Args[3:])
		if *config == "" || *workspace == "" || fs.NArg() != 0 {
			usage()
		}
		if os.Getuid() == 0 {
			fmt.Fprintln(os.Stderr, "helper: refusing to run as root")
			os.Exit(1)
		}
		if _, err := shared.Trust(*config, *workspace); err != nil {
			fmt.Fprintln(os.Stderr, "helper:", err)
			os.Exit(1)
		}
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: helper serve --socket PATH | helper claude-code trust --config DIR --workspace PATH | helper claude-code hook | helper version")
	os.Exit(2)
}
