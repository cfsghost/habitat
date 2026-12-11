#!/bin/sh
# R2: mount subpaths of one volume into separate containers.
set -eu
V=habitat-poc-data; I=habitat-poc:latest
docker volume rm -f $V >/dev/null 2>&1 || true
docker volume create $V >/dev/null
# "Habitat" mounts the whole volume and prepares the layout.
docker run --rm -v $V:/data $I sh -c '
  mkdir -p /data/environments/a/workspace /data/environments/a/home \
           /data/environments/b/workspace /data/environments/b/home /data/credentials
  echo secret > /data/credentials/key
  chown -R 1000:1000 /data/environments'
run_env() { # name
  docker run --rm --user 1000:1000 \
    --mount type=volume,src=$V,dst=/workspace/$1,volume-subpath=environments/$1/workspace \
    --mount type=volume,src=$V,dst=/home/dev,volume-subpath=environments/$1/home \
    $I sh -c "echo from-$1 > /workspace/$1/file; echo home-$1 > ~/h; ls /workspace; ls / | grep -c '^data$' || true"
}
echo "env a sees:"; run_env a
echo "env b sees:"; run_env b
echo "habitat sees:"; docker run --rm -v $V:/data $I sh -c 'cd /data && find environments -type f \( -name file -o -name h \) | sort | xargs grep -H .'
echo "missing subpath:"; docker run --rm --mount type=volume,src=$V,dst=/x,volume-subpath=environments/nope $I true 2>&1 | tail -1 || true
