# Habitat — Implementation Plan

Status: draft (2026-12-11). This plan follows `design.md` (revision 4). Section numbers below refer to that document.

## Guiding Rules

- **Riskiest first.** The design depends on Claude Code behavior that has not been tested. Nothing is built on an assumption before Phase 0 has tested it.
- **Each milestone ends in something usable.** A milestone is done when the user can do the thing listed under "Done when", on both Linux and macOS.
- **Smallest first version.** Phase 1a is the minimum that is useful every day. Everything else waits until it works.
- Sizes are relative: S is a few days of work, M is about one to two weeks, L is several weeks. They are estimates for ordering, not commitments.

## Overview

| Phase | Goal | Size | Depends on |
|---|---|---|---|
| 0 | Prove the risky assumptions with throwaway scripts | M | Nothing |
| 1a | First usable version: Environments, sessions, shared login, Remote Control | L | 0 |
| 1b | Customizable Environments: images, shares, ports, Templates | L | 1a |
| 2 | Service credentials and login reporting | M | 1a |
| 3 | Snapshot, clone, export, import | M | 1b |
| 4 | Advanced runtime: declared services, health, network policy | L | 1b |
| 5 | Expansion: second agent, multi-host | As needed | 3 |

Phases 2 and 1b do not depend on each other and can be done in either order.

## Phase 0 — Feasibility

No Habitat code is written. Each experiment is a short shell script plus a written result, kept in `poc/`. Experiments marked "needs the owner" require a real login to the owner's Claude account.

### 0.1 Authentication and Remote Control (decides whether section 6 stands)

| # | Experiment | Pass means | If it fails |
|---|---|---|---|
| A1 | Log in with Claude Code in a container that has no browser, with `CLAUDE_CONFIG_DIR` on a volume. Needs the owner | Login completes by copying a URL and pasting a code | Find another documented login path. If none, section 6 must be redesigned |
| A2 | Mount that same directory into three containers and run a session in each at the same time, for at least an hour | All sessions work. Settings files are not corrupted. The login stays valid | Fall back to one login per Environment, or the long-lived token (6.3) without Remote Control |
| A3 | Turn on `remoteControlAtStartup` and open sessions from two containers | Both appear on claude.ai and the mobile app and can be driven from there. Record what name each shows | Remote Control must be started per session another way, or the requirement is dropped |
| A4 | Run `claude remote-control` (server mode) unattended in a container | A new session can be started from the phone and runs in that container. Record how it appears, whether it uses the Environment's launch settings, and whether it is visible to anything outside Claude Code | "Starting sessions remotely" (9.1) is removed from the design |
| A5 | Use different workspace paths (`/workspace/a`, `/workspace/b`) with the shared directory | History, trust, and default-scope MCP servers are separate per path | Add `CLAUDE_CODE_PROJECT_DIR_NAME`, or reconsider sharing the whole directory |
| A6 | Move a history folder to a new path name and resume | The conversation resumes | Renaming an Environment loses resumable history. Document it as a limitation |
| A7 | Edit `.claude.json` from outside (pre-trust a path) while sessions are running | The change is kept and nothing is lost | Do pre-trust only before the first session of an Environment starts, or through Claude Code itself |
| A8 | Read `loginExpiresAt` over several days, and observe a real expiry if practical | The meaning of the date and the behavior at expiry are known | Record as unknown. The design already assumes a manual re-login |
| A9 | List which first-run prompts appear in a new container and which can be pre-completed | A new Environment starts a session with no prompts | The remaining prompts are answered once by the user and documented |

A1, A2, and A3 are the gate. If any of them fails, stop and revisit section 6 before any other work.

### 0.2 Runtime and storage (decides whether sections 5.5, 8, and 9 stand)

| # | Experiment | Pass means | If it fails |
|---|---|---|---|
| R1 | Run the Claude Code Linux executable from a read-only mount at an arbitrary path with `DISABLE_UPDATES` | It runs normally on amd64 and arm64 | Install Claude Code into the base image instead of mounting it |
| R2 | Mount subpaths of one volume into containers on Docker Engine (Linux), Docker Desktop, OrbStack, and Colima | Works on all four | Use one volume per Environment directory instead of subpaths |
| R3 | Put a Unix socket in a volume and talk across two containers | Works on all four setups | The helper connects to Habitat over the Docker network instead |
| R4 | Share a host folder read-write on macOS and Linux and check file ownership | Files are usable from both sides with the configured UID | Document the UID requirement, or adjust how the UID is chosen |
| R5 | Keep a terminal session alive in a container while the controlling container restarts, then reattach | The screen is intact after reattaching | Choose a different way to hold terminals (for example an existing multiplexer) |
| R6 | Run two Claude Code versions against the same shared directory | Both work | Disallow version pinning per Environment |

### 0.3 Terms

- T1: Read Anthropic's current terms for running several Claude Code instances on one personal subscription. This is reading, not testing. The result is recorded in section 15 of the design.

**Done when**: every experiment has a written result, the design's "To Verify" list is replaced by results, and any failed assumption has been discussed and the design updated.

## Phase 1a — First Usable Version

Scope: only the Habitat base image, no image building, no shares, no ports, no Templates.

| # | Milestone | Contents | Done when |
|---|---|---|---|
| 1a.1 | Skeleton | Go module layout, Habitat container image, host CLI that starts the Habitat container and forwards commands, HTTP API over a Unix socket, SQLite with a schema version, data volume layout and version | `habitat version` on the host answers from inside the container on Linux and macOS |
| 1a.2 | Base image | The Habitat base image with the standard user, git, a shell, and common runtimes needed by MCP servers | The image builds for amd64 and arm64, and its tools run on both (`make base-multiarch`) |
| 1a.3 | Environments | Manifest parsing (name, image, agents, resources), create, start, stop, delete, list, and the lifecycle states in section 9. Per-Environment directories mounted by subpath | An Environment can be created and started, and its workspace and HOME survive a rebuild |
| 1a.4 | Helper | The in-Environment helper as the container's main process, per-Environment socket, versioned protocol, user and UID setup | Habitat can ask the helper to run a command and get its output |
| 1a.5 | Sessions | Start a shell or Claude Code session, hold its terminal, list, attach, detach, reattach. Terminal stream over WebSocket through the CLI | A session keeps running after the terminal is closed and after the Habitat container restarts, and can be reattached |
| 1a.6 | Claude Code | Download and verify the executable per version, mount it read-only, default version, launch settings (permission mode, model, arguments) | `habitat` starts Claude Code in an Environment at the chosen version |
| 1a.7 | Shared login | Shared configuration directory with a per-Environment directory mounted over its `sessions/` folder, per-Environment workspace path, utility container for login and status, pre-trust, Remote Control on by default | After one login, sessions in two Environments both work and both appear in the Claude mobile app. Recorded for at least three Environments with different names: whether the name shown in the app starts with the Environment name. If it does not, another way to tell Environments apart there is needed |
| 1a.8 | Hardening | Host restart behavior, safe file handling for agent-writable directories, non-root and capability settings, error reporting (`LastError`), basic logs | Environments return after a host reboot. The safety rules in 5.6 and 11.2 have tests |

**Done when**: the owner uses Habitat daily for at least two projects for a week, on the base image, including from the phone.

## Phase 1b — Customizable Environments

| # | Milestone | Contents | Done when |
|---|---|---|---|
| 1b.1 | Environment images | Toolchain in the manifest (package list and setup script), automatic build on change, reuse, cleanup, base image update policy | Adding a package to the manifest and restarting gives an Environment with that package |
| 1b.2 | Tools volume | `tools/` mounted and on `PATH`, with common package managers pointed at it | A tool installed by the agent survives a rebuild |
| 1b.3 | Host folder sharing | Shares stored in SQLite, read-only by default, workspace as a share | A project folder on the host is edited by the agent and by a host editor |
| 1b.4 | Ports | Declared ports, assigned host ports bound to `127.0.0.1` | A development server in an Environment opens in the host browser |
| 1b.5 | Templates | Manifest plus initial workspace content, create from Template | A new Environment is created from a Template in one command |
| 1b.6 | Remote start | Optional Remote Control server per Environment, kept running by the helper (only if A4 passed) | A new session is started from the phone in a chosen Environment |
| 1b.7 | Resource limits | CPU and memory limits from the manifest | Limits are visible on the container |

## Phase 2 — Credentials and Reporting

| # | Milestone | Contents | Done when |
|---|---|---|---|
| 2.1 | Credential Store | Encrypted store, Key Provider interface with the in-volume key, namespaces | A secret can be stored and is not readable in plain text in the volume |
| 2.2 | Environment secrets | Manifest references, delivery to sessions at start through the helper | A session sees a declared secret as an environment variable and the container configuration does not contain it |
| 2.3 | Login reporting | Expiry date and validity through the API and status output, on-demand check | `habitat` reports when the login expires and whether it currently works |
| 2.4 | Long-lived token (optional) | The alternative in 6.3 | Built only if unattended runs are being interrupted by login expiry in practice |

## Phase 3 — Portability

| # | Milestone | Contents | Done when |
|---|---|---|---|
| 3.1 | Snapshot and restore | Snapshot of workspace, volumes, and the Environment's conversation history | An Environment is restored to an earlier snapshot |
| 3.2 | Clone | New name, copied data, moved history | A clone runs next to the original |
| 3.3 | Export and import | Package format, streaming through the CLI, architecture record and warning, secret exclusion list, rename on import | An Environment exported on a Mac is imported and runs on a Linux host, and its conversations resume |

## Phase 4 — Advanced Runtime

Declared service containers (7.6), health monitoring and process recovery, execution audit, network filtering by destination domain, resource monitoring, and remote access to Habitat itself. Each is planned in detail when it is started, because priorities will depend on real use.

## Phase 5 — Expansion

A second agent (the Agent Adapter interface is extracted at that point), multi-host support, and remote storage. Planned when needed.

## Code Layout

```text
cmd/
  habitat/        host CLI (thin: starts the container, forwards commands, streams)
  habitatd/       the service that runs in the Habitat container
  helper/         the in-Environment helper
internal/
  api/            HTTP API and terminal streaming
  environment/    Environment Manager, manifest, lifecycle
  runtime/        Runtime Manager and the Docker implementation
  session/        session handling and the helper protocol
  claudecode/     all Claude Code specific knowledge
  identity/       login flow and reporting
  credstore/      Credential Store and Key Provider
  snapshot/       snapshot, clone, export, import
  store/          SQLite and data volume versioning
images/
  habitat/        the Habitat container image
  base/           the Habitat base image for Environments
poc/              Phase 0 scripts and results
docs/
```

## Testing

- **Unit tests** for manifest parsing, lifecycle transitions, path safety, and the helper protocol.
- **Integration tests** that need a real Docker: create, start, session, rebuild, restart. Run on Linux in CI and by hand on macOS before each milestone is closed.
- **Claude Code is not called in automated tests.** Tests that need an agent process use a stand-in program. Behavior that depends on the real Claude Code and a real login is checked by hand with a written checklist, because automated use of a personal login is outside what the design allows itself.

## Open Points in This Plan

- The order of Phase 2 and Phase 1b is the owner's choice. The default above puts 1b first.
- Milestone 1b.6 and the form of 1a.7 depend on Phase 0 results.
