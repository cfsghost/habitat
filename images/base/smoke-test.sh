#!/bin/sh
# Checks that the base image's tools actually run. Used during the image build
# and runnable in a container: sh /usr/local/share/habitat/smoke-test.sh
# It needs no network.
#
# Every check is its own statement or goes through fail(). `set -e` ignores a
# failure on the left of `&&`, after `!`, and inside `$(...)` used as an
# argument, so none of those forms are used to decide a result.
set -eu

fail() { echo "smoke test FAILED: $*" >&2; exit 1; }

t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT

# The standard user, its HOME, and the directories it must be able to write.
user=$(id -un)
if [ "$user" != dev ]; then fail "running as '$user', not the standard user"; fi
if [ "${HOME:-}" != /home/dev ]; then fail "HOME is '${HOME:-}', expected /home/dev"; fi
for d in /home/dev /workspace /opt/tools; do
  if [ ! -d "$d" ]; then fail "$d is missing"; fi
  if [ ! -w "$d" ]; then fail "$d is not writable"; fi
done
if [ -w /usr ]; then fail "/usr is writable by the standard user"; fi
if command -v sudo >/dev/null 2>&1; then fail "sudo is present"; fi

# Node.js: start it, load native parts (crypto, zlib, ICU), and run npm and npx.
node -e 'require("crypto").createHash("sha256").update("x").digest("hex");
         require("zlib").gzipSync("x");
         new Intl.DateTimeFormat("zh-TW").format(new Date());
         console.log("node", process.version, process.arch)'
printf 'npm '
npm --version
npx --version >/dev/null
if [ -e /usr/local/bin/corepack ]; then corepack --version >/dev/null; fi

# Python: the modules that need C libraries, and a virtual environment with pip.
python3 -c 'import ssl, sqlite3, zlib, bz2, lzma, ctypes, platform; print("python", platform.python_version(), platform.machine())'
python3 -m venv "$t/venv"
"$t/venv/bin/pip" --version >/dev/null

uv --version
uvx --version >/dev/null

# git and TLS certificates.
git init -q "$t/repo"
git -C "$t/repo" -c user.name=t -c user.email=t@example.invalid commit -q --allow-empty -m test
if [ ! -s /etc/ssl/certs/ca-certificates.crt ]; then fail "CA certificates are missing"; fi
for c in bash curl wget ssh jq rg unzip zip xz less; do
  if ! command -v "$c" >/dev/null 2>&1; then fail "missing command: $c"; fi
done

echo "base image smoke test passed"
