#!/bin/sh
# End-to-end check of Environments against a real Docker engine.
# Run from the repository root after `make all`:  sh test/integration.sh
#
# Every run makes up its own names (habitat-it-<random>) for the Habitat
# container, the data volume and the network, refuses to start if any of them
# already exists, and at the end removes only what carries those names. Nothing
# else on the machine is touched, including an installed Habitat or the
# leftovers of another run. Claude Code itself is never run or downloaded: a
# stand-in script takes its place.
set -eu

RUN=habitat-it-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
export HABITAT_CONTAINER="$RUN" HABITAT_VOLUME="$RUN-data"
H=./bin/habitat
ENV=$RUN-env-web
# Folders of this computer that the run shares with environments. They are
# next to the built programs, which Docker can reach on every setup this
# test has run on.
SHARE=$PWD/bin/$RUN-share
OTHER=$RUN-env-other

fail() { echo "FAILED: $*" >&2; exit 1; }
step() { echo "--- $*"; }

if docker container inspect "$RUN" >/dev/null 2>&1 || docker volume inspect "$RUN-data" >/dev/null 2>&1 \
   || docker network inspect "$RUN" >/dev/null 2>&1 \
   || docker image inspect "$RUN-entry" >/dev/null 2>&1 \
   || [ -n "$(docker ps -aq --filter "label=io.habitat.instance=$RUN")" ]; then
  fail "something named $RUN already exists; nothing was changed. Run the test again"
fi

# Removes what this run created: Environment and utility containers carrying
# this run's instance label, then the three resources named after this run.
cleanup() {
  for c in $(docker ps -aq --filter "label=io.habitat.instance=$RUN" --filter label=io.habitat.role=environment) \
           $(docker ps -aq --filter "label=io.habitat.instance=$RUN" --filter label=io.habitat.role=utility); do
    docker rm -f "$c" >/dev/null 2>&1 || true
  done
  docker rm -f "$RUN" >/dev/null 2>&1 || true
  rm -rf "$SHARE" 2>/dev/null || true
  docker rmi "$RUN-entry" >/dev/null 2>&1 || true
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
[ "$(inside id -u)" != 0 ] || fail "the environment runs as root"
[ "$(docker inspect -f '{{.Config.User}}' "$ENV")" = 1000:1000 ] || fail "the container's user is not the standard one"
[ "$(docker inspect -f '{{len .HostConfig.CapAdd}}' "$ENV")" = 0 ] || fail "capabilities were added to the container"
[ "$(docker inspect -f '{{len .HostConfig.PortBindings}}' "$ENV")" = 0 ] || fail "the container publishes ports"
[ "$(docker inspect -f '{{.HostConfig.PidMode}}{{.HostConfig.IpcMode}}{{.HostConfig.UsernsMode}}' "$ENV" | grep -c host)" = 0 ] || fail "the container shares a namespace with the host"
if inside sh -c 'command -v sudo' >/dev/null 2>&1; then fail "sudo is present in the environment"; fi
if inside sh -c '[ -e /var/run/docker.sock ] || [ -e /run/docker.sock ]'; then fail "a Docker socket is visible in the environment"; fi
if docker inspect -f '{{range .Mounts}}{{.Destination}} {{end}}' "$ENV" | grep -q docker.sock; then
  fail "the Docker socket is mounted into the environment"
fi
[ "$(docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}' "$ENV")" = "$RUN " ] \
  || fail "not on the Habitat network"
inside sh /usr/local/share/habitat/smoke-test.sh >/dev/null || fail "base image smoke test fails inside an environment"

step "the helper is the main process and runs commands for Habitat"
case "$(docker inspect -f '{{json .Config.Entrypoint}}' "$ENV")" in
  '["/opt/habitat/helper","serve",'*) ;;
  *) fail "the helper is not the container's entrypoint";;
esac
[ "$(docker inspect -f '{{.Config.User}}' "$ENV")" = 1000:1000 ] || fail "the container's user is not set by number"
[ "$($H env exec web -- id -un)" = dev ] || fail "commands do not run as the standard user"
[ "$($H env exec web -- pwd)" = /workspace/web ] || fail "commands do not run in the workspace"
[ "$($H env exec web -- sh -c 'echo $HOME $HOSTNAME; cat /proc/$PPID/comm')" = "/home/dev web
helper" ] || fail "commands are not started by the helper with the environment's settings"
[ "$($H env exec web -- sh -c 'echo out; echo err >&2' 2>/dev/null)" = out ] || fail "standard output and error are mixed"
[ "$($H env exec web -- sh -c 'echo out; echo err >&2' 2>&1 >/dev/null)" = err ] || fail "standard error is lost"
set +e; $H env exec web -- sh -c 'exit 7'; code=$?; set -e
[ "$code" = 7 ] || fail "exit code 7 arrived as $code"
[ "$($H env exec web -- sh -c 'setsid sleep 300 & echo detached')" = detached ] || fail "a command with a detached child gave no output"
if inside pgrep -x sleep >/dev/null; then fail "a detached process outlived its command"; fi
set +e; out=$($H env exec web --timeout 1 -- sh -c 'echo before; setsid sleep 300 & sleep 60' 2>&1); code=$?; set -e
[ "$code" = 124 ] || fail "a command past its timeout exited with $code"
# The two streams reach this shell separately, so their order is not fixed.
case "$out" in *before*) ;; *) fail "output written before the timeout was lost: $out";; esac
case "$out" in *"ended after 1 seconds"*) ;; *) fail "timeout output: $out";; esac
if inside pgrep -x sleep >/dev/null; then fail "a command past its timeout, or something it started, is still running"; fi
expect_fail "executable file not found" $H env exec web -- habitat-no-such-program
expect_fail "no environment named" $H env exec nope -- true
expect_fail "missing command" $H env exec web
[ "$(inside stat -c '%U %a' /run/habitat/helper.sock)" = "dev 600" ] || fail "the helper socket is open to others"
if inside sh -c 'echo x >> /opt/habitat/helper' 2>/dev/null; then fail "the helper program can be changed from inside"; fi

step "a socket swapped from inside the environment is not followed"
# The name flips between the helper's real socket and a link to the path of
# Habitat's own API socket, as fast as a shell can, while commands are sent.
# Each must either run in the environment or fail because the helper does not
# answer. Any other outcome means the link was followed.
docker exec -d "$ENV" sh -c '
  cd /run/habitat && mv helper.sock real.sock
  while [ -e real.sock ]; do
    ln -s /run/habitat/habitatd.sock t1 && mv -T t1 helper.sock
    ln real.sock t2 && mv -T t2 helper.sock
  done'
i=0; ran=0; refused=0
while [ $i -lt 40 ]; do
  i=$((i+1))
  if out=$($H env exec web -- echo reached-web 2>&1); then
    [ "$out" = reached-web ] || fail "unexpected output while the socket was being swapped: $out"
    ran=$((ran+1))
  else
    case "$out" in *"does not answer"*) refused=$((refused+1));; *) fail "a swapped socket was followed: $out";; esac
  fi
done
echo "    $ran commands ran, $refused were refused"
inside sh -c 'rm /run/habitat/real.sock; sleep 0.3; rm -f /run/habitat/helper.sock /run/habitat/t1 /run/habitat/t2; ln -s /run/habitat/habitatd.sock /run/habitat/helper.sock'
expect_fail "does not answer" $H env exec web -- true
$H env rebuild web >/dev/null
[ "$($H env exec web -- echo back)" = back ] || fail "a rebuild did not bring the helper back"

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
[ "$($H env exec other -- hostname)" = other ] || fail "a command for other ran somewhere else"
[ "$(docker exec "$OTHER" ls /run/habitat)" = helper.sock ] || fail "other's run directory holds more than its own socket"
docker exec "$OTHER" getent hosts web >/dev/null || fail "environments cannot reach each other by name"

step "restarting Habitat keeps running containers"
$H up --recreate >/dev/null
[ "$(docker inspect -f '{{.Id}}' "$ENV")" = "$second" ] || fail "restarting Habitat replaced the container"
expect_phase web Running
[ "$($H env exec web -- cat /workspace/web/file)" = w ] || fail "the helper cannot be reached after Habitat restarted"

step "a container that dies is reported, and start brings it back"
docker kill "$ENV" >/dev/null
expect_phase web Failed
expect_fail "not running" $H env exec web -- true
$H env start web >/dev/null
expect_phase web Running
[ "$(inside cat /workspace/web/file)" = w ] || fail "workspace lost after a crash"

step "environments whose container vanished come back when Habitat starts"
docker rm -f "$ENV" >/dev/null
$H up --recreate >/dev/null
i=0; until [ "$(phase web)" = Running ] && docker inspect "$ENV" >/dev/null 2>&1; do
  i=$((i+1)); [ $i -lt 30 ] || fail "web did not come back"; sleep 1
done

step "after a reboot of the host, environments that were running come back"
# What a reboot leaves: every container stopped, none removed. Docker then
# starts the Habitat container again (restart policy), and only that one.
$H env create resting >/dev/null
$H env stop resting >/dev/null
docker stop -t 2 "$ENV" "$OTHER" "$RUN" >/dev/null
[ "$(docker inspect -f '{{.HostConfig.RestartPolicy.Name}}' "$RUN")" = unless-stopped ] || fail "Docker would not start Habitat again after a reboot"
[ "$(docker inspect -f '{{.HostConfig.RestartPolicy.Name}}' "$ENV")" = no ] || fail "Docker, not Habitat, would start the environment"
docker start "$RUN" >/dev/null
i=0; until [ "$(phase web 2>/dev/null)" = Running ] && [ "$(phase other 2>/dev/null)" = Running ]; do
  i=$((i+1)); [ $i -lt 30 ] || fail "environments did not come back: $($H env list)"; sleep 1
done
[ "$(inside cat /workspace/web/file)" = w ] || fail "workspace lost over a reboot"
expect_phase resting Stopped
if docker inspect "$RUN-env-resting" >/dev/null 2>&1; then fail "a stopped environment was started after a reboot"; fi
$H env exec web -- true || fail "an environment that came back cannot be used"
$H env delete resting --yes >/dev/null

step "a session keeps running with nobody attached"
running() { inside sh -c 'for p in /proc/[0-9]*; do tr "\0" " " < $p/cmdline 2>/dev/null; echo; done' | grep -c -- "$1" || true; }
attached() { docker exec "$RUN" sh -c 'for p in /proc/[0-9]*; do tr "\0" " " < $p/cmdline 2>/dev/null; echo; done' | grep -c 'ctl session' || true; }
$H session start web --detach --name main >/dev/null
$H session list | grep -q 'web  *1  *main  *shell  *running' || fail "the session is not listed: $($H session list)"
out=$( (printf 'echo first-$((40+2)); KEPT=yes\n'; sleep 2) | $H session attach web main 2>&1)
case "$out" in *first-42*"left session main running"*) ;; *) fail "attach did not show the session: $out";; esac
$H session list web | grep -q 'main  *shell  *running  *0 ' || fail "the session did not survive being left: $($H session list web)"

step "a session can be returned to after Habitat restarts"
$H up --recreate >/dev/null
out=$( (printf 'echo again-$KEPT\n'; sleep 2) | $H session attach web 1 2>&1)
case "$out" in *first-42*again-yes*) ;; *) fail "the session was not the same one, or its earlier output was not shown: $out";; esac

step "a client that is killed leaves nothing attached"
# Only the docker client that this run's own command started is killed: it is
# found as a child of that command, never by what its command line looks like.
sleep 30 | $H session attach web main >/dev/null 2>&1 &
mine=$!
i=0; until [ "$(attached)" = 1 ]; do i=$((i+1)); [ $i -lt 20 ] || fail "attach did not start"; sleep 0.5; done
client=$(pgrep -P "$mine" -x docker || true)
case "$client" in ''|*[!0-9]*) fail "expected one docker client under this run's command, found: '$client'";; esac
kill -9 "$client"
wait "$mine" 2>/dev/null || true
i=0; until [ "$(attached)" = 0 ]; do i=$((i+1)); [ $i -lt 50 ] || fail "the command in the Habitat container outlived its client"; sleep 0.5; done
$H session list web | grep -q 'main  *shell  *running  *0 ' || fail "the session did not survive its client: $($H session list web)"

step "the end of a session is reported, with its exit code"
code=0; (printf 'exit 7\n'; sleep 2) | $H session attach web main >/dev/null 2>&1 || code=$?
[ "$code" = 7 ] || fail "attach ended with $code, expected the session's 7"
$H session list --all web | grep -q 'ended (7)' || fail "the ended session is not listed as such"
if $H session list web | grep -q 'ended (7)'; then fail "an ended session is listed without --all"; fi
$H session list web | grep -q '1 ended' || fail "nothing says that a session ended: $($H session list web)"
$H session stop web main | grep -q 'Removed session .* from the list of web (it had ended with an error, exit code 7)' || fail "removing an ended session did not say so"
expect_fail "no such session" $H session attach web nope
expect_fail "habitat session list --all web" $H session stop web nope
# What kind of error it is to the program is not shown to the user.
case "$($H session stop web nope 2>&1)" in *invalid:*|*"refused by"*) fail "an error is shown with its internal prefix";; esac
case "$($H env show nope 2>&1)" in "habitat: no environment named"*) ;; *) fail "unexpected wording: $($H env show nope 2>&1)";; esac
expect_fail "unknown option --bogus" $H session start web --bogus
expect_fail "option --name needs a value" $H session start web --name
expect_fail "session name" $H session start web --detach --name 'Not A Name'

step "stopping a session ends what it started"
$H session start web -d --name bg -- sh -c 'sleep 4242 & sleep 4243' >/dev/null
i=0; until [ "$(running '^sleep 424')" = 2 ]; do i=$((i+1)); [ $i -lt 20 ] || fail "the session's command is not running"; sleep 0.5; done
$H session stop web bg | grep -q 'Stopped session .* in web' || fail "stop did not say what it did"
i=0; until [ "$(running '^sleep 424')" = 0 ]; do i=$((i+1)); [ $i -lt 20 ] || fail "a stopped session left processes behind"; sleep 0.5; done
if $H session list --all web | grep -q ' bg '; then fail "a stopped session is still listed"; fi

step "stop and start"
$H env stop web >/dev/null
expect_phase web Stopped
if docker inspect "$ENV" >/dev/null 2>&1; then fail "stop left the container"; fi
expect_fail "env start web" $H env exec web -- true
expect_fail "is not running" $H session list web
expect_fail "is not running" $H session start web --detach
$H up --recreate >/dev/null
sleep 2
expect_phase web Stopped
if docker inspect "$ENV" >/dev/null 2>&1; then fail "a stopped environment was started by a restart of Habitat"; fi
$H env start web >/dev/null
[ "$(inside cat /workspace/web/file)" = w ] || fail "workspace lost after stop and start"
$H session list web | grep -q 'No sessions' || fail "sessions outlived their container: $($H session list web)"

step "an image with its own entrypoint still runs the helper"
printf 'FROM habitat-base:dev\nENTRYPOINT ["/bin/sh", "-c", "echo custom entrypoint; exit 3"]\nCMD ["custom-command"]\n' \
  | docker build -q -t "$RUN-entry" - >/dev/null
$H env create entry --image "$RUN-entry" >/dev/null
expect_phase entry Running
[ "$($H env exec entry -- sh -c 'cat /proc/$PPID/comm')" = helper ] || fail "the helper is not running in an image with its own entrypoint"
[ "$(docker inspect -f '{{json .Config.Cmd}}' "$RUN-env-entry")" = '[]' ] || fail "the image's command is passed to the helper"
$H env delete entry --yes >/dev/null

step "create from a manifest file"
m=$(mktemp)
printf 'name: from-file\ndescription: From a file\nagents:\n  - type: claude-code\nresources:\n  memory: 256m\n' > "$m"
$H env create -f "$m" >/dev/null
expect_phase from-file Running
$H env show from-file | grep -q 'From a file' || fail "description not shown"

step "Claude Code is started at the chosen version, from a read-only mount"
# A stand-in for the program: it records how it was started and stays. The
# real one is never run here, and nothing is downloaded.
$H agent list | grep -q 'No version' || fail "a version is listed before any was installed"
expect_fail "habitat agent install" $H session start web --claude --detach
expect_fail "not a Claude Code version" $H agent install ../../etc
case $(docker exec "$RUN" uname -m) in aarch64|arm64) plat=linux-arm64;; *) plat=linux-x64;; esac
# record <version>: write the record a verified download leaves.
record() {
  docker exec "$RUN" sh -c "cd /data/agents/claude-code/$1 && chmod 555 claude \
    && printf '{\"version\":\"$1\",\"platform\":\"$plat\",\"checksum\":\"x\",\"size\":%s,\"installedAt\":\"2026-01-01T00:00:00Z\"}' \$(wc -c < claude) > release.json"
}
for v in 9.9.1 9.9.2; do
  docker exec -i "$RUN" sh -c "mkdir -p /data/agents/claude-code/$v && cat > /data/agents/claude-code/$v/claude" <<EOF2
#!/bin/sh
# The login commands, as far as Habitat uses them. The "login" is a file of
# this stand-in's own making.
login="\$CLAUDE_CONFIG_DIR/stand-in-login"
case "\$1 \$2" in
"auth status")
  if [ -f "\$login" ]; then
    echo '{"loggedIn": true, "authMethod": "claude.ai", "email": "someone@example.com", "subscriptionType": "max", "loginExpiresAt": "2099-01-01T00:00:00.000Z"}'
    exit 0
  fi
  echo '{"loggedIn": false, "authMethod": "none"}'; exit 1;;
"auth login")
  printf 'Open https://example.invalid/login and paste code here: '
  read -r code
  [ "\$code" = ok ] || { echo "wrong code"; exit 3; }
  echo yes > "\$login"; echo "Login successful"; exit 0;;
"auth logout") rm -f "\$login"; exit 0;;
esac
# The settings Habitat passes are kept apart, and its hooks are run as Claude
# Code runs them: one when it starts, one when a prompt is sent (which is
# when the file claude-prompt appears) and one when the turn ends (when the
# file goes away), which says a command runs on in the background when the
# file claude-bg is there.
args= conv= settings=
while [ \$# -gt 0 ]; do
  case "\$1" in
  --settings) settings=\$2; shift;;
  --session-id) conv=\$2; args="\$args \$1 \$2"; shift;;
  --resume) conv=\$2; args="\$args \$1 \$2"; shift;;
  *) args="\$args \$1";;
  esac
  shift
done
args=\${args# }
hook() {
  case "\$settings" in *'/opt/habitat/helper claude-code hook'*) ;; *) return;; esac
  printf '{"hook_event_name":"%s","session_id":"%s"%s}' "\$1" "\$conv" "\$2" | /opt/habitat/helper claude-code hook
}
printf '%s' "\$settings" > claude-settings
hook SessionStart
printf 'version=$v args=%s updates=%s\\n' "\$args" "\$DISABLE_UPDATES" > claude-ran
printf 'config=%s prefix=%s\\n' "\$CLAUDE_CONFIG_DIR" "\$CLAUDE_REMOTE_CONTROL_SESSION_NAME_PREFIX" > claude-env
was=
while sleep 0.2; do
  # And it can say that it has been idle for a long time.
  if [ -f claude-idle ]; then
    printf '{"state":"idle","conversation":"%s","at":"2020-01-01T00:00:00Z"}' "\$conv" > "\$HABITAT_SESSION_ACTIVITY"
    rm claude-idle
  fi
  if [ -f claude-prompt ]; then now=busy; else now=quiet; fi
  [ "\$now" != "\$was" ] || continue
  if [ \$now = busy ]; then
    hook UserPromptSubmit
  elif [ -n "\$was" ] && [ -f claude-bg ]; then
    hook Stop ',"background_tasks":[{"id":"b1","type":"shell","command":"npm test"}],"session_crons":[]'
  elif [ -n "\$was" ]; then
    hook Stop ',"background_tasks":[],"session_crons":[]'
  fi
  was=\$now
done
EOF2
  record $v
done
expect_fail "not installed" $H agent default 9.9.4
$H agent default 9.9.1 >/dev/null
$H agent list | grep -q '9\.9\.1 *yes' || fail "the default version is not marked: $($H agent list)"
ran() { # ran <environment>: what the stand-in recorded, once it has
  i=0
  until out=$($H env exec "$1" -- cat claude-ran 2>/dev/null); do
    i=$((i+1)); [ $i -lt 50 ] || fail "Claude Code did not start in $1"; sleep 0.1
  done
  echo "$out"
}
$H session start web --claude --name cc --detach -- --continue >/dev/null
[ "$(ran web)" = "version=9.9.1 args=--name web-cc --continue updates=1" ] || fail "started as: $(ran web)"
$H session list web | grep -q 'claude-code.*/opt/agents/claude-code/9.9.1/claude' || fail "the session is not listed as Claude Code"
if inside sh -c 'touch /opt/agents/claude-code/9.9.1/x || echo x >> /opt/agents/claude-code/9.9.1/claude' 2>/dev/null; then
  fail "the environment can change the program"
fi
m=$(mktemp)
printf 'name: tuned\nagents:\n  - type: claude-code\n    version: 9.9.2\n    permissionMode: plan\n    model: opus\n    args: ["--verbose"]\n' > "$m"
$H env create -f "$m" >/dev/null
rm -f "$m"
$H session start tuned --claude --name cc --detach >/dev/null
# A new conversation gets an ID from Habitat, and the list says which.
ran tuned | grep -Eq '^version=9\.9\.2 args=--permission-mode plan --model opus --name tuned-cc --session-id [0-9a-f-]{36} --verbose updates=1$' || fail "started as: $(ran tuned)"
conv=$(ran tuned | sed 's/.*--session-id \([0-9a-f-]*\).*/\1/')
$H session list tuned | grep -q "9\.9\.2  *idle  *$conv" || fail "the list does not show the version, the activity and the conversation: $($H session list tuned)"
# What Claude Code says through the hooks Habitat gave it is what the list says.
$H env exec tuned -- cat claude-settings | grep -q '"Notification":\[{"hooks":\[{"command":"/opt/habitat/helper claude-code hook"' || fail "the hooks were not passed: $($H env exec tuned -- cat claude-settings)"
activity() { # activity <environment> <state> [session]: wait for the session, cc by default, to say so
  i=0
  until $H session list "$1" | grep -q " ${3:-cc}  *claude-code .*  $2  "; do
    i=$((i+1)); [ $i -lt 50 ] || fail "$1 is not $2: $($H session list "$1")"; sleep 0.1
  done
}
$H env exec tuned -- touch claude-prompt
activity tuned busy
$H env exec tuned -- rm claude-prompt
activity tuned finished
expect_fail "default version" $H agent remove 9.9.1
$H session stop tuned cc >/dev/null
$H session stop web cc >/dev/null
$H agent remove 9.9.2 >/dev/null
if docker exec "$RUN" test -e /data/agents/claude-code/9.9.2; then fail "remove left the version"; fi

step "a version is kept while it runs, however it was started"
# A real program this time, so that it is what the process runs: the helper,
# which stays when asked to serve. It is started by a command session, not as
# Claude Code.
docker exec "$RUN" sh -c 'mkdir -p /data/agents/claude-code/9.9.3 && cp "${HABITAT_HELPER:-/usr/local/lib/habitat/helper}" /data/agents/claude-code/9.9.3/claude'
record 9.9.3
$H session start web --name byhand --detach -- sh -c '/opt/agents/claude-code/9.9.3/claude serve --socket /tmp/stand-in.sock' >/dev/null
i=0; until inside test -S /tmp/stand-in.sock; do i=$((i+1)); [ $i -lt 50 ] || fail "the stand-in did not start"; sleep 0.1; done
expect_fail "is running in an environment" $H agent remove 9.9.3
$H session stop web byhand >/dev/null
$H agent remove 9.9.3 >/dev/null

step "a session moves to a new default version once it is idle, and the replaced version goes"
docker exec "$RUN" sh -c 'mkdir -p /data/agents/claude-code/9.9.5 && sed "s/version=9\.9\.1/version=9.9.5/" /data/agents/claude-code/9.9.1/claude > /data/agents/claude-code/9.9.5/claude'
record 9.9.5
$H env exec web -- rm -f claude-ran
$H session start web --claude --name up --detach >/dev/null
ran web | grep -Eq '^version=9\.9\.1 args=--name web-up --session-id [0-9a-f-]{36} updates=1$' || fail "started as: $(ran web)"
conv=$(ran web | sed 's/.*--session-id \([0-9a-f-]*\).*/\1/')
# It has only just started: nobody is at it, but it has not been idle for long.
$H agent default 9.9.5 >/dev/null
sleep 1
$H session list web | grep -q " up .*9\.9\.1  *idle  *$conv" || fail "a session that only just started was moved: $($H session list web)"
docker exec "$RUN" test -e /data/agents/claude-code/9.9.1 || fail "a version was removed while a session runs it"
# Once it says it has been idle for long, the next look moves it: the same
# name, the same conversation, the new version.
$H env exec web -- rm claude-ran
$H env exec web -- touch claude-idle
i=0; until ! $H env exec web -- test -e claude-idle; do i=$((i+1)); [ $i -lt 50 ] || fail "the stand-in did not say it is idle"; sleep 0.1; done
$H agent default 9.9.5 >/dev/null # look now, not in half a minute
[ "$(ran web)" = "version=9.9.5 args=--name web-up --resume $conv updates=1" ] || fail "started again as: $(ran web)"
$H session list web | grep -q " up .*9\.9\.5  *idle  *$conv" || fail "the moved session is not listed: $($H session list web)"
i=0; until ! docker exec "$RUN" test -e /data/agents/claude-code/9.9.1; do i=$((i+1)); [ $i -lt 50 ] || fail "the replaced version stayed"; sleep 0.1; done
# A turn that left a command running in the background is not one to
# restart after, and the list says why it waits. By hand it is moved anyway.
docker exec "$RUN" sh -c 'mkdir -p /data/agents/claude-code/9.9.6 && sed "s/version=9\.9\.5/version=9.9.6/" /data/agents/claude-code/9.9.5/claude > /data/agents/claude-code/9.9.6/claude'
record 9.9.6
$H agent default 9.9.6 >/dev/null
$H env exec web -- touch claude-bg claude-prompt
activity web busy up
$H env exec web -- rm claude-prompt
activity web waiting up
$H session list web | grep -q "^Session [0-9]* in web moves to Claude Code 9\.9\.6 once it is idle; for now its last turn left work in the background (1 running, 0 scheduled)\. To move it now: habitat session upgrade web [0-9]*$" || fail "the list does not say why it waits: $($H session list web)"
$H env exec web -- rm claude-ran claude-bg
$H session upgrade web up | grep -q "now runs Claude Code 9\.9\.6, in conversation $conv\." || fail "not moved by hand"
[ "$(ran web)" = "version=9.9.6 args=--name web-up --resume $conv updates=1" ] || fail "started again as: $(ran web)"
expect_fail "already runs Claude Code 9.9.6" $H session upgrade web up
# And the version it left goes as well.
i=0; until ! docker exec "$RUN" test -e /data/agents/claude-code/9.9.5; do i=$((i+1)); [ $i -lt 50 ] || fail "the replaced version stayed"; sleep 0.1; done
$H session stop web up >/dev/null

step "one login serves every environment, and Habitat only starts it"
utilities() { docker ps -aq --filter "label=io.habitat.instance=$RUN" --filter label=io.habitat.role=utility; }
gone() { # the container a login command ran in is removed, and its directory
  i=0
  until [ -z "$(utilities)" ] && docker exec "$RUN" sh -c 'test -z "$(ls /data/utility)"'; do
    i=$((i+1)); [ $i -lt 50 ] || fail "a utility container stayed after $1"; sleep 0.1
  done
}
cfg=/opt/agent-state/claude-code
expect_fail "not signed in" $H agent status
gone "status"
# Left half way, nothing stays and nobody is signed in.
expect_fail "cancelled" $H agent login </dev/null
gone "a cancelled login"
if (echo wrong; sleep 2) | $H agent login >/dev/null 2>&1; then fail "a login that failed was reported as done"; fi
expect_fail "not signed in" $H agent status
# The user's terminal reaches Claude Code's own login command.
out=$( (echo ok; sleep 2) | $H agent login 2>&1) || fail "login failed: $out"
case "$out" in *"paste code here"*"Login successful"*) ;; *) fail "the login did not show: $out";; esac
gone "login"
out=$($H agent status) || fail "status after login: $out"
case "$out" in *"signed in with claude.ai (max)"*2099-01-01*) ;; *) fail "status: $out";; esac
case "$out" in *example.com*) fail "status passes on whose account it is: $out";; esac
# The utility container had no environment's files; both environments have
# the login, and each has its own folder for what Claude Code names by
# process ID.
for e in web from-file; do
  $H env exec $e -- test -f $cfg/stand-in-login || fail "$e does not see the login"
done
$H env exec web -- sh -c "echo web > $cfg/sessions/123.json"
if $H env exec from-file -- test -e $cfg/sessions/123.json 2>/dev/null; then fail "the sessions folder is shared"; fi
# Remote Control is on for every session, by Claude Code's own setting.
$H env exec web -- cat $cfg/settings.json | grep -q '"remoteControlAtStartup": true' || fail "Remote Control is not on"
$H env exec web -- cat $cfg/settings.json | grep -q '"tui": "fullscreen"' || fail "the fullscreen renderer is not chosen"
# A session is given the shared directory and a name that starts with its
# environment's, and its workspace is trusted before it starts.
for e in web from-file; do
  $H env exec $e -- rm -f claude-env
  $H session start $e --claude --name login-check --detach >/dev/null
  i=0; until got=$($H env exec $e -- cat claude-env 2>/dev/null); do i=$((i+1)); [ $i -lt 50 ] || fail "Claude Code did not start in $e"; sleep 0.1; done
  [ "$got" = "config=$cfg prefix=$e" ] || fail "$e started with: $got"
  $H env exec web -- cat $cfg/.claude.json | grep -q "\"/workspace/$e\":{\"hasTrustDialogAccepted\":true}" || fail "the workspace of $e is not trusted"
  $H session stop $e login-check >/dev/null
done
if inside test -e /home/dev/.claude; then fail "Claude Code's files are in HOME, not in the shared directory"; fi
$H agent logout >/dev/null
expect_fail "not signed in" $H agent status
gone "logout"

step "an incomplete installation is refused, not run"
docker exec "$RUN" chmod 444 /data/agents/claude-code/9.9.6/claude
expect_fail "may not read and run" $H session start web --claude --detach
docker exec "$RUN" rm /data/agents/claude-code/9.9.6/claude
expect_fail "Repair it with: habitat agent install 9.9.6" $H session start web --claude --detach
expect_fail "not installed" $H session start tuned --claude --detach
$H env delete tuned --yes >/dev/null

step "a folder of this computer is in an environment only when it was shared with it"
binds() { docker inspect -f '{{range .Mounts}}{{if eq .Type "bind"}}{{.Source}}>{{.Destination}} {{end}}{{end}}' "$1"; }
[ -z "$(binds "$ENV")" ] || fail "a host folder is mounted that nobody shared: $(binds "$ENV")"
mkdir -p "$SHARE/notes" "$SHARE/project" "$SHARE/gone"
# The environment's user is not this one on every host.
chmod 777 "$SHARE/project"
echo from-host > "$SHARE/notes/a.txt"
echo code > "$SHARE/project/main.txt"
before=$(docker inspect -f '{{.Id}}' "$ENV")
# Given the way a person would: a path relative to where they are.
out=$(cd "$SHARE" && "$OLDPWD/bin/habitat" share add web notes)
case "$out" in *"/workspace/notes (read-only)"*"habitat env rebuild web"*) ;; *) fail "share add said: $out";; esac
[ "$(docker inspect -f '{{.Id}}' "$ENV")" = "$before" ] || fail "adding a share replaced the container"
if inside test -e /workspace/notes; then fail "a share appeared in a running container"; fi
case "$($H share list web)" in *"not yet"*) ;; *) fail "the share is not listed as waiting";; esac
$H env rebuild web >/dev/null
[ "$(inside cat /workspace/notes/a.txt)" = from-host ] || fail "the shared folder is not in the environment"
if inside sh -c 'echo x > /workspace/notes/b.txt' 2>/dev/null; then fail "a read-only share was written to"; fi
[ ! -e "$SHARE/notes/b.txt" ] || fail "a read-only share was written to"
if docker exec "$OTHER" test -e /workspace/notes; then fail "other sees a folder shared with web"; fi
[ -z "$(binds "$OTHER")" ] || fail "other has a host folder mounted"
case "$($H share list web)" in *"not yet"*) fail "the share is still listed as waiting";; esac

step "a folder of this computer can be the workspace, and both sides see changes at once"
$H share add web "$SHARE/project" --workspace >/dev/null
expect_fail "already uses" $H share add web "$SHARE/notes" --workspace
$H env rebuild web >/dev/null
[ "$(inside cat /workspace/web/main.txt)" = code ] || fail "the host folder is not the workspace"
inside sh -c 'echo agent > /workspace/web/out.txt' || fail "the workspace cannot be written to"
[ "$(cat "$SHARE/project/out.txt")" = agent ] || fail "what the environment wrote is not on this computer"
echo live > "$SHARE/project/live.txt"
[ "$(inside cat /workspace/web/live.txt)" = live ] || fail "what this computer wrote is not in the environment"
[ "$($H env exec web -- pwd)" = /workspace/web ] || fail "commands do not start in the shared workspace"
case "$($H share list web)" in *"/workspace/web (workspace)"*read-write*) ;; *) fail "share list: $($H share list web)";; esac

step "shares that cannot be are refused, and one whose folder is gone is explained"
expect_fail "does not exist" $H share add web "$SHARE/missing"
# Docker on another computer would mount that computer's folder of this name.
expect_fail "not on this computer" env DOCKER_HOST=ssh://nobody@habitat-test.invalid ./bin/habitat share add web "$SHARE/notes"
expect_fail "is a file" $H share add web "$SHARE/notes/a.txt"
expect_fail "home directory" $H share add web "$SHARE/notes" /home/dev/notes
expect_fail "would cover" $H share add web "$SHARE/notes" /opt
expect_fail "already shared" $H share add web "$SHARE/project" /workspace/notes
expect_fail "controls Docker" $H share add web / 2>/dev/null
expect_fail "no environment named" $H share add nope "$SHARE/notes"
expect_fail "no share at" $H share remove web /nowhere
$H share add other "$SHARE/gone" >/dev/null
rmdir "$SHARE/gone"
expect_fail "habitat share list other" $H env rebuild other
expect_phase other Failed
$H share remove other /workspace/gone >/dev/null
$H env start other >/dev/null
expect_phase other Running

step "a removed share leaves with the next container, and the folder stays as it is"
case "$($H share remove web --workspace)" in *"habitat env rebuild web"*) ;; *) fail "removing a mounted share did not say it is still mounted";; esac
case "$($H share list web)" in *"1 removed share"*) ;; *) fail "share list does not mention the removed share that is still mounted";; esac
$H env rebuild web >/dev/null
[ "$(inside cat /workspace/web/file)" = w ] || fail "the environment's own workspace did not come back"
[ "$(cat "$SHARE/project/out.txt")" = agent ] || fail "removing a share changed the folder"
[ "$(binds "$ENV" | wc -w | tr -d ' ')" = 1 ] || fail "mounts after the removal: $(binds "$ENV")"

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

step "a command that is not understood changes nothing"
expect_fail "takes no arguments" $H down now
docker inspect "$RUN" >/dev/null 2>&1 || fail "down with a wrong argument removed Habitat"
expect_fail "--recreate" $H up --force

step "delete removes the container and the data, and only that environment's"
id=$($H env show web | awk '/^ID:/ {print $2}')
$H env delete web --yes >/dev/null
if docker inspect "$ENV" >/dev/null 2>&1; then fail "delete left the container"; fi
if docker exec "$RUN" test -e "/data/environments/$id"; then fail "delete left the data"; fi
expect_fail "no environment named" $H env show web
# It still had the notes folder shared.
[ "$(cat "$SHARE/notes/a.txt")" = from-host ] || fail "deleting an environment touched a folder shared with it"
docker exec "$OTHER" true || fail "deleting web affected other"
$H env list

echo "integration test passed"
