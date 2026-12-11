#!/bin/sh
# R4: share a host folder into a container as a non-root user and check ownership both ways.
set -eu
I=habitat-poc:latest; D=${1:?host folder to use (must exist and be empty)}
echo "host file" > "$D/from-host.txt"
docker run --rm --user 1000:1000 --mount type=bind,src="$D",dst=/workspace/share $I sh -c '
  id -u; ls -ln /workspace/share; cat /workspace/share/from-host.txt
  echo "container file" > /workspace/share/from-container.txt && echo write-ok'
echo "read-only:"; docker run --rm --user 1000:1000 --mount type=bind,src="$D",dst=/workspace/share,readonly $I sh -c 'echo x > /workspace/share/ro.txt' 2>&1 | tail -1 || true
echo "host view:"; ls -ln "$D"; cat "$D/from-container.txt"
echo "missing path:"; docker run --rm --mount type=bind,src="$D/does-not-exist",dst=/x $I true 2>&1 | tail -2 | head -1 || true
