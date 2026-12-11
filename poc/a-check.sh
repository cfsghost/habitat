#!/bin/sh
# Reports the state of the shared configuration directory without reading credentials:
# Claude Code's own `auth status`, file names, and whether the JSON state files still parse.
set -eu
V=habitat-poc-data; I=habitat-poc:latest
VER=${VER:-$(docker run --rm -v $V:/data $I sh -c 'ls /data/agents/claude-code | sort -V | tail -1')}
docker run --rm --user 1000:1000 \
  --mount type=volume,src=$V,dst=/opt/cc,volume-subpath=agents/claude-code/$VER,readonly \
  --mount type=volume,src=$V,dst=/cfg,volume-subpath=agent-state/claude-code \
  -e CLAUDE_CONFIG_DIR=/cfg -e DISABLE_AUTOUPDATER=1 -e DISABLE_UPDATES=1 $I sh -c '
    date -u; /opt/cc/claude auth status | grep -v "email\|orgName\|orgId" ; echo "exit=$?"
    echo "-- top level:"; ls -A /cfg
    echo "-- projects:"; ls -A /cfg/projects 2>/dev/null || true
    echo "-- json:"; for f in /cfg/.claude.json /cfg/settings.json; do
      python3 -c "import json,sys; json.load(open(sys.argv[1])); print(sys.argv[1], \"parses\")" $f 2>&1 | tail -1; done
    echo "-- trusted paths:"; python3 -c "
import json; d=json.load(open(\"/cfg/.claude.json\")).get(\"projects\",{})
for k,v in d.items(): print(k, \"trusted=\",v.get(\"hasTrustDialogAccepted\"))" 2>&1 | tail -8'
