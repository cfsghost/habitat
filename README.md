# habitat
 A unified runtime and environment manager for coding agents, featuring isolated containers, centralized authentication, automatic token management, and portable workspaces.

## Status

Early development. See `docs/design.md` and `docs/implementation-plan.md`.

## Development

Requires Go and Docker (Engine 26 or newer).

```sh
make all            # builds bin/habitat (host CLI), the habitat:dev image, and the habitat-base:dev image
bin/habitat version # starts the Habitat container if needed and asks it for its version
bin/habitat down    # stops and removes the container; the habitat-data volume is kept
make test
make integration    # end-to-end test against the local Docker, with its own container and volume
```

Environments:

```sh
bin/habitat env create web --memory 4g   # create and start an Environment
bin/habitat env create -f manifest.yaml  # or from a manifest
bin/habitat env list
bin/habitat env show web
bin/habitat env stop web                 # removes the container; workspace, HOME and tools are kept
bin/habitat env start web
bin/habitat env rebuild web              # replace the container with a new one from the manifest
bin/habitat env exec web -- git status   # run one command in the Environment and print its output
bin/habitat env delete web --yes         # removes the container and all of the Environment's data
```

Sessions (a shell, or a command, on a terminal of its own that keeps running when you leave):

```sh
bin/habitat session start web                      # a shell in the Environment, attached
bin/habitat session start web --name build -- make watch
bin/habitat session start web --detach             # start without attaching
bin/habitat session list                           # running sessions of all Environments, or: session list web
bin/habitat session list --all                     # also those that ended, with how they ended
bin/habitat session attach web 1                   # by ID or by name
bin/habitat session stop web build                 # ends it and takes it off the list
```

While attached, Ctrl-] then `d` leaves the session running, and Ctrl-] twice sends a Ctrl-] to the program. Closing the terminal also leaves it running. Sessions survive restarts of the Habitat container and end when their Environment stops.

Claude Code is downloaded once and shared read-only by every Environment:

```sh
bin/habitat agent install                          # the latest version; or: stable, or a number such as 2.1.332
bin/habitat agent list
bin/habitat agent default 2.1.332                  # the version Environments use unless their manifest names one
bin/habitat agent remove 2.1.300                   # refused while it is the default or runs in an Environment
bin/habitat agent login                            # sign in to Claude once, for every Environment
bin/habitat agent status                           # whether there is a login, and when it expires
bin/habitat agent logout
bin/habitat session start web --claude             # Claude Code in the Environment, attached
bin/habitat session start web --claude -- --continue
```

A download is installed only if its release manifest is signed by Anthropic's release key and the executable has the size and checksum that manifest states.

`agent login` runs Claude Code's own login in a short-lived container and connects your terminal to it. Habitat does not read or store the login. Every Environment uses it. Remote Control is on by default: Habitat writes `remoteControlAtStartup: true` once, into the shared `settings.json` when there is none, and does not change that file afterwards, so you can turn it off there. Habitat names each Claude Code session after its Environment (`--name blog`, or `--name blog-build` for a session started with `--name build`), which is what the Claude app is expected to show. If you pass a name to Claude Code yourself (`-- --name mine`), yours is used. An Environment created before this needs `habitat env rebuild <name>` once. An Environment's manifest can pin the version and set how Claude Code is launched:

```yaml
name: web
agents:
  - type: claude-code
    version: 2.1.332          # optional; the default version otherwise
    permissionMode: plan      # optional; passed as --permission-mode
    model: opus               # optional; passed as --model
    args: ["--verbose"]       # optional; added after those
```

An Environment created before this version of Habitat needs `bin/habitat env rebuild <name>` once before it can run Claude Code. Signing in to Claude from an Environment (a login shared by all of them) is milestone 1a.7.

### When something is wrong

- `bin/habitat env list` shows each Environment's phase and, for one that is `Failed`, the reason. `bin/habitat env start <name>` tries again.
- After a reboot of the host, Docker starts the Habitat container and Habitat starts the Environments that were running. Sessions do not survive a reboot; a Claude Code conversation can be resumed in a new session (`bin/habitat session start <name> --claude -- --continue`).
- If a command says that the helper in an Environment does not answer, `bin/habitat env rebuild <name>` replaces the container and keeps workspace, HOME and tools.
- The service's log is the Habitat container's output: `docker logs habitat` (one JSON object per line).

A manifest supports `name`, `description`, `image`, `agents` and `resources` (`cpus`, `memory`) so far. After rebuilding the `habitat:dev` image, run `bin/habitat up --recreate` to use it; running Environments are kept.

The CLI reads `HABITAT_IMAGE`, `HABITAT_CONTAINER`, `HABITAT_VOLUME`, and `HABITAT_DOCKER_SOCKET`. The last one is the path of the Docker engine's socket, which is mounted into the Habitat container. On Linux it defaults to the socket the `docker` command is using (so rootless Docker works). Elsewhere it defaults to `/var/run/docker.sock`. Run `bin/habitat help` for the list.
