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

A manifest supports `name`, `description`, `image`, `agents` and `resources` (`cpus`, `memory`) so far. There is no command to enter an Environment yet (milestone 1a.5); until then use `docker exec -it habitat-env-web bash`. After rebuilding the `habitat:dev` image, run `bin/habitat up --recreate` to use it; running Environments are kept.

The CLI reads `HABITAT_IMAGE`, `HABITAT_CONTAINER`, `HABITAT_VOLUME`, and `HABITAT_DOCKER_SOCKET`. The last one is the path of the Docker engine's socket, which is mounted into the Habitat container. On Linux it defaults to the socket the `docker` command is using (so rootless Docker works). Elsewhere it defaults to `/var/run/docker.sock`. Run `bin/habitat help` for the list.
