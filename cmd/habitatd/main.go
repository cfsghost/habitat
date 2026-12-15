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
	"strings"
	"syscall"
	"time"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/claudecode"
	"github.com/cfsghost/habitat/internal/environment"
	"github.com/cfsghost/habitat/internal/helper"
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
		// errFailed follows output that already explains the failure.
		if err != errFailed {
			fmt.Fprintln(os.Stderr, "habitat:", plain(err.Error()))
		}
		os.Exit(1)
	}
}

// plain turns an error into what the user reads. The words an error starts
// with say what kind it is to the program (which HTTP status, who refused);
// to the user they are noise in front of the reason. The flag package's
// words for a wrong option are replaced by ones that name the option as it
// is typed.
func plain(msg string) string {
	for _, kind := range []string{"not found: ", "conflict: ", "invalid: ", "refused by the helper: "} {
		msg = strings.TrimPrefix(msg, kind)
	}
	if rest, ok := strings.CutPrefix(msg, "flag provided but not defined: -"); ok {
		name, more, _ := strings.Cut(rest, "\n")
		msg = "unknown option --" + strings.TrimLeft(name, "-")
		if more != "" {
			msg += "\n" + more
		}
	}
	if rest, ok := strings.CutPrefix(msg, "flag needs an argument: -"); ok {
		name, more, _ := strings.Cut(rest, "\n")
		msg = "option --" + strings.TrimLeft(name, "-") + " needs a value"
		if more != "" {
			msg += "\n" + more
		}
	}
	return msg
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

	dataRoot := env("HABITAT_DATA", "/data")
	st, err := store.Open(ctx, dataRoot)
	if err != nil {
		return err
	}
	defer st.Close()

	docker, err := runtime.NewDocker(env("HABITAT_DOCKER_SOCKET", runtime.DefaultDockerSocket))
	if err != nil {
		return err
	}
	if d := docker.Info(ctx); d.Reachable {
		log.Info("docker reachable", "version", d.Version, "os", d.OS, "arch", d.Arch)
	} else {
		// Not fatal: the API still answers and reports the problem.
		log.Error("docker not reachable", "error", d.Error)
	}

	// Environment containers run the helper from the data volume.
	helperBuild, err := helper.Install(dataRoot, env("HABITAT_HELPER", "/usr/local/lib/habitat/helper"))
	if err != nil {
		return err
	}
	agents, err := claudecode.New(dataRoot)
	if err != nil {
		return err
	}
	log.Info("starting", "version", version.Version, "commit", version.Commit, "helper", helperBuild)
	envs := environment.NewManager(environment.Config{
		DataRoot:  dataRoot,
		BaseImage: env("HABITAT_BASE_IMAGE", "habitat-base:dev"),
		UID:       1000,
		GID:       1000,
		Self: func(ctx context.Context) (runtime.Self, error) {
			return docker.Self(ctx, dataRoot)
		},
		HelperBuild: helperBuild,
		ClaudeCode:  agents,
	}, st, docker, helper.Sockets{}, log)
	// Bring Environments back to their desired state without delaying the API.
	// Then move agent sessions to the version they should run, as they
	// become idle. Not before every Environment is where it should be:
	// what one of them runs is not known until then.
	go func() {
		envs.Reconcile(ctx)
		envs.Upgrade(ctx)
	}()

	srv := &api.Server{Store: st, Docker: docker, Environments: envs, Log: log}
	return srv.Serve(ctx, env("HABITAT_SOCKET", api.DefaultSocket))
}

func ctl(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing command. Available: env, profile, share, session, agent, version")
	}
	c := api.NewClient(env("HABITAT_SOCKET", api.DefaultSocket))
	if args[0] == "env" && len(args) > 1 && args[1] == "exec" {
		// The command's own timeout decides how long this takes.
		return envExec(c, args[2:])
	}
	if args[0] == "session" {
		// An attached terminal stays for as long as the user does.
		return ctlSession(c, args[1:])
	}
	if args[0] == "agent" {
		// Installing downloads a few hundred megabytes.
		return ctlAgent(c, args[1:])
	}
	if args[0] == "share" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		return ctlShare(ctx, c, args[1:])
	}
	if args[0] == "profile" {
		// Applying waits for the environment's other operations.
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		return ctlProfile(ctx, c, args[1:])
	}
	if args[0] == "env" {
		// Lifecycle operations wait for containers to stop and start.
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		return ctlEnv(ctx, c, args[1:])
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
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
