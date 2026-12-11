#!/bin/sh
# End-to-end check of Environments against a real Docker engine.
# Run from the repository root after `make all`:  sh test/integration.sh
#
# Every run makes up its own names (habitat-it-<random>) for the Habitat
# container, the data volume and the network, refuses to start if any of them
# already exists, and at the end removes only what carries those names. Nothing
# else on the machine is touched, including an installed Habitat or the
# leftovers of another run. Claude Code is not involved.
set -eu

RUN=habitat-it-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
export HABITAT_CONTAINER="$RUN" HABITAT_VOLUME="$RUN-data"
H=./bin/habitat
ENV=$RUN-env-web
OTHER=$RUN-env-other

fail() { echo "FAILED: $*" >&2; exit 1; }
step() { echo "--- $*"; }

if docker container inspect "$RUN" >/dev/null 2>&1 || docker volume inspect "$RUN-data" >/dev/null 2>&1 \
   || docker network inspect "$RUN" >/dev/null 2>&1 \
   || [ -n "$(docker ps -aq --filter "label=io.habitat.instance=$RUN")" ]; then
  fail "something named $RUN already exists; nothing was changed. Run the test again"
fi

# Removes what this run created: Environment containers carrying this run's
# instance label, then the three resources named after this run.
cleanup() {
  for c in $(docker ps -aq --filter "label=io.habitat.instance=$RUN" --filter label=io.habitat.role=environment); do
    docker rm -f "$c" >/dev/null 2>&1 || true
  done
  docker rm -f "$RUN" >/dev/null 2>&1 || true
  docker volume rm "$RUN-data" >/dev/null 2>&1 || true
  docker network rm "$RUN" >/dev/null 2>&1 || true
}
trap cleanup EXIT
echo "run name: $RUN"

# expect_fail <text> <command...>: the command must fail and mention the text.
expect_fail() {
  want=$1; shift
  if out=$("$@" 2>&1); then fail "succeeded but should not have: $*"; fi
  case "$out" in *"$want"*) ;; *) fail "'$*' failed without mentioning '$want': $out";; esac
}
phase() { $H env show "$1" | awk '/^Phase:/ {print $2}'; }
expect_phase() {
  got=$(phase "$1")
  if [ "$got" != "$2" ]; then fail "$1 is $got, expected $2"; fi
}
inside() { docker exec "$ENV" "$@"; }

step "start Habitat"
$H up >/dev/null

step "create an environment"
$H env create web --memory 512m --cpus 0.5
expect_phase web Running
first=$(docker inspect -f '{{.Id}}' "$ENV")

step "the container is what the design asks for"
[ "$(inside hostname)" = web ] || fail "hostname is not the environment name"
[ "$(inside id -un)" = dev ] || fail "not running as the standard user"
[ "$(inside pwd)" = /workspace/web ] || fail "working directory is not the workspace"
[ "$(inside sh -c 'echo $HOME')" = /home/dev ] || fail "HOME is wrong"
[ "$(docker inspect -f '{{.HostConfig.Memory}}' "$ENV")" = 536870912 ] || fail "memory limit not applied"
[ "$(docker inspect -f '{{.HostConfig.NanoCpus}}' "$ENV")" = 500000000 ] || fail "CPU limit not applied"
[ "$(docker inspect -f '{{.HostConfig.Privileged}}' "$ENV")" = false ] || fail "container is privileged"
if docker inspect -f '{{range .Mounts}}{{.Destination}} {{end}}' "$ENV" | grep -q docker.sock; then
  fail "the Docker socket is mounted into the environment"
fi
[ "$(docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}' "$ENV")" = "$RUN " ] \
  || fail "not on the Habitat network"
inside sh /usr/local/share/habitat/smoke-test.sh >/dev/null || fail "base image smoke test fails inside an environment"

step "workspace, HOME and tools survive a rebuild"
inside sh -c 'echo w > /workspace/web/file; echo h > ~/file; mkdir -p /opt/tools/bin; printf "#!/bin/sh\necho tool-ok\n" > /opt/tools/bin/mytool; chmod +x /opt/tools/bin/mytool; echo gone > /tmp/file'
$H env rebuild web >/dev/null
second=$(docker inspect -f '{{.Id}}' "$ENV")
[ "$first" != "$second" ] || fail "rebuild did not replace the container"
[ "$(inside cat /workspace/web/file)" = w ] || fail "workspace lost"
[ "$(inside cat /home/dev/file)" = h ] || fail "HOME lost"
[ "$(inside mytool)" = tool-ok ] || fail "tools lost or not on PATH"
if inside test -e /tmp/file; then fail "rebuild kept the old container's filesystem"; fi

step "a rebuild that cannot work leaves the running container alone"
id=$($H env show web | awk '/^ID:/ {print $2}')
set_manifest() { printf "$1" | docker exec -i "$RUN" sh -c "cat > /data/environments/$id/manifest.yaml"; }
set_manifest 'name: web\nimage: habitat-no-such-image:1\n'
expect_fail "still running" $H env rebuild web
set_manifest 'name: web\nbogus: 1\n'
expect_fail "still running" $H env rebuild web
# One more CPU than the Docker host has: Docker itself would refuse it.
set_manifest "name: web\\nresources:\\n  cpus: $(($(docker info -f '{{.NCPU}}') + 1))\\n"
expect_fail "the Docker host has only" $H env rebuild web
[ "$(docker inspect -f '{{.Id}} {{.State.Running}}' "$ENV")" = "$second true" ] || fail "a failed rebuild touched the running container"
expect_phase web Running
[ "$(inside cat /workspace/web/file)" = w ] || fail "workspace lost"
set_manifest 'name: web\nresources:\n  memory: 256m\n'
$H env rebuild web >/dev/null
[ "$(docker inspect -f '{{.HostConfig.Memory}}' "$ENV")" = 268435456 ] || fail "edited manifest not applied by rebuild"
second=$(docker inspect -f '{{.Id}}' "$ENV")

step "start on a running environment keeps the container"
$H env start web >/dev/null
[ "$(docker inspect -f '{{.Id}}' "$ENV")" = "$second" ] || fail "start replaced a running container"

step "a second environment cannot see the first one's files"
$H env create other >/dev/null
if docker exec "$OTHER" ls /workspace/web >/dev/null 2>&1; then fail "other sees web's workspace"; fi
if docker exec "$OTHER" test -e /home/dev/file; then fail "other sees web's HOME"; fi
docker exec "$OTHER" getent hosts web >/dev/null || fail "environments cannot reach each other by name"

step "restarting Habitat keeps running containers"
$H up --recreate >/dev/null
[ "$(docker inspect -f '{{.Id}}' "$ENV")" = "$second" ] || fail "restarting Habitat replaced the container"
expect_phase web Running

step "a container that dies is reported, and start brings it back"
docker kill "$ENV" >/dev/null
expect_phase web Failed
$H env start web >/dev/null
expect_phase web Running
[ "$(inside cat /workspace/web/file)" = w ] || fail "workspace lost after a crash"

step "environments whose container vanished come back when Habitat starts"
docker rm -f "$ENV" >/dev/null
$H up --recreate >/dev/null
i=0; until [ "$(phase web)" = Running ] && docker inspect "$ENV" >/dev/null 2>&1; do
  i=$((i+1)); [ $i -lt 30 ] || fail "web did not come back"; sleep 1
done

step "stop and start"
$H env stop web >/dev/null
expect_phase web Stopped
if docker inspect "$ENV" >/dev/null 2>&1; then fail "stop left the container"; fi
$H up --recreate >/dev/null
sleep 2
expect_phase web Stopped
if docker inspect "$ENV" >/dev/null 2>&1; then fail "a stopped environment was started by a restart of Habitat"; fi
$H env start web >/dev/null
[ "$(inside cat /workspace/web/file)" = w ] || fail "workspace lost after stop and start"

step "create from a manifest file"
m=$(mktemp)
printf 'name: from-file\ndescription: From a file\nagents:\n  - type: claude-code\nresources:\n  memory: 256m\n' > "$m"
$H env create -f "$m" >/dev/null
expect_phase from-file Running
$H env show from-file | grep -q 'From a file' || fail "description not shown"

step "bad requests are refused with a reason"
expect_fail "already exists" $H env create web
expect_fail "not valid" $H env create Bad_Name
expect_fail "below the minimum" $H env create tiny --memory 1m
expect_fail "no environment named" $H env start nope
expect_fail "--yes" $H env delete web
printf 'name: p\nports: [3000]\n' > "$m"
expect_fail "not supported by this version" $H env create -f "$m"
printf 'name: two\n---\nname: two\nbogus: 1\n' > "$m"
expect_fail "more than one YAML document" $H env create -f "$m"
expect_fail "no environment named" $H env show two
rm -f "$m"
expect_fail "not present on this host" $H env create noimage --image habitat-no-such-image:1
expect_phase noimage Failed
expect_fail "not built on the Habitat base image" $H env create plain --image debian:trixie-slim
expect_phase plain Failed

step "delete removes the container and the data, and only that environment's"
id=$($H env show web | awk '/^ID:/ {print $2}')
$H env delete web --yes >/dev/null
if docker inspect "$ENV" >/dev/null 2>&1; then fail "delete left the container"; fi
if docker exec "$RUN" test -e "/data/environments/$id"; then fail "delete left the data"; fi
expect_fail "no environment named" $H env show web
docker exec "$OTHER" true || fail "deleting web affected other"
$H env list

echo "integration test passed"
