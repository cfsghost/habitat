// Command habitat is the host CLI. It is deliberately thin: it starts and stops
// the Habitat container and forwards every other command into it through Docker.
// It uses the docker command, so whoever can operate Docker can operate Habitat.
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/cfsghost/habitat/internal/attach"
	"github.com/cfsghost/habitat/internal/stream"
	"github.com/cfsghost/habitat/internal/version"
)

type config struct {
	image, container, volume, dockerSocket string
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func loadConfig() config {
	return config{
		image:        env("HABITAT_IMAGE", "habitat:dev"),
		container:    env("HABITAT_CONTAINER", "habitat"),
		volume:       env("HABITAT_VOLUME", "habitat-data"),
		dockerSocket: os.Getenv("HABITAT_DOCKER_SOCKET"),
	}
}

const (
	roleLabel         = "io.habitat.role"
	roleValue         = "habitat"
	defaultDockerSock = "/var/run/docker.sock"
)

// dockerSocketSource returns the path, as the Docker engine sees it, of the
// engine's own socket. It is mounted into the Habitat container.
//
// On Linux the docker command and the engine share a filesystem, so the socket
// the command is using (rootless Docker, a custom DOCKER_HOST) is the right
// one. On macOS the engine runs in a virtual machine where the socket is at
// the standard path, whatever path the command uses on the host.
func dockerSocketSource(cfg config) (string, error) {
	if cfg.dockerSocket != "" {
		return cfg.dockerSocket, nil
	}
	if runtime.GOOS != "linux" {
		return defaultDockerSock, nil
	}
	host, err := docker("context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	if err != nil {
		return "", err
	}
	path, ok := strings.CutPrefix(host, "unix://")
	if !ok {
		return "", fmt.Errorf("Docker is reached at %s, which is not a local socket. Set HABITAT_DOCKER_SOCKET to the engine's socket path on the Docker host", host)
	}
	return path, nil
}

const usageText = `usage: habitat <command>

  up [--recreate]   start the Habitat container (create it if needed)
  down              stop and remove the Habitat container (data is kept)
  version           show the CLI and service versions

  env create <name> [--image IMAGE] [--cpus N] [--memory SIZE] [--description TEXT]
  env create -f <manifest.yaml>
  env list
  env show <name>
  env start <name>
  env stop <name>
  env rebuild <name>      replace the container; workspace, HOME and tools are kept
  env delete <name> --yes
  env exec <name> [--timeout SECONDS] -- <command> [arguments...]
                          run a command in the environment and print its output
  env create <name> --profile PROFILE ...
                          apply profiles to the new environment, in order
  env vars <name>         the names of the environment's own variables
  env set <name> KEY[=VALUE]...
                          set variables for the sessions and commands started
                          from now on. KEY alone takes the value this shell has
  env unset <name> KEY...

  profile create <profile> [--file PATH[:PATH-IN-HOME]]... [--env KEY[=VALUE]]...
                          keep files of this computer (a folder is taken whole)
                          and variables, to copy into environments
  profile create [<profile>] --template TEMPLATE... [--yes] [--file ...] [--env ...]
                          take what a template names, for a tool such as
                          github or aws, once you have seen it and said yes
  profile templates       the templates, and how much of each is on this computer
  profile template show <template>
                          what a template takes from this computer; nothing
                          is read
  profile add <profile> [--file ...]... [--env ...]... [--template ...]
  profile remove <profile> [--file PATH-IN-HOME]... [--env KEY]...
  profile capture <profile> --from <environment> [--path PATH-IN-HOME]... [--env KEY]... [--all-env]
                          take files and variables from an environment
  profile list
  profile show <profile>  what it holds; values are never shown
  profile apply <profile> <environment> [--force]
                          copy it into an environment; --force replaces what
                          differs there
  profile delete <profile> --yes

  share add <environment> <folder> [<path-in-environment>] [--rw]
                          open a folder of this computer to the environment,
                          read-only unless --rw is given
  share add <environment> <folder> --workspace [--ro]
                          use the folder as the environment's workspace
  share list <environment>
  share remove <environment> <path-in-environment> | --workspace
                          a change takes effect when the environment's
                          container is made: habitat env rebuild <environment>

  session start <environment> [--name NAME] [--detach] [-- <command> [arguments...]]
                          start a shell, or a command, on a terminal of its own
                          and attach to it. It keeps running when you leave
  session start <environment> --claude [--name NAME] [--detach] [-- <arguments...>]
                          the same, running Claude Code at the version and
                          with the settings of the environment's manifest
  session list [--all] [<environment>]
                          running sessions; with --all also those that ended
  session attach <environment> <session>
                          return to a session. Ctrl-] then d leaves it running
  session stop <environment> <session>

  agent install [<version>|latest|stable] [--default]
                          download Claude Code and verify it against
                          Anthropic's signed release manifest
  agent list
  agent default <version> the version environments use unless they name one
  agent remove <version>
  agent login             sign Claude Code in, once for every environment:
                          open the address it shows and paste the code back
  agent status            whether Claude Code is signed in, and until when
  agent logout

Environment variables:
  HABITAT_IMAGE          image of the Habitat container (default habitat:dev)
  HABITAT_CONTAINER      name of the Habitat container (default habitat)
  HABITAT_VOLUME         name of the data volume (default habitat-data)
  HABITAT_DOCKER_SOCKET  path of the Docker engine's socket on the Docker host
                         (default: taken from the docker command on Linux,
                         /var/run/docker.sock elsewhere)

Any other command is forwarded to the Habitat service.
`

func main() {
	cfg := loadConfig()
	args := os.Args[1:]
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(usageText)
		return
	}
	var err error
	switch args[0] {
	case "up":
		if len(args) > 2 || (len(args) == 2 && args[1] != "--recreate") {
			err = fmt.Errorf("up takes no arguments other than --recreate, got %q", strings.Join(args[1:], " "))
			break
		}
		_, err = up(cfg, len(args) > 1)
		if err == nil {
			fmt.Println("Habitat is running.")
		}
	case "down":
		if len(args) > 1 {
			// Nothing is stopped on a command that was not understood.
			err = fmt.Errorf("down takes no arguments, got %q", strings.Join(args[1:], " "))
			break
		}
		err = down(cfg)
	default:
		if args[0] == "version" {
			fmt.Printf("Habitat CLI:     %s (commit %s)\n", version.Version, version.Commit)
		}
		// Templates are of this computer alone.
		var done bool
		if done, err = hostOnly(args); done {
			break
		}
		// A folder to share is looked at before anything is started.
		if args, err = shareInput(cfg, args); err != nil {
			break
		}
		// So are files and values to put in a profile or an environment.
		var input []byte
		if input, args, err = hostInput(args); err != nil {
			break
		}
		var c container
		if c, err = up(cfg, false); err == nil {
			// A login needs the terminal as a session does.
			if args[0] == "session" || (len(args) == 2 && args[0] == "agent" && args[1] == "login") {
				var code int
				if code, err = session(c, args); err == nil && code != 0 {
					os.Exit(code)
				}
			} else {
				err = forward(c, args, input)
			}
		}
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) { // the forwarded command already printed its error
			os.Exit(ee.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "habitat:", err)
		os.Exit(1)
	}
}

// callTimeout bounds every single docker invocation, so a stuck Docker never
// makes the CLI wait forever.
const callTimeout = 60 * time.Second

// docker runs the docker command and returns its trimmed standard output.
func docker(args ...string) (string, error) {
	return dockerCtx(context.Background(), args...)
}

// dockerCtx is docker with a caller-supplied deadline. The shorter of that
// deadline and callTimeout applies.
func dockerCtx(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", errors.New("the docker command was not found. Install Docker first")
		}
		if ctx.Err() != nil {
			return "", fmt.Errorf("docker %s: no answer from Docker in time", args[0])
		}
		return "", &dockerError{verb: args[0], msg: strings.TrimSpace(stderr.String()), code: cmd.ProcessState.ExitCode()}
	}
	return strings.TrimSpace(string(out)), nil
}

// dockerError is a failure reported by the docker command itself.
type dockerError struct {
	verb, msg string
	code      int
}

func (e *dockerError) Error() string { return "docker " + e.verb + ": " + e.msg }

func isNoSuchContainer(err error) bool {
	var de *dockerError
	return errors.As(err, &de) && strings.Contains(strings.ToLower(de.msg), "no such container")
}

// container is a container that has been verified to be Habitat's own.
// Every later operation uses the full ID, never the name, so a container that
// takes over the name in the meantime cannot be started or removed by mistake.
type container struct {
	id    string // full ID; "" when the container does not exist
	state string // "running", "exited", ...
}

// find looks up the Habitat container by name. A container with that name
// that Habitat did not create is an error.
func find(ctx context.Context, cfg config) (container, error) {
	id, err := dockerCtx(ctx, "container", "ls", "-a", "--no-trunc", "--filter", "name=^/?"+cfg.container+"$", "--format", "{{.ID}}")
	if err != nil || id == "" {
		return container{}, err
	}
	// Inspect by ID: status and label are read from the same container.
	out, err := dockerCtx(ctx, "container", "inspect", "--format", "{{.State.Status}} {{index .Config.Labels \""+roleLabel+"\"}}", id)
	if isNoSuchContainer(err) { // removed between the two calls
		return container{}, nil
	}
	if err != nil {
		return container{}, err
	}
	st, role, _ := strings.Cut(out, " ")
	if role != roleValue {
		return container{}, fmt.Errorf("a container named %q already exists and was not created by Habitat. Remove or rename it, or set HABITAT_CONTAINER to another name", cfg.container)
	}
	return container{id: id, state: st}, nil
}

// remove removes a verified container by ID. One that is already gone is fine.
func remove(c container) error {
	if _, err := docker("rm", "-f", c.id); err != nil && !isNoSuchContainer(err) {
		return err
	}
	return nil
}

// readyTimeout bounds the whole wait for the service, however many probes it takes.
const readyTimeout = 30 * time.Second

// up makes sure the Habitat container is running and its service answers.
// It returns the verified container.
func up(cfg config, recreate bool) (container, error) {
	ctx := context.Background()
	c, err := find(ctx, cfg)
	if err != nil {
		return c, err
	}
	if c.id != "" && recreate {
		if err := remove(c); err != nil {
			return c, err
		}
		c = container{}
	}
	switch c.state {
	case "running":
	case "":
		if _, err := docker("image", "inspect", "--format", "{{.Id}}", cfg.image); err != nil {
			return c, fmt.Errorf("the image %s is not available. Build it with `make image`", cfg.image)
		}
		sock, err := dockerSocketSource(cfg)
		if err != nil {
			return c, err
		}
		// --mount, unlike -v, fails when the source does not exist instead of
		// creating a directory there.
		id, err := docker("run", "-d",
			"--name", cfg.container,
			"--restart", "unless-stopped",
			"--label", roleLabel+"="+roleValue,
			"--mount", "type=volume,src="+cfg.volume+",dst=/data",
			"--mount", "type=bind,src="+sock+",dst=/var/run/docker.sock",
			cfg.image)
		switch {
		case err == nil:
			c = container{id: id, state: "running"}
		case strings.Contains(err.Error(), "is already in use"):
			// Another invocation created the container at the same moment.
			// Docker reserves the name before the container can be listed, so
			// look for it for a few seconds. find verifies it is ours.
			deadline := time.Now().Add(5 * time.Second)
			for c.id == "" {
				if c, err = find(ctx, cfg); err != nil {
					return c, err
				}
				if c.id == "" {
					if time.Now().After(deadline) {
						return c, fmt.Errorf("the name %q is taken, but no such container can be found", cfg.container)
					}
					time.Sleep(200 * time.Millisecond)
				}
			}
		default:
			return c, fmt.Errorf("%w\n(the Docker socket was taken from %s. Set HABITAT_DOCKER_SOCKET if that is wrong)", err, sock)
		}
	default:
		if _, err := docker("start", c.id); err != nil {
			return c, err
		}
	}
	// The same check for a container that was already running: another
	// invocation may have started it a moment ago.
	return c, waitReady(c)
}

// waitReady waits until the service answers on its API. A socket file alone
// proves nothing: one may be left over from before a restart. All probes
// share one deadline.
func waitReady(c container) error {
	ctx, cancel := context.WithTimeout(context.Background(), readyTimeout)
	defer cancel()
	last := "no answer yet"
	for i := 0; ; i++ {
		_, err := dockerCtx(ctx, "exec", c.id, "habitatd", "ctl", "ready")
		if err == nil {
			return nil
		}
		if isNoSuchContainer(err) {
			return errors.New("the Habitat container was removed while it was starting")
		}
		var de *dockerError
		if errors.As(err, &de) {
			last = de.msg
			if de.code == exitDockerUnreachable {
				return fmt.Errorf("Habitat started but cannot reach Docker from its container: %s\nIf the Docker socket is not at the default path, set HABITAT_DOCKER_SOCKET and run `habitat up --recreate`", last)
			}
		}
		if i > 5 {
			st, serr := dockerCtx(ctx, "container", "inspect", "--format", "{{.State.Status}}", c.id)
			if serr == nil && st != "running" && st != "restarting" {
				logs, _ := dockerCtx(ctx, "logs", "--tail", "20", c.id)
				return fmt.Errorf("the Habitat container stopped while starting:\n%s", logs)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the Habitat service did not become ready within %s: %s", readyTimeout, last)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// exitDockerUnreachable is the exit code of `habitatd ctl ready` when the
// service answers but cannot reach Docker. Keep in sync with cmd/habitatd.
const exitDockerUnreachable = 3

func down(cfg config) error {
	c, err := find(context.Background(), cfg)
	if err != nil || c.id == "" {
		return err
	}
	return remove(c)
}

// forward runs a command in the Habitat container with the user's terminal attached.
// forward runs a command in the Habitat container. input, when not nil, is
// its standard input.
func forward(c container, args []string, input []byte) error {
	stdin, args, err := manifestInput(args)
	if err != nil {
		return err
	}
	if stdin != os.Stdin {
		defer stdin.Close()
	}
	a := []string{"exec", "-i"}
	// A terminal is requested only when both ends are one. /dev/null is a
	// character device too, so the file mode alone does not tell.
	if input == nil && term.IsTerminal(int(stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) {
		a = append(a, "-t")
	}
	a = append(a, c.id, "habitatd", "ctl")
	cmd := exec.Command("docker", append(a, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, os.Stdout, os.Stderr
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	return cmd.Run()
}

// manifestInput handles `env create -f <file>`. The service runs in a
// container and cannot open a file on the host, so the file is opened here,
// sent as standard input, and the argument is replaced with "-".
func manifestInput(args []string) (*os.File, []string, error) {
	if len(args) < 2 || args[0] != "env" || args[1] != "create" {
		return os.Stdin, args, nil
	}
	out := append([]string(nil), args...)
	for i := 2; i < len(out); i++ {
		var path string
		switch a := out[i]; {
		case (a == "-f" || a == "--f") && i+1 < len(out):
			path = out[i+1]
			out[i+1] = "-"
		case strings.HasPrefix(a, "-f="), strings.HasPrefix(a, "--f="):
			path = a[strings.Index(a, "=")+1:]
			out[i] = "-f=-"
		default:
			continue
		}
		if path == "-" {
			return os.Stdin, out, nil
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, nil, err
		}
		return f, out, nil
	}
	return os.Stdin, args, nil
}

// How often the command in the Habitat container is told that this one is
// still here. It gives up after several of these are missed.
const pingEvery = 3 * time.Second

// session forwards a session command. The terminal stays with this process:
// when the command in the Habitat container attaches to a session, it says so
// and the two exchange frames over its standard input and output. Docker is
// not asked for a terminal, because it does not end a command when the
// terminal it was started from is closed.
func session(c container, args []string) (int, error) {
	a := []string{"exec", "-i", "-e", "HABITAT_STREAM=1"}
	if os.Getenv("TERM") != "" {
		a = append(a, "-e", "TERM")
	}
	if w, h, err := term.GetSize(int(os.Stdin.Fd())); err == nil {
		a = append(a, "-e", fmt.Sprintf("HABITAT_TERMINAL_SIZE=%d,%d", h, w))
	}
	cmd := exec.Command("docker", append(append(a, c.id, "habitatd", "ctl"), args...)...)
	// Docker gets its own process group, so that keys such as Ctrl-C reach
	// the session and not Docker.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return 1, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return 1, err
	}
	if err := cmd.Start(); err != nil {
		return 1, err
	}
	finish := func() error {
		in.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			return err
		case <-time.After(3 * time.Second):
			cmd.Process.Kill()
			<-done
			return nil
		}
	}
	r := bufio.NewReader(out)
	if head, _ := r.Peek(len(stream.Hello)); string(head) != stream.Hello {
		// An ordinary answer: a list, a confirmation, or an error.
		io.Copy(os.Stdout, r)
		in.Close()
		return 0, cmd.Wait()
	}
	line, err := r.ReadString('\n')
	names := strings.Fields(strings.TrimPrefix(line, stream.Hello))
	if err != nil || len(names) != 2 {
		finish()
		return 1, errors.New("the Habitat service answered in a way this command does not understand; the two may be of different versions. Run: habitat up --recreate")
	}
	code, err := attach.Run(stream.IO(r, in, func() { in.Close() }), names[0], names[1], pingEvery)
	finish()
	return code, err
}
