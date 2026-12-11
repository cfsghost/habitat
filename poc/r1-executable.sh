#!/bin/sh
# R1: download the Claude Code Linux executable into the volume, verify it,
# and run it from a read-only mount at an arbitrary path with updates disabled.
set -eu
V=habitat-poc-data; I=habitat-poc:latest
BASE=https://downloads.claude.ai/claude-code-releases
VER=${1:-$(curl -fsSL $BASE/latest)}
ARCH=$(docker version --format '{{.Server.Arch}}'); [ "$ARCH" = amd64 ] && ARCH=x64
echo "version=$VER platform=linux-$ARCH"
# "Habitat" downloads and verifies; it never executes the file.
docker run --rm -v $V:/data $I sh -c "
  set -eu; d=/data/agents/claude-code/$VER; mkdir -p \$d
  [ -f \$d/claude ] || curl -fsSL -o \$d/claude $BASE/$VER/linux-$ARCH/claude
  want=\$(curl -fsSL $BASE/$VER/manifest.json | python3 -c 'import json,sys; print(json.load(sys.stdin)[\"platforms\"][\"linux-$ARCH\"][\"checksum\"])')
  got=\$(sha256sum \$d/claude | cut -d\" \" -f1)
  [ \"\$want\" = \"\$got\" ] && echo checksum-ok || { echo checksum-MISMATCH; exit 1; }
  chmod 555 \$d/claude; ls -l \$d"
# An "Environment" runs it read-only, as non-root, with an empty config dir.
docker run --rm --user 1000:1000 \
  --mount type=volume,src=$V,dst=/opt/habitat/agents/claude-code,volume-subpath=agents/claude-code/$VER,readonly \
  --tmpfs /cfg:uid=1000,gid=1000 \
  -e CLAUDE_CONFIG_DIR=/cfg -e DISABLE_AUTOUPDATER=1 -e DISABLE_UPDATES=1 \
  $I sh -c '
    /opt/habitat/agents/claude-code/claude --version
    /opt/habitat/agents/claude-code/claude auth status; echo "auth-status-exit=$?"
    touch /opt/habitat/agents/claude-code/x 2>&1 | tail -1
    echo "config dir after run:"; ls -A /cfg; echo "home after run:"; ls -A ~ | grep -v "^.bash\|^.profile" || true'
