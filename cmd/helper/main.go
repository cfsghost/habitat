// Command helper runs inside each Environment container as its main process.
// It keeps the container on standby and does what Habitat asks over the
// Environment's own socket (design section 9.2).
//
//	helper serve --socket PATH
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
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: helper serve --socket PATH | helper version")
	os.Exit(2)
}
