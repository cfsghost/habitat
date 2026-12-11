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
```

The CLI reads `HABITAT_IMAGE`, `HABITAT_CONTAINER`, `HABITAT_VOLUME`, and `HABITAT_DOCKER_SOCKET`. The last one is the path of the Docker engine's socket, which is mounted into the Habitat container. On Linux it defaults to the socket the `docker` command is using (so rootless Docker works). Elsewhere it defaults to `/var/run/docker.sock`. Run `bin/habitat help` for the list.
