#!/bin/sh
# A6: rename an Environment the way Habitat would: move its directories, its
# conversation history folder, and its trust entry. The Environment must be stopped.
set -eu
V=habitat-poc-data; I=habitat-poc:latest; OLD=${1:?old name}; NEW=${2:?new name}
docker ps --format '{{.Names}}' | grep -qx "poc-env-$OLD" && { echo "$OLD is running"; exit 1; }
docker run --rm -v $V:/data $I sh -c "
  set -eu; s=/data/agent-state/claude-code
  mv /data/environments/$OLD /data/environments/$NEW
  mv \$s/projects/-workspace-$OLD \$s/projects/-workspace-$NEW
  echo 'history files:'; ls \$s/projects/-workspace-$NEW
  echo 'old path still mentioned inside history files:'; grep -l '\"cwd\":\"/workspace/$OLD\"' \$s/projects/-workspace-$NEW/*.jsonl | wc -l
  su dev -c \"python3 - <<'PY'
import json,os
f='\$s/.claude.json'; d=json.load(open(f)); p=d['projects']
p['/workspace/$NEW']=p.pop('/workspace/$OLD')
t=f+'.habitat-tmp'; open(t,'w').write(json.dumps(d,indent=2)); os.rename(t,f); print('trust entry moved')
PY\""
