#!/bin/sh
# A7: while sessions are running, add a pre-trusted path to .claude.json from outside
# (as Habitat would), using write-to-temp and rename. Only the "projects" key is touched.
set -eu
V=habitat-poc-data; I=habitat-poc:latest; P=${1:-/workspace/d}
docker run --rm --user 1000:1000 --mount type=volume,src=$V,dst=/cfg,volume-subpath=agent-state/claude-code $I python3 -c '
import json,os,sys
f="/cfg/.claude.json"; d=json.load(open(f)); n=len(d.get("projects",{}))
d.setdefault("projects",{})[sys.argv[1]]={"hasTrustDialogAccepted":True}
t=f+".habitat-tmp"; open(t,"w").write(json.dumps(d,indent=2)); os.rename(t,f)
print("projects before:",n,"after:",len(d["projects"]), "keys:",len(d))' "$P"
