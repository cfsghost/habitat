#!/bin/sh
# Owner-run. Opens an interactive Claude Code session in a throwaway "Environment"
# container that mounts the shared Claude Code configuration directory.
#   ./a-env.sh login        first time: log in here with /login
#   ./a-env.sh a            then, in separate terminals: ./a-env.sh a, b, c
#   VER=2.1.300 ./a-env.sh b   (R6: a different Claude Code version; run ./r1-executable.sh 2.1.300 first)
# Extra arguments are passed to claude, e.g. ./a-env.sh a remote-control
#   BURN=1 ./a-env.sh b remote-control   uses up process IDs first, to force the same IDs as another container
set -eu
V=habitat-poc-data; I=habitat-poc:latest
NAME=${1:?environment name}; shift
VER=${VER:-$(docker run --rm -v $V:/data $I sh -c 'ls /data/agents/claude-code | sort -V | tail -1')}
# Prepare directories. Only a settings file is written; credentials are never touched.
docker run --rm -v $V:/data $I sh -c "
  set -eu; s=/data/agent-state/claude-code; e=/data/environments/$NAME
  mkdir -p \$s \$e/workspace \$e/home
  [ -f \$s/settings.json ] || echo '{ \"remoteControlAtStartup\": true }' > \$s/settings.json
  chown 1000:1000 \$s \$s/settings.json \$e/workspace \$e/home"
exec docker run --rm -it --name poc-env-$NAME --hostname $NAME --user 1000:1000 \
  --mount type=volume,src=$V,dst=/opt/habitat/agents/claude-code,volume-subpath=agents/claude-code/$VER,readonly \
  --mount type=volume,src=$V,dst=/home/dev/.claude-shared,volume-subpath=agent-state/claude-code \
  --mount type=volume,src=$V,dst=/workspace/$NAME,volume-subpath=environments/$NAME/workspace \
  --mount type=volume,src=$V,dst=/home/dev,volume-subpath=environments/$NAME/home \
  -e CLAUDE_CONFIG_DIR=/home/dev/.claude-shared -e DISABLE_AUTOUPDATER=1 -e DISABLE_UPDATES=1 \
  -e TERM="${TERM:-xterm-256color}" -w /workspace/$NAME \
  -e BURN="${BURN:-0}" \
  $I sh -c 'i=0; while [ $i -lt $BURN ]; do /bin/true; i=$((i+1)); done; exec /opt/habitat/agents/claude-code/claude "$@"' claude "$@"
