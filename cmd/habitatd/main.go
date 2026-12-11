// Command habitatd is the Habitat service. It runs inside the Habitat container.
//
//	habitatd serve        run the service
//	habitatd ctl <cmd>    run a client command against the running service
//	                      (this is what the host CLI invokes through Docker)
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/runtime"
	"github.com/cfsghost/habitat/internal/store"
	"github.com/cfsghost/habitat/internal/version"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve()
	case "ctl":
		err = ctl(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "habitat:", err)
		os.Exit(1)
	}
}

// exitDockerUnreachable is the exit code of `ctl ready` when the service
// answers but cannot reach Docker. Keep in sync with cmd/habitat.
const exitDockerUnreachable = 3

func usage() {
	fmt.Fprintln(os.Stderr, "usage: habitatd serve | habitatd ctl <command>")
	os.Exit(2)
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func serve() error {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, env("HABITAT_DATA", "/data"))
	if err != nil {
		return err
	}
	defer st.Close()

	docker := runtime.NewDocker(env("HABITAT_DOCKER_SOCKET", runtime.DefaultDockerSocket))
	if d := docker.Info(ctx); d.Reachable {
		log.Info("docker reachable", "version", d.Version, "os", d.OS, "arch", d.Arch)
	} else {
		// Not fatal: the API still answers and reports the problem.
		log.Error("docker not reachable", "error", d.Error)
	}

	log.Info("starting", "version", version.Version, "commit", version.Commit)
	srv := &api.Server{Store: st, Docker: docker, Log: log}
	return srv.Serve(ctx, env("HABITAT_SOCKET", api.DefaultSocket))
}

func ctl(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing command. Available: version")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := api.NewClient(env("HABITAT_SOCKET", api.DefaultSocket))
	switch args[0] {
	case "ready":
		// Used by the host CLI to wait for the service. Silent on success.
		v, err := c.Version(ctx)
		if err != nil {
			return err
		}
		if !v.Docker.Reachable {
			fmt.Fprintln(os.Stderr, v.Docker.Error)
			os.Exit(exitDockerUnreachable)
		}
		return nil
	case "version":
		v, err := c.Version(ctx)
		if err != nil {
			return err
		}
		fmt.Printf("Habitat service: %s (commit %s)\n", v.Version, v.Commit)
		fmt.Printf("  API version:     %d\n", v.APIVersion)
		fmt.Printf("  Data version:    %d\n", v.DataVersion)
		fmt.Printf("  Schema version:  %d\n", v.SchemaVersion)
		if v.Docker.Reachable {
			fmt.Printf("  Docker:          %s (%s/%s)\n", v.Docker.Version, v.Docker.OS, v.Docker.Arch)
		} else {
			fmt.Printf("  Docker:          NOT REACHABLE: %s\n", v.Docker.Error)
		}
		return nil
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}
