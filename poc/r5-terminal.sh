#!/bin/sh
# R5: a terminal session held inside the Environment container survives the
# controlling ("Habitat") container going away, and can be reattached.
set -eu
V=habitat-poc-data; I=habitat-poc:latest; HERE=$(cd "$(dirname "$0")" && pwd)
docker run --rm -v $V:/data $I sh -c 'mkdir -p /data/environments/a/run && chown 1000:1000 /data/environments/a/run'
docker rm -f poc-env poc-habitat >/dev/null 2>&1 || true
docker run -d --name poc-env --user 1000:1000 -v "$HERE/r5-holder.py":/holder.py:ro \
  --mount type=volume,src=$V,dst=/run/habitat,volume-subpath=environments/a/run $I \
  python3 /holder.py /run/habitat/s1.sock sh -c 'i=0; while :; do i=$((i+1)); echo "tick $i pid $$"; sleep 1; done' >/dev/null
client='import socket,time
s=socket.socket(socket.AF_UNIX); s.connect("/data/environments/a/run/s1.sock"); s.settimeout(0.5)
out=b""; end=time.time()+2.5
while time.time()<end:
    try: out+=s.recv(65536)
    except socket.timeout: pass
w=out.decode().split(); print("received", out.count(b"tick"), "ticks; first", w[1], "last", w[-3], "pid", w[-1], flush=True)'
echo "first habitat container attaches:"
docker run -d --name poc-habitat -v $V:/data $I python3 -c "$client" >/dev/null; sleep 4; docker logs poc-habitat
docker rm -f poc-habitat >/dev/null; echo "habitat container removed; waiting 3s"; sleep 3
echo "new habitat container reattaches:"
docker run --rm -v $V:/data $I python3 -c "$client"
docker rm -f poc-env >/dev/null
