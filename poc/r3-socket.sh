#!/bin/sh
# R3: a Unix socket in a volume subpath, used across two containers.
set -eu
V=habitat-poc-data; I=habitat-poc:latest
docker run --rm -v $V:/data $I sh -c 'mkdir -p /data/environments/a/run && chown 1000:1000 /data/environments/a/run'
docker rm -f poc-helper >/dev/null 2>&1 || true
# "helper" in the Environment container listens on its run/ subpath as non-root.
docker run -d --name poc-helper --user 1000:1000 \
  --mount type=volume,src=$V,dst=/run/habitat,volume-subpath=environments/a/run $I \
  python3 -c '
import socket,os
p="/run/habitat/helper.sock"
if os.path.exists(p): os.unlink(p)
s=socket.socket(socket.AF_UNIX); s.bind(p); s.listen()
while True:
    c,_=s.accept(); c.sendall(b"helper got: "+c.recv(100)); c.close()' >/dev/null
sleep 1
# "Habitat" (root, whole volume) connects to it.
docker run --rm -v $V:/data $I python3 -c '
import socket
s=socket.socket(socket.AF_UNIX); s.connect("/data/environments/a/run/helper.sock")
s.sendall(b"hello from habitat"); print(s.recv(100).decode())'
# Restart the "Habitat" side: the helper keeps running and still answers.
docker run --rm -v $V:/data $I python3 -c '
import socket
s=socket.socket(socket.AF_UNIX); s.connect("/data/environments/a/run/helper.sock")
s.sendall(b"second habitat"); print(s.recv(100).decode())'
docker rm -f poc-helper >/dev/null
