# The Habitat base image: what every Environment container is built on.
# Build with: make base
#
# It guarantees what Habitat depends on (design 7.4): a glibc system, the
# standard non-root user and its HOME, CA certificates, git and a shell, and
# the runtimes that user-level MCP servers commonly need (Node.js, Python, uv).
# Anything project-specific belongs in an Environment's Toolchain, not here.
ARG UV_VERSION=0.13.14
ARG NODE_VERSION=24
FROM ghcr.io/astral-sh/uv:${UV_VERSION} AS uv
# Node.js comes from the official image. Debian's own npm package pulls in
# several hundred packages and roughly doubles the size of this image.
FROM node:${NODE_VERSION}-trixie-slim AS node

FROM debian:trixie-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl wget git openssh-client gnupg \
      bash less nano procps psmisc file tzdata \
      jq ripgrep unzip zip xz-utils bzip2 \
      python3 python3-venv python3-pip \
    && rm -rf /var/lib/apt/lists/*

# Node.js with npm, npx and corepack.
COPY --from=node /usr/local/bin/node /usr/local/bin/
COPY --from=node /usr/local/lib/node_modules /usr/local/lib/node_modules
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
    && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx \
    && if [ -d /usr/local/lib/node_modules/corepack ]; then \
         ln -s ../lib/node_modules/corepack/dist/corepack.js /usr/local/bin/corepack; fi

# uv and uvx: many Python MCP servers are started with uvx.
COPY --from=uv /uv /uvx /usr/local/bin/

# The standard user. Its UID is adjusted by the helper at container start when
# Habitat is configured with a different one. There is deliberately no sudo.
ARG HABITAT_UID=1000
RUN groupadd --gid ${HABITAT_UID} dev \
    && useradd --uid ${HABITAT_UID} --gid ${HABITAT_UID} --create-home --shell /bin/bash dev \
    && mkdir -p /workspace /opt/tools /opt/habitat \
    && chown dev:dev /workspace /opt/tools

ENV LANG=C.UTF-8 \
    PATH=/opt/tools/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

LABEL io.habitat.role=base
USER dev
WORKDIR /workspace

# Run what the image promises, as the standard user, on the architecture being
# built. Node.js and uv are copied from other images, so a change upstream (for
# example a new shared library dependency) would otherwise only show up when a
# container first runs them. A failure here fails the build.
COPY smoke-test.sh /usr/local/share/habitat/smoke-test.sh
RUN sh /usr/local/share/habitat/smoke-test.sh
CMD ["bash"]
