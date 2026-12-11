# Phase 0 Results

Experiment numbers refer to `docs/implementation-plan.md`. Test image: `poc/Dockerfile`. Test volume: `habitat-poc-data`.

## Summary

| # | Experiment | Result | Tested on |
|---|---|---|---|
| R1 | Claude Code executable from a read-only mount | **Pass** (arm64) | OrbStack, macOS arm64 |
| R2 | Volume subpath mounts | **Pass**, with one finding | OrbStack |
| R3 | Unix socket across containers through the volume | **Pass** | OrbStack |
| R4 | Host folder sharing and ownership | **Pass** on macOS | OrbStack |
| R5 | Terminal survives the controlling container | **Pass** | OrbStack |
| R6 | Two Claude Code versions on one shared directory | Not run | |
| T1 | Terms for several instances on one subscription | Read. Not addressed either way | |
| A1 | Login in a container without a browser | **Pass** | OrbStack |
| A2 | Three containers sharing one login | **Pass** (one hour). `sessions/` files can collide, see below | OrbStack |
| A3 | Remote Control from containers | **Pass** | OrbStack |
| A5 | Separation by workspace path | **Pass** for history and trust | OrbStack |
| A7 | Editing `.claude.json` from outside | **Pass** | OrbStack |
| A8 | Login expiry | First reading taken | |
| A9 | First-run prompts | Recorded | |
| A4 | Starting sessions from the phone | **Pass** | OrbStack |
| A6 | Moving history after a rename | **Pass** (listing and showing; sending a new message not yet tried) | OrbStack |

Still to do on other setups: R1 on amd64, and R2–R5 on Docker Engine (Linux), Docker Desktop, and Colima.

## Details

### R1 — `r1-executable.sh`

- Download source, as used by the official install script: `https://downloads.claude.ai/claude-code-releases/latest` gives the version, `/<version>/manifest.json` gives a SHA-256 checksum per platform, and `/<version>/linux-arm64/claude` is the executable (also `linux-x64`, and `-musl` variants).
- Version 2.1.341 is a single file of about 320 MB. The checksum matched.
- Run from a read-only mount at `/opt/habitat/agents/claude-code/claude` as UID 1000: `--version` and `auth status` work. Nothing was written next to the executable or into HOME. It created `.claude.json` and `backups/` in `CLAUDE_CONFIG_DIR`.
- `auth status` with no login prints `loggedIn: false` and exits with 1.
- Not yet shown: that a long interactive session never tries to update. To watch for during A2.

### R2 — `r2-subpath.sh`

- Two containers each mounted their own `workspace` and `home` subpaths. Neither could see the other's files or the rest of the volume. A container with the whole volume saw both.
- A subpath that does not exist is an error at container start. Habitat must create directories before starting a container.
- A subpath starting with `..` or resolving outside the volume is rejected by Docker.
- **Finding**: Docker follows a symbolic link that stays inside the volume. A link `environments/a/workspace/sub -> ../../../credentials` used as a subpath mounted the credentials directory. Habitat must only mount directories it created and that agents cannot replace, and never a subpath below an agent-writable directory. Added to design 5.6.
- A new `home` subpath is filled with the image's `/home/dev` content on first mount (Docker's usual behavior for empty volumes).

### R3 — `r3-socket.sh`

A non-root process in one container listened on a socket in its `run/` subpath. A root process in another container with the whole volume connected to it, and a second one connected after the first exited.

### R4 — `r4-share.sh`

- macOS with OrbStack: the container user (UID 1000) could read and write the shared folder. Files created in the container belong to the host user (UID 501) on the host. No UID matching is needed on macOS.
- A read-only share rejects writes. A missing host path is an error at container start.
- Linux is not tested. There, ownership is not translated, so the container UID must match the host user.

### R5 — `r5-terminal.sh`, `r5-holder.py`

A small stand-in for the helper held a pseudo-terminal and replayed recent output to each client. The first controlling container attached and was removed. A new one attached three seconds later and received the output from the beginning, from the same process. The approach in design 9.2 works. The real helper needs a proper screen model instead of a raw replay buffer, so that full-screen programs redraw correctly.

### T1

Read `code.claude.com/docs/en/legal-and-compliance` and `/remote-control` on 2026-12-11.

- Nothing states a limit on concurrent Claude Code sessions, or on using one login from several machines or containers. The closest sentence: "Advertised usage limits for Pro, Max, and Ultra plans assume ordinary, individual usage of Claude Code and the Agent SDK."
- OAuth login "is designed to support ordinary use of Claude Code and other native Anthropic applications." Developers "may not collect, store, or intermediate Claude.ai credentials or session tokens — sign-in to a Claude account must complete through Anthropic's own flow." This matches the constraints already in design 6.1.
- Remote Control: API keys are not supported. `remoteControlAtStartup` is a user-level setting (project settings ignore it). Server mode has `--capacity`, default 32 sessions. An ordinary session supports one remote session at a time.

### A1, A2, A3, A5, A8, A9 — `a-env.sh`, `a-check.sh` (2026-12-11, Claude Code 2.1.341, Max plan)

- **A1**: login inside a container worked by opening the URL in a host browser and pasting the code back. `auth status` then reports `authMethod: claude.ai`.
- **A2**: three containers (`a`, `b`, `c`) ran sessions at the same time on the one shared directory. None asked for login again. No errors, no forced logout, and no update attempt so far. `.claude.json` and `settings.json` still parse. The one-hour observation is still running.
- **A3**: with `remoteControlAtStartup: true` in the shared `settings.json`, all three sessions appeared in the Claude app (reported by the owner). The session from container `b` was shown as `b-shimmying-kurzweil`: the container's hostname followed by generated words. The test set the hostname to the Environment name, so the name starts with it. Whether the prefix really is the hostname has one observation behind it and is not confirmed.
- **A5**: the shared directory has separate history folders `projects/-workspace-a`, `-workspace-b`, `-workspace-c`, and separate trust entries per path.
- **A8**: logged in on 2026-12-11, `loginExpiresAt` is 2027-01-08T22:47Z, about 28 days later. To read again after a few days to see whether use extends it.
- **A9**: the first run showed the expected first-run prompts and login. Later Environments showed only the folder trust prompt (reported by the owner). So pre-trust (A7) is the only thing needed for a prompt-free start.

### A7 — `a7-outside-edit.sh`

While the three sessions were open, a trust entry for `/workspace/d` was added to `.claude.json` from another container (write to a temporary file, then rename). The file still parsed and the entry was present minutes later. To recheck after the sessions have been used more, since a running Claude Code could write back an older copy.

### A4 — `./a-env.sh c remote-control`

- With `claude remote-control` running in container `c`, new sessions started from the phone ran in that container: `pwd` gave `/workspace/c` and `hostname` gave `c` (reported by the owner).
- Seen from outside: each phone-started session is a child process of the server, `claude --print --sdk-url https://api.anthropic.com/v1/code/sessions/<id> --session-id <id>`. Two were running. The server passes no launch settings of ours, so these sessions use whatever the user settings give them.
- Their history goes into `projects/-workspace-c` like any other session. Habitat can see them only as processes in the container (through the helper) and as history files. This matches design 9.1.

### Follow-up checks after one hour

- A2: sessions `a` and `b` had been up for an hour with no error. The state files still parse.
- A7: the `/workspace/d` trust entry added from outside was still present after an hour of use by three sessions.
- **Risk noted**: the shared directory has a `sessions/` folder whose files are named by process ID (`13.json`, `25.json`, each with a `.key` file). Every container has its own process numbering, so two Environments can produce the same file name. No failure was seen, and what these files are for is not known. To examine before Phase 1a.7: what happens when two containers run a session with the same process ID.

### A6 — `a6-rename.sh`

Environment `a` was renamed to `a2` while stopped: its directories, its history folder (`projects/-workspace-a` to `-workspace-a2`), and its trust entry in `.claude.json` were moved. The history file still records the old path `/workspace/a` inside every entry and was not rewritten. In a new session at `/workspace/a2`, `/resume` listed the old conversation and showed its content, and no trust prompt appeared (reported by the owner). Moving the folder is enough. Not yet tried: sending a new message in the resumed conversation.

### `sessions/` files (follow-up to the risk above)

- The files belong to sessions started by the Remote Control server. Ordinary interactive sessions did not create any.
- Each file records `pid`, `pidDomain` (the container's process namespace, different per container), `procStart`, `cwd`, and status. So Claude Code knows that process IDs repeat across containers, but the file name is the process ID alone.
- With servers in `b` and `c` at the same time, `b` got IDs 12 and 23 and `c` had 13 and 25. No name collided. Starting the server in `b` did not remove or change the files of `c`.
- **Forced collision** (`BURN=1 ./a-env.sh b remote-control`): `b` then started a session with ID 13 while `c` still had its own session 13 running. `13.json` and its `.key` file were replaced by the ones from `b`. The process in `c` kept running with no registration file. The owner reported that sessions on both sides answered normally, but a new session had also been started in `c`, so it is not certain that the answering session in `c` was the one that lost its file.
- **Decision**: do not depend on this being harmless. Mount a separate per-Environment directory over `sessions/` inside the shared directory. To confirm in Phase 1a.7 that this has no side effect.

## Owner Steps (A1–A9, R6)

Run these in your own terminal from `poc/`. Each needs a real terminal, so they cannot be run for you. Write what you see under each item, or tell Claude and it will be recorded.

1. **A1 login.** `./a-env.sh login`. Complete the first-run prompts and log in. Note every prompt that appears (this is A9) and whether login worked by pasting a code. Exit with `/exit`.
2. **A2 shared use.** Open three terminals: `./a-env.sh a`, `./a-env.sh b`, `./a-env.sh c`. Note which prompts appear again (login should not). Give each a small task at the same time. Leave them open for an hour and use them now and then. Note any error, logout, or update attempt.
3. **A3 Remote Control.** With those sessions open, look at claude.ai/code or the mobile app. Note whether all three appear, what name each shows, and whether you can send a message to each.
4. **A5 separation.** In `a`, run `/resume` after exiting and reopening. Only the conversations of `a` should be listed.
5. **A4 remote start.** Close session `c`, then `./a-env.sh c remote-control`. From the phone, start a new session. Note whether it runs in `/workspace/c` (ask it to run `pwd` and `hostname`).
6. **A7 outside edit.** Tell Claude when sessions are open and it will run this one.
7. **R6 versions.** `./r1-executable.sh <an older version>` then `VER=<that version> ./a-env.sh b` while `a` runs on the newest.
8. **A8 expiry.** `./a-check.sh` now and again after a few days. Compare `loginExpiresAt`.

`./a-check.sh` can be run at any time. It shows Claude Code's own status output (without email or organization), file names, and whether the state files still parse. It does not read credentials.

Clean up afterwards: `docker volume rm habitat-poc-data` (this removes the login made for these tests).
