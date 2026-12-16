# Habitat — Coding Agent Runtime Manager

> Isolated Environments. Unified Identity. Portable Workspaces.

Status: architecture design draft (revision 4, 2026-12-10). Items listed under "To verify" have not been tested yet. This document does not cover the Habitat CLI or command design.

## 1. Background and Purpose

Habitat is a container-based runtime and environment management platform for coding agents. It lets a user run multiple isolated coding agent environments on a single VM or host, and manage AI account authentication in one place.

Installing Claude Code directly on a single host tends to mix up project settings, environment variables, and credentials for services such as GitHub, GCP, AWS, and Cloudflare. It also adds the cost of repeated logins, environment backups, and migrations.

Habitat does not do model inference, code generation, or task planning. It provides the execution infrastructure that a coding agent needs.

## 2. Goals and Scope

### Goals

- **Environment isolation**: each Environment has its own container, workspace, HOME, environment variables, Git configuration, SSH keys, cloud credentials, project-level agent settings, and session history. The Claude login and user-level Claude Code settings are deliberately shared by all Environments (see 6.2).
- **Centralized AI authentication**: the user logs in to Claude once in Habitat, and every Environment can use it without another interactive login. The implementation must follow Anthropic's official mechanisms and terms.
- **Authentication lifecycle management**: know when the login expires or has become invalid, and report it when asked.
- **Environment portability**: backup, restore, clone, export, import, and cross-host migration, without moving the original user's private credentials.
- **Security and access control**: limit what an agent can reach on the host, in other Environments, and in sensitive data.

### Initial Scope

- **Claude Code only.** Other agents such as Codex, Gemini CLI, and OpenCode are out of scope for the initial implementation.
- The architecture keeps only three low-cost extension points (see 3.3). It does not build multi-agent or multi-provider abstractions ahead of time.
- Single host, single user.
- Runs on both Linux and macOS, including local development use. The only prerequisite is Docker.

## 3. Core Design Principles

### 3.1 Environment First

The Environment is the core unit of management, not the agent process. An Environment exists independently of any agent process: an agent exiting does not end the Environment, and rebuilding the container does not delete the workspace or sessions.

### 3.2 Separation of Identity and Environment

| Layer | Purpose | Sharing scope |
|---|---|---|
| AI Provider Identity | Claude account | Habitat-wide, shared by all Environments |
| Environment Identity | Service accounts such as GitHub, GCP, AWS, Cloudflare | Per Environment, isolated by default |
| Agent State | Login, user-level settings, conversation history | One shared Claude Code configuration directory (see 6.2). Conversation history is kept in a separate folder per Environment |

An AI Provider Identity is not bound to a workspace or a container.

### 3.3 Claude Code First, with Extension Points

Core logic does not reference Claude Code internals directly. All Claude Code specific logic lives in a single package. No Agent Adapter interface is defined at first; it will be extracted from two real implementations when a second agent is added.

Only three extension points are fixed now, because they are written into persistent data and are expensive to change later:

1. `agents` in the manifest is a typed list (`- type: claude-code`).
2. Agent state is stored in one directory per agent (`agent-state/claude-code/`). The export package uses the same naming.
3. The Credential Store is namespaced by provider (`ai/anthropic/...`).

### 3.4 Persistent Environment, Replaceable Runtime

A container is a replaceable execution unit. The workspace, HOME, agent state, and volumes are persisted independently, so rebuilding the container must not lose data. Changes made on non-persistent paths inside the container (for example `apt install`) are lost on rebuild. See 7.3 for how tools are preserved.

### 3.5 Secure by Default

Access to host resources and extra privileges require explicit authorization. Environments do not share files or service credentials. The one deliberate exception is the shared Claude Code configuration directory (see 6.2).

## 4. System Architecture

Habitat itself runs as a container and manages the Environment containers through Docker. Habitat always runs inside a Linux container, so it is the same program with the same behavior on Linux and macOS.

The Habitat container and the Environment containers are siblings managed by the same Docker. They are not nested:

```text
Docker (on a Linux host, or inside the Docker VM on macOS)
├── Habitat container        holds control of Docker
├── Environment A container
├── Environment B container
└── ...
```

- **How control works**: Docker exposes a control socket file (`/var/run/docker.sock`). The `docker` command itself sends its requests through it. This file is mounted into the Habitat container at startup, which lets Habitat ask the same Docker to create, start, and stop other containers. Environment containers never receive this socket.
- **Independence**: when the Habitat container stops or is upgraded, Environment containers and the sessions inside them keep running.
- **No Docker-in-Docker**: Habitat does not run a second Docker inside a container and does not need privileged mode.
- **Host CLI**: a small `habitat` command on the host is the user's entry point. It starts and upgrades the Habitat container with the correct mounts, forwards commands to Habitat through Docker, attaches the user's terminal to sessions, and sends or receives files for import and export. It holds no logic of its own, so the platform-specific part stays minimal. Its command design is outside this document.

Habitat is a single Go binary. The components below are modules inside that binary, not separate processes.

```mermaid
flowchart TB
    subgraph Host[Docker Host]
        subgraph Core[Habitat Container]
            EM[Environment Manager]
            RM[Runtime Manager]
            IM[Identity Manager]
            SM[Snapshot Manager]
            CC[Claude Code Integration]
        end
        CS[(Credential Store)]
        MS[(Metadata Store)]
        ES[(Environment Storage)]
        CR[Docker]
        IM --> CS
        EM --> MS
        EM --> RM
        EM --> SM
        RM --> CR
        RM --> CC
        SM --> ES
        CR --> A
        CR --> B
        subgraph A[Environment A]
            A1[Claude Code]
            A2[Workspace A]
            A3[Environment Credentials A]
        end
        subgraph B[Environment B]
            B1[Claude Code]
            B2[Workspace B]
            B3[Environment Credentials B]
        end
        SL[(Shared Claude Code login and settings)]
        SL -. mounted .-> A
        SL -. mounted .-> B
    end
    A1 --> Anthropic[Anthropic]
    B1 --> Anthropic
```

## 5. Core Components

### 5.1 Environment Manager

Creates, deletes, configures, rebuilds, and restores Environments, and coordinates the Runtime, Identity, and Snapshot managers. Configuration is declarative: `manifest.yaml` describes the Environment, and the Environment Manager makes the actual state converge to it (see section 9).

### 5.2 Runtime Manager

Handles container creation and lifecycle, volume mounting, networking and port publishing, resource limits, image management, and health checks. It also applies the Environment's resource and security policy. There is no separate Policy Manager at first.

Docker is used initially. Core logic does not depend directly on Docker-specific data structures, so that Podman, containerd, or a microVM runtime can replace it later.

The Runtime Manager also starts, lists, and reattaches agent sessions (see 9.1). This is required in Phase 1a.

### 5.3 Identity Manager

Manages AI Provider Identities centrally: starting the login flow and reporting login validity and expiry when asked. With the shared login it does not store the credential itself (see 6.2).

Only Anthropic is handled at first. See section 6.

### 5.4 Credential Store

- Encryption at rest
- Access control
- Atomic updates
- Namespaces: `ai/<provider>/...` holds AI provider credentials and `env/<environment-id>/...` holds Environment-specific credentials. The two use different access policies.

Sensitive data is never written to container images, manifests, logs, snapshots, or export packages by default.

**Where the encryption key lives**: initially the key is stored in the same data volume as the encrypted data. It is generated automatically the first time Habitat starts and read automatically on later starts. The user does not have to enter anything.

- **Limited protection**: anyone who obtains the whole data volume also obtains the key and can decrypt the credentials. The initial encryption mainly keeps credentials from appearing in plain text in files. The real protection is that only the Habitat container can access this volume.
- **Backups**: a full backup of the data volume contains decryptable credentials and must be handled as a secret.

How the key is obtained is a replaceable interface (Key Provider). Only "stored in the data volume" is implemented at first. Other methods can be added later without changing the rest of the Credential Store, for example a key in a separate volume, a key file supplied by the host, or a passphrase entered at startup. Each credential file records the Key Provider and key version used, so that it can be migrated later.

### 5.5 Claude Code Integration

Holds all Claude Code specific knowledge:

- Obtaining, versioning, and mounting the executable
- Where settings and sessions are stored (`CLAUDE_CONFIG_DIR` points to the shared configuration directory, and each Environment's workspace path is different so that Claude Code treats each as a separate project)
- How the shared login is mounted, checked, and renewed by the user
- Health check

Claude Code is managed centrally by Habitat. It is not installed or maintained separately inside each Environment:

- Habitat stores the Claude Code Linux executable per version (`agents/claude-code/<version>/`).
- The whole `agents/claude-code/` directory is mounted read-only into every Environment at `/opt/agents/claude-code`. Which version a session runs is decided when the session starts, so installing a version needs no new container. A container created before this mount existed has to be rebuilt once.
- All of Claude Code's update paths are turned off with `DISABLE_UPDATES` in the session's environment. The executable is on a read-only mount, and its version is Habitat's to choose.
- A running Claude Code reads parts of its executable from disk, so a version directory is removed only when nothing runs it. This does not go by how sessions were started: Habitat asks the helper of every running Environment for the program of each process in the container, so Claude Code started by hand from a shell session counts too. An Environment that cannot be asked counts as using the version. Two things are out of reach: a process of another user in the container, and an Environment that hides what it runs, which only loses its own running program. The default version is never removed.
- An installation is used only if it is complete: its record names this machine's platform and the executable is a regular file of the recorded size. One that is not complete is refused with the command that repairs it, and installing the version again replaces it with a verified download.
- Work on one version (a download, a removal) holds only that version. A slow download does not hold up installing, removing or choosing another version, two requests for the same version share one download, and a request that is given up stops waiting.
- To upgrade, Habitat downloads the new version into a new version directory. Each Environment uses the new version the next time an agent is started. Running agents are not affected.
- A manifest may pin a version. If it does not, the Environment follows Habitat's default version at the time a session starts. The first version installed becomes the default.

A download is trusted because of two checks. Neither depends on where the files came from:

1. The release's `manifest.json` must carry a valid detached signature (`manifest.json.sig`) by Anthropic's release signing key. A copy of that key is built into Habitat, and a test checks its fingerprint against the one Anthropic publishes (`31DD DE24 DDFA B679 F42D 7BD2 BAA9 29FF 1A7E CACE`). The signed manifest must also name the version that was asked for, so that a correctly signed manifest of another release is not accepted in its place.
2. The executable must have exactly the size and SHA-256 checksum the signed manifest states for the platform.

A release without a signature is not installed. Anthropic signs releases from 2.1.89 on. A download is written to a temporary directory and appears under its version number only when it is complete and verified. `latest` and `stable` are looked up at the download site only to learn a version number. That version is then verified like any other. Requests to the download site carry a generic user agent and nothing about the installation or its user.

Launch settings come from the Environment's manifest entry for the agent: `permissionMode` and `model` become Claude Code's `--permission-mode` and `--model` options, and `args` is added after them, followed by the arguments given when the session is started. Habitat passes these values on and gives them no meaning, so that a mode or model added by a newer Claude Code version works without a change to Habitat.

Limitation: the executable must match the container's CPU architecture and libc. Images based on glibc and on musl (for example Alpine) need different executables.

### 5.6 Snapshot Manager

Handles backup, restore, clone, export, and import. A snapshot can include the manifest, workspace, agent state, persistent volumes, image reference, and toolchain information.

AI provider credentials, cloud credentials, SSH private keys, and other sensitive data are excluded by default.

Snapshots are stored in the same data volume as the Environments. They protect against mistakes inside an Environment, not against loss of the volume. A real backup requires exporting to somewhere outside the volume (see section 10).

Habitat reads and changes directories that an untrusted agent can write to: each Environment's own directories and the shared Claude Code configuration directory. In every such operation (snapshot, export, moving or deleting conversation history, deleting an Environment) symbolic links are treated as links and never followed, and paths are checked to stay inside the expected directory. Otherwise an agent could make Habitat pack, move, or delete files outside its own Environment, for example the Credential Store. The same applies to mounts: Docker follows symbolic links that stay inside the volume when it resolves a volume subpath (tested in Phase 0), so Habitat only mounts directories that it created itself and that no agent can replace, and never mounts a subpath below an agent-writable directory.

## 6. Authentication Design

### 6.1 Model

Every Environment must be able to use Remote Control (continuing a session from claude.ai or the mobile app). According to the official documentation, Remote Control requires a claude.ai login made through Claude Code's own `/login`, and a token from `claude setup-token` cannot establish Remote Control sessions. The authentication model follows from this requirement:

- **One shared login**: the user logs in once with Claude Code's own login flow. Claude Code stores the login in its configuration directory, and that one directory is mounted into every Environment. All Environments use the same live login.
- **Habitat does not handle the login**: Habitat does not read, copy, store, or forward the credential. It only decides where Claude Code's configuration directory lives and which containers mount it.
- **Same as one machine with many windows**: from Claude Code's point of view this is one configuration directory used by several Claude Code processes at the same time, which is how it is normally used on a single machine.

**Constraint: account compliance takes priority over isolation strength.** Habitat's authentication approach must not put the user's Claude account at risk of being judged abnormal or in violation. Therefore:

- Only authentication mechanisms documented by Anthropic are used.
- Sign-in is completed through Anthropic's own flow in an unmodified Claude Code. Habitat never calls the API with the user's credential itself.
- Nothing is placed between Claude Code and Anthropic that decrypts the connection, touches the credential, or rewrites request content. Network filtering that only allows or denies a connection based on its destination domain is not covered by this rule.
- Credential files that Claude Code manages are not copied. There is exactly one, in the shared configuration directory.
- Use is limited to the account owner.

### 6.2 Shared Login

**Shared configuration directory**: one directory in the data volume (`agent-state/claude-code/`) is mounted read-write into every Environment, and `CLAUDE_CONFIG_DIR` points to it. It holds the login, user-level settings, memory, MCP servers, skills, plugins, and conversation history. One exception: the `sessions/` folder inside it holds files named by process ID, and process IDs repeat across containers, so each Environment gets its own directory mounted over `sessions/` (see section 15).

- **Each Environment is a separate project to Claude Code**: Claude Code keeps per-project data by working directory path: conversation history, whether the project is trusted, MCP servers added with the default scope, and commands the user has allowed. If every workspace were at the same path, all Environments would share this data. Each Environment's workspace is therefore mounted at its own path, `/workspace/<environment-name>`, which is the same situation as several projects on one machine. Habitat also sets each container's hostname to the Environment name, and sets `CLAUDE_REMOTE_CONTROL_SESSION_NAME_PREFIX` to it. The official documentation says the names Claude Code generates for Remote Control sessions start with that prefix, which is the hostname when the variable is not set; this was seen in the Claude app on 2026-12-12 (see section 15). A generated name is replaced by words from the conversation once the user sends a prompt, so the prefix alone does not keep Environments apart. Habitat therefore starts Claude Code with `--name`: the Environment's name, followed by the session's name when it has one (`blog`, `blog-build`). When the manifest's arguments or the arguments of the start already name the session, Habitat adds nothing. That is `--name` or `-n`, or `--remote-control` or `--rc` followed by a name: those two may be given alone, and then name nothing, so Habitat still adds its own. Arguments after a bare `--` are not options and are not looked at.
- **Renaming**: when an Environment is renamed, its workspace path changes the next time the container is rebuilt, and Habitat moves the Environment's conversation history to match. Other per-project data (trust, allowed commands, default-scope MCP servers) is set up again by Habitat or the user. The same applies when an Environment is cloned, or imported under a different name.
- **User-level settings are the same everywhere**: a change to settings, MCP servers, or skills applies to all Environments. Settings that should differ are placed in the project-level `.claude/` directory inside that Environment's workspace.
- **Remote Control**: on by default, through the user setting `remoteControlAtStartup`. Habitat writes that setting once, when the shared directory has no `settings.json`, as a complete file that appears under that name in one step, and never changes the file afterwards, so the user can turn it off there. The helper keeps the process running, which Remote Control requires.
- **Fullscreen rendering**: on by default, through the documented setting `tui: "fullscreen"`, written into the same first `settings.json` and under the same rule. Without a saved `tui` setting Claude Code decides the renderer itself and may offer the switch in a dialog on some launches, which with a shared configuration directory shows up in one Environment's session and not in another's. The user changes it with `/tui default` or in the file.
- **Pre-trust**: before Claude Code starts in an Environment, the workspace is marked as trusted in `.claude.json` (`hasTrustDialogAccepted`), so the session does not stop at the folder trust prompt. The helper does this inside the Environment, as the Environment's user: the Habitat container does not open that file. It changes only that one field, only when it is not already set, and does not follow links. If it fails, the session starts anyway and Claude Code asks. Claude Code rewrites the whole of that file while it runs, so a change made at the same time could undo something it just saved. Habitat therefore makes one such change at a time, and makes none while Claude Code is running in any Environment or for a login, or while it cannot tell: in those cases Claude Code shows its folder trust prompt once and records the answer itself.

**Logging in**: the user starts the login from Habitat (`habitat agent login`), which runs the unmodified Claude Code's own `claude auth login` against the shared directory and connects the user's terminal to it. Habitat passes the terminal through and does nothing else: it does not read, copy, or store what the login writes. `habitat agent status` and `habitat agent logout` run `claude auth status` and `claude auth logout` the same way. From the status output Habitat takes only whether there is a login, its kind, the plan, and the expiry date. The account's e-mail address and organization are not passed on. One login runs at a time. Because the directory is shared, running `/login` in any session in any Environment has the same effect.

**Claude Code never runs inside the Habitat container.** The shared directory can be written by agents, and Claude Code executes things named in its settings (hooks, helper scripts). If Habitat ran Claude Code in its own container, which holds the Docker socket, an agent could plant a setting and gain control of the host. The login flow, `claude auth status`, and the on-demand check therefore run in a short-lived utility container that mounts only the shared directory, the Claude Code executable, and the helper, which is its main process as in an Environment. It runs as the Environments' user, uses the default Claude Code version, and is removed when the command ends. One that could not be removed then, or was left behind by a Habitat that stopped, is removed when Habitat next starts, before the next utility container is started, or before a Claude Code version is removed. Habitat itself treats every file in the shared directory as untrusted data.

**Expiry**: a claude.ai login expires after roughly a month (reported by the project owner from experience) and must then be repeated by the user. Consequences:

- One re-login restores all Environments.
- When the login expires, sessions in all Environments stop being able to work until the user logs in again. Agents left running unattended are interrupted.
- Habitat reads the expiry date with `claude auth status` (`loginExpiresAt`) and reports it through its API and status output. Habitat is passive: it does not send notifications. An external tool or UI that wants to warn the user asks Habitat for the expiry date periodically.

**Validity monitoring**: Habitat does not call Anthropic's API itself. It uses:

- The expiry date reported by `claude auth status`. This is the locally recorded date. Tested on 2026-12-10 with Claude Code 2.1.339: the command only reports what is stored locally and does not contact Anthropic, so it cannot detect a login that was revoked early.
- Authentication errors reported by Claude Code in running sessions.
- (Not built yet.) An on-demand check that runs the unmodified Claude Code once in print mode (`claude -p` with JSON output) and reads the result. An invalid credential is reported as `api_error_status: 401` with `api_error_type: authentication_error`, at no usage cost. A valid one completes a real, minimal request, so this check runs only when the user asks or after a session reports an authentication error, not on a timer.

Known weaknesses:

- **Every Environment holds the full account login**: an agent in any Environment, and any program it runs, can read the login, including what is needed to renew it. It can also overwrite or delete it, which logs out every Environment.
- **Shared settings cross the Environment boundary**: an agent in one Environment can change user-level settings that take effect in all others, including hooks that run commands. One compromised Environment can therefore cause commands to run in other Environments. See section 11.
- **Conversation history is readable across Environments.**
- **No per-Environment revocation**: logging out affects all Environments.

These weaknesses are accepted in exchange for Remote Control in every Environment with a single login.

### 6.3 Alternative: Long-Lived Token

For use where Remote Control is not needed and interruptions from login expiry are not acceptable (for example long unattended runs), Habitat can instead use the token from `claude setup-token`:

- The token is valid for one year. `claude setup-token` opens Anthropic's browser authorization flow and prints the token without saving it. The token is then stored in Habitat's Credential Store.
- It is passed in the `CLAUDE_CODE_OAUTH_TOKEN` environment variable only when a Claude Code process is started. It is not set on the container, because environment variables set on a container are written in plain text into Docker's own configuration files.
- It cannot establish Remote Control sessions or fetch claude.ai connectors.
- In this mode Habitat stores a credential itself. See the note on Anthropic's terms in section 15.

This mode is not the default and is implemented after the shared login.

API key accounts (Console) are a later option: environment variable, `apiKeyHelper`, or injection by a gateway on the Habitat side. Proxy-side injection is never used for subscription accounts.

### 6.4 Environment Credentials: Profiles

Tools in an Environment need the user's own credentials to be useful: an SSH key that GitHub already knows, a `gh` or `gcloud` login, an npm token. A key generated per Environment would be useless until registered everywhere, so Habitat copies existing ones in.

The agent can read whatever these tools can read. A tool and the agent run as the same user in the same container, and there is no way to give a credential to one and not the other. Habitat therefore does not try to hide credentials from the agent inside an Environment. What it controls is which Environment gets which credentials.

A **Profile** is a named set of:

- **Files** for the Environment's HOME, each with a path relative to HOME and a mode, for example `.ssh/id_ed25519`, `.gitconfig`, `.config/gh/hosts.yml`, `.npmrc`.
- **Environment variables**, for example `GITHUB_TOKEN`.

A Profile is made from files and values of the host (`profile create`, `profile add`; the host CLI reads them and sends them on standard input, never as command arguments), or captured from an Environment the user has already set up by hand (`profile capture --from`).

**Templates** make a Profile from what a common tool keeps without the user knowing where that is. A template names files of HOME (wildcards allowed below the first folder) and variables, for example `github`: `.gitconfig`, `.ssh/config`, `.ssh/id_*`, `.config/gh/hosts.yml`, `GITHUB_TOKEN`, `GH_TOKEN`. It holds no content. The templates come with the host CLI, which is where files are read:

- `profile template show` lists what a template finds on the host, by names and sizes, without reading anything. `profile create --template` shows the same list and reads only after the user says yes, or with `--yes`; with no terminal to ask on it refuses. A glob such as `.ssh/id_*` can find more keys than the user had in mind.
- What a template finds is read exactly as `--file` and `--env` are, under the same rules. A template cannot name `.claude`, `.claude.json*`, a wildcard in the first folder, or variables starting with `CLAUDE_`, `ANTHROPIC_` or `HABITAT_`; a file it finds that leads to Claude Code's files is skipped.
- A template may hold **checks**: patterns known to work on the host and not in an Environment, which runs Linux, such as `UseKeychain` in `.ssh/config` or `gh` keeping its token in the macOS Keychain. A matching file is pointed out, with the line and what to do. Nothing is changed: rewriting a user's SSH or Git configuration is theirs to do. Any file that names a path under the host's home folder is pointed out too.
- Templates never run commands on the host (such as `gh auth token`), which would make a template able to run anything.

**Host files reached through what an agent can change.** A share with `--rw`, and a workspace share unless `--ro`, lets an agent create files on the host. An agent could put there a link with an innocent name (`proj/.npmrc`) that leads to another file of the host (`~/.aws/credentials`); a user who later reads that name into a Profile would copy the other file into every Environment the Profile is applied to. The host CLI therefore:

- asks Docker which host folders the containers Habitat made have bind-mounted writable, from every container with Habitat's role label (Docker is asked, not the service, so that a share removed from the record and still mounted until the Environment is rebuilt counts too). When Docker does not answer, nothing is read;
- follows each path as the system does, one name at a time, and refuses it when any path on the way, a link or what a link leads to, is in such a folder. A folder that is read is read without them;
- in a folder it reads, follows a link only when it leads to a regular file inside that folder, and passes over and reports the others: a link that leads out is taken only when named with `--file`;
- shows where a file named by `--file` or found by a template leads when it is itself a link, and reads it only once the user has said yes (or with `--yes`).
- tells a folder by what it is (the file system's identity of it), not by how its path is written, and Claude Code's names (`.claude`, `.claude.json*`) in any letter case. A file system that does not tell letter cases or forms of a letter apart, such as macOS's by default or a USB drive on Linux, gives one folder many names; checking the operating system instead would miss the second kind.

Nothing of an Environment is written to files of the host, not even by `profile capture`, which keeps what it captures in Habitat: an Environment's content is not trusted, and writing it to host files would let an agent change the host's configuration.

A Profile is applied when an Environment is created (`env create --profile`, or `profiles:` in the manifest, which names Profiles and holds nothing secret), or later to an existing one (`profile apply`). Several can be applied; a later one wins.

- **Applying copies.** Files are written into the Environment's `home/`; variables become the Environment's own. Afterwards the two are independent: the Environment can change what it got, and a change to the Profile reaches an Environment only when the Profile is applied again. Environments differ, and a copy lets each one differ.
- **Nothing is overwritten silently.** If the Environment already has a file or variable with different content, applying changes nothing and lists the differences, unless `--force` is given. A folder in the place of a file is never replaced.
- **Files are copied only into a running Environment.** Docker fills an empty `home/` from the image when the container is first made; writing into it before would stop that. A Profile that holds only variables can be applied at any time.

An Environment's variables are stored by Habitat (SQLite) and passed to every session and command when it starts, as environment variables of that process. They are not set on the container, because environment variables set on a container are written in plain text into Docker's own configuration files, and they are not written into a shell startup file. `env set` and `env unset` change them; the change reaches sessions started afterwards. What Habitat sets itself (such as `CLAUDE_CONFIG_DIR`) is applied over them.

Limits:

- **Claude's login is never in a Profile.** Every Environment shares one Claude Code login (6.2). Paths under `.claude` and `.claude.json*` and variables starting with `CLAUDE_` or `ANTHROPIC_` are refused, so that a Claude credential cannot be copied from Environment to Environment. Variables that the container or Habitat set (`HOME`, `PATH`, `HABITAT_*` and the like) are refused too.
- **Capturing treats `home/` as untrusted.** It is read through a handle that cannot leave `home/`, symbolic links and anything but regular files are skipped and reported, and files are opened without blocking and read up to a size limit. Applying writes through the same kind of handle: each file is written to a new temporary file and renamed into place, so a symbolic link in the way is replaced, not written through.
- **Sizes are bounded**: 1 MiB a file, 500 files and 8 MiB a Profile, 200 variables and 256 KiB of values an Environment.
- **Storage.** Profiles are kept in the SQLite database in the data volume, which only root in the Habitat container can read. They are not encrypted; the Credential Store (5.4) may hold them later.
- **Listing never shows values.** `profile show` and `env vars` list file paths and variable names only.

Logging in interactively inside an Environment (for example `gh auth login`) still works, and the credential lands in that Environment's `home/`. `profile capture` turns such a login into a Profile for other Environments.

Credentials in `home/`, from either path, are stored in each tool's own format. Therefore:

- `home/` is not included in export packages by default (see section 10).
- When the user chooses to export `home/`, Habitat excludes a list of known credential paths (for example `~/.ssh`, `~/.config/gh`, `~/.config/gcloud`, `~/.aws`) and warns that the list cannot cover every tool.

## 7. Environment Data Model

### 7.1 Spec (stored in `manifest.yaml`, the desired content)

| Field | Description |
|---|---|
| Name | Name. Unique on a host. Limited to lowercase letters, digits, and hyphens, because it is used in the workspace path (see 6.2) |
| Description | Description |
| Image | The Habitat base image, or an image built on it (see 7.4) |
| Agents | List of agents. Each entry has a `type`, an optional `version`, launch settings (`permissionMode`, `model`, `args`; see 5.5) and whether sessions can be started remotely (see 9.1). Only `claude-code` at first |
| Profiles | Names of Profiles to apply when the Environment is created (see 6.4) |
| Resources | CPU and memory limits |
| Ports | Container ports to make reachable from the host (see 8.2) |
| Network | Reserved for future network policy |
| Volumes | Additional persistent storage |
| EnvironmentVariables | Environment variables (no sensitive values; those come from Profiles) |
| Toolchain | System packages and tools installed into the Environment's image (see 7.4) |
| Metadata | Custom labels |

Sensitive data is never written in the manifest: it is named through a Profile. The manifest describes only the content of the Environment and holds nothing specific to one host, so it can be carried to another host unchanged.

There is no hard limit on storage usage. Habitat manages isolated agent environments. It is not a strict resource control system.

### 7.2 Status (stored in SQLite, local and observed state)

| Field | Description |
|---|---|
| ID | Unique identifier, assigned by the local Habitat on create or import |
| DesiredState | `running` or `stopped` |
| Shares | Host folders shared into this Environment (see 8.1) |
| Variables | Environment variables passed to its sessions and commands (see 6.4) |
| PortBindings | The host port assigned to each declared container port (see 8.2) |
| Phase | Current phase (see section 9) |
| ContainerID | The container currently backing the Environment |
| LastError | Reason for the most recent failure |
| CreatedAt / UpdatedAt | Timestamps |

The manifest is the single source for the Environment's content. The user edits it and Habitat never rewrites it. SQLite holds host-specific information and runtime state, and does not keep a copy of the manifest.

### 7.3 Preserving the Toolchain

Each Environment has a dedicated tools volume (`tools/`), mounted at a fixed path inside the container (for example `/opt/tools`) and added to `PATH`. Tools installed there by the user or the agent survive a container rebuild.

- **Works for**: tools and package managers that allow choosing an install location, such as mise, nix, global npm packages, pip, the Go and Rust toolchains, and single executables.
- **Does not work for**: system package managers such as `apt`. They write to scattered system paths like `/usr` and `/var/lib/dpkg`, which a single volume cannot capture. System packages must be declared in the manifest's Toolchain and are installed into the Environment's image (see 7.4).

Changes outside the persistent paths (workspace, HOME, tools volume, agent state, additional volumes) are not kept when the container is rebuilt.

### 7.4 Images

Environment containers are created from images built in layers:

1. **Habitat base image**: provided by Habitat. It guarantees what Habitat depends on: a glibc-based system, the standard non-root user and its HOME, CA certificates, and common basics such as git and a shell.
2. **Environment image**: Habitat builds it automatically from the base image plus the system packages and tools declared in the manifest's Toolchain. It is rebuilt only when the relevant part of the manifest changes, so an ordinary start reuses the existing image and stays fast.

- **Toolchain format**: the manifest's Toolchain is a list of system packages plus an optional setup script that runs during the image build. Anything more complex belongs in a custom image.
- **Tools needed by shared settings**: user-level MCP servers and skills apply to every Environment (see 6.2), so the programs they depend on (for example Node.js) must exist in every Environment. The base image includes the common ones. Others are added to the Toolchain of each Environment.
- An Environment image is a normal image in the local Docker. It can be reused by other Environments with the same definition and referenced from a Template (see 7.5).
- A custom image may be used as long as it is built on the Habitat base image.
- **Base image updates**: a new Habitat version may ship a newer base image. Existing Environment images are not rebuilt automatically. An Environment moves to the new base image when the user rebuilds its image.
- **Cleanup**: Environment images that no Environment or Template refers to any more are removed by Habitat, so old builds do not fill the disk.
- When the container starts, the helper makes sure the container user matches the configured UID and then runs everything as that non-root user.
- `sudo` is not available inside an Environment by default. Packages installed that way would disappear on rebuild. Needed packages are declared in the manifest.

### 7.5 Templates

A Template is a starting point for new Environments. It consists of:

- A manifest (image, toolchain, agents, ports, and so on).
- Optional initial content for the workspace, such as a project-level `.claude/` directory with settings that should apply only to that Environment.

User-level Claude Code settings, memory, MCP servers, and skills are not part of a Template. They live in the shared configuration directory and apply to every Environment automatically (see 6.2).

Creating an Environment from a Template copies both. After that the Environment is independent, and later changes to the Template do not affect it. Without Templates every new Environment would start empty and need to be set up by hand, so Templates are part of Phase 1b.

### 7.6 Databases and Other Services

Environments cannot use Docker (see section 11), so an agent cannot start containers for a database or run container-based tests on its own. Supported alternatives:

- **Run the service inside the Environment**: declare the service (for example PostgreSQL or Redis) in the Toolchain so it is installed into the Environment image, and start it as an ordinary process. Available from Phase 1b with no extra mechanism.
- **Declared services (later phase)**: the manifest lists service containers that the Environment needs. Habitat starts them next to the Environment and makes them reachable by name. Because Habitat creates them from the manifest, the agent gains no control of Docker.

Tools that create containers on demand at run time (for example Testcontainers) are not supported initially. Giving an Environment its own isolated Docker is a possible future option and needs a stronger runtime than plain containers.

## 8. Storage Architecture

All data lives in a single Docker volume (the Habitat data volume). The Habitat container mounts the whole volume, so it can read and write all data directly for backup and export. Each Environment container mounts only its own subdirectories using volume subpaths, plus the shared Claude Code configuration directory. It cannot see other Environments' workspaces, HOME, or tools.

Data is kept in a Docker volume instead of an ordinary host folder for two reasons. The paths Habitat sees inside its container differ from the host paths Docker understands, so host folders cannot be addressed reliably. And a volume has the same performance and file behavior on macOS as on Linux. The cost is that these files do not appear in a host folder. Content that needs direct access from the host is handled by the sharing mechanism in 8.1.

Volume subpath mounts require Docker Engine 26 or later.

```text
habitat/                       # root of the Habitat data volume
├── metadata/                  # SQLite
├── credentials/
│   ├── ai/anthropic/
│   └── env/<environment-id>/
├── agents/
│   └── claude-code/
│       ├── <version>/         # the executable and a record of its verification
│       └── default            # the default version's number
│                              # (the directory is mounted read-only into each Environment)
├── agent-state/
│   └── claude-code/           # shared Claude Code configuration directory, mounted
│                              # read-write into every Environment (CLAUDE_CONFIG_DIR)
├── utility/
│   └── <id>/run/              # socket of a utility container, for as long as it exists
├── helper/
│   └── <build>/               # in-Environment helper program, mounted read-only;
│                              # the directory is named after the program's content
├── environments/
│   └── <environment-id>/
│       ├── manifest.yaml
│       ├── workspace/         # mounted at /workspace/<environment-name>
│       ├── home/              # mounted as the container user's HOME
│       ├── tools/             # tools volume, mounted at a fixed path and added to PATH
│       ├── run/               # socket between Habitat and the helper
│       ├── claude-code-sessions/  # mounted over sessions/ in the shared directory
│       └── volumes/
├── templates/
├── snapshots/
└── logs/
```

- The workspace is mounted at `/workspace/<environment-name>`. Claude Code indexes sessions by the absolute path of the workspace, so the path stays the same across rebuilds and restores as long as the name does not change (see 6.2 for renaming).
- The shared configuration directory is mounted at `/opt/agent-state/claude-code`, separately from HOME. The place where each Environment's own directory is mounted over `sessions/` lies inside a directory agents can write to, which is an exception to the rule in 5.6. Habitat puts a plain directory back there each time it builds a container. If an agent replaces it with a link in between, the container runtime resolves that link inside the new container's own file system, so the mount cannot land outside the container. A snapshot or export of an Environment takes only that Environment's conversation history folder from it. The login file and the user-level settings are never included.
- All Environment containers use the same non-root UID, so file ownership inside the volume is consistent.
- **Data format version**: the volume records the version of its layout and of the SQLite schema. A newer Habitat upgrades older data automatically when it starts, after saving a copy of the metadata. Habitat refuses to start on data written by a newer version than itself.

### 8.1 Sharing Host Folders

The user can share a folder on the host into an Environment, so that the agent inside can read or modify local files.

- **Settings**: host path, mount path inside the container, and read-only or read-write. Read-only by default. Without a mount path the folder appears next to the workspace under its own name, `/workspace/<folder name>`.
- **The workspace can be a share**: an Environment can use a host folder as its workspace in place of `workspace/` in the volume. This suits projects that the user wants to open directly with an editor on the host. Such a share is read-write unless the user asks for read-only, because a workspace is where the agent works. The Environment's own `workspace/` is kept and is used again when the share is removed.
- **Where a share may be mounted**: not at, inside or over anything Habitat mounts itself (the workspace, HOME, tools, the helper, Claude Code and its configuration directory), not inside or over the image's system directories, and not inside or over another share. Refusing HOME keeps the rule in 5.6: nothing is mounted below a directory the agent can change.
- **A change waits for the next container**: adding or removing a share only records it. Habitat does not rebuild on its own, because that ends sessions; the user runs `env rebuild`. Each container carries a label that names the shares it was made with, so that `share list` can say which are mounted, which are waiting, and how many removed ones a running container still has.
- **Explicit authorization**: a share is the user's explicit decision to open host files to that Environment. Without one, no host folder is visible. Sharing an entire home directory or directories that hold credentials (for example `~/.ssh`) is discouraged.
- **Local setting**: a host path only has meaning on this host. Shares are stored in SQLite, not written to the manifest, and not included in export packages. The content of shared folders is not included in snapshots.
- **Changes rebuild the container**: Docker cannot add or remove mounts on a running container. Changing shares rebuilds the container, which ends the sessions inside it.
- **Habitat cannot see the host**: from inside its container it only passes the path to Docker. Mounts are created in the mode that requires the path to exist, so a wrong path fails at startup instead of silently creating an empty folder; the Environment is then `Failed` with the reason. Since the old container is removed before the new one is created, a rebuild with a missing folder leaves the Environment stopped until the folder is back or the share is removed.
- **The host CLI looks at the folder**: it runs on the host, so it turns what the user typed into the real, full path, refuses a path that does not exist or is a file, and warns about the home folder and folders that usually hold keys or logins.
- **Only with a local Docker engine**: the folder is checked where the CLI runs and mounted where the engine runs. The CLI refuses to add a share when the engine is not reached through a local socket, since the same path would name another computer's files. A local socket that forwards to another computer cannot be told apart and is not supported.
- **The path is followed as the system follows it**: a `..` after a symbolic link leads to the parent of the link's target, so the CLI resolves the path as typed and never shortens it as text first.
- **Mounted, not mounted, or unknown**: what a container has mounted is what Docker says, not the recorded phase. When Docker does not answer, `share list`, `share add` and `share remove` say that it is unknown; a removal is still recorded, and the user is told that the agent may still reach the folder until a rebuild.
- **Never the Docker socket**: a folder that holds the Docker engine's socket or data would give the Environment control of the host. The service refuses the usual places (`/`, `/var`, `/run`, `/var/run`, `/var/lib`, `/var/lib/docker`, a rootless user's `/run/user/<uid>`, anything named `docker.sock`), and on Linux the host CLI refuses any folder that holds the socket it really uses.

Platform differences:

- **macOS**: shared folders are slower than volumes. File ownership is mapped automatically by Docker.
- **Linux**: the UID of the user inside the container must match the host user who owns the folder, or permission problems occur. This UID is configured when Habitat is installed.

### 8.2 Ports and Network

- **Ports**: the manifest lists the container ports that should be reachable from the host, for example a development server. Habitat assigns a host port for each and binds it to `127.0.0.1` only, so it is reachable from the host's browser but not from other machines. The assigned host port is local information and is stored in SQLite, which lets two Environments declare the same container port without conflict.
- **Changes rebuild the container**: like shares, port mappings can only be set when a container is created.
- **Shared network**: all Environments are attached to one Docker network and are not isolated from each other at the network level. An Environment can connect to services running in another Environment. Per-Environment networks are not used because this level of isolation is not a goal.

## 9. Environment Lifecycle

The model is desired state plus convergence. The user sets the desired state (`running` or `stopped`) through Habitat, and Habitat makes the actual state catch up.

```mermaid
stateDiagram-v2
    [*] --> Pending
    Pending --> Provisioning
    Pending --> Deleting
    Provisioning --> Running
    Provisioning --> Failed
    Running --> Stopped
    Stopped --> Provisioning
    Running --> Failed
    Failed --> Provisioning
    Running --> Deleting
    Stopped --> Deleting
    Failed --> Deleting
    Deleting --> [*]
```

- `Provisioning` always creates a new container from the manifest, so starting and rebuilding follow the same path.
- Starting an Environment whose container is already running leaves that container alone, so the sessions inside it continue. A rebuild always replaces it, but only after the manifest and its image have been checked: if they cannot be used, the running container is left as it is and the rebuild is refused with the reason.
- Habitat records what the user asked for before acting on a container, and reports an operation as done only after its result is stored. If Habitat stops in between, it finishes or takes over the interrupted operation when it starts again.
- Stopping an Environment removes its container. Nothing is lost, because everything that persists is in the data volume.
- If a running container exits or disappears, Habitat notices the next time the Environment is listed or shown, and reports it as `Failed` with the reason. It is not restarted automatically while Habitat keeps running.
- An Environment can be deleted from `Pending`, which covers one whose creation was interrupted.
- Containers are named `<habitat-container-name>-env-<environment-name>` and attached to a network named after the Habitat container, so two Habitat installations on one host do not collide.
- Rebuild, snapshot, and export are operations on an Environment, not states. Whether the container must be paused during a snapshot or export depends on the consistency required.
- Deleting an Environment keeps its persistent data for a period by default, or requires explicit confirmation. When the data is removed, the Environment's conversation history and per-project entries in the shared configuration directory are removed with it.
- **Host restart**: the Habitat container is set to restart automatically with Docker. When it starts, it brings every Environment whose desired state is `running` back up. If Docker does not answer at that moment, an Environment whose state cannot be found out, or whose container cannot be made for that reason, is neither replaced nor reported as `Failed`: Habitat tries those again, with pauses that grow from 2 to 32 seconds, until Docker has answered for them. Whether a recorded container still runs is decided on one answer from Docker, not on two questions that could be answered differently. While Docker answers, an Environment that could not be brought back is tried three times in all, because a single request can fail; after that the reason is taken to be its own (a missing image, for example) and it is reported as `Failed`. Sessions do not survive a restart of the host or of their container, because their processes end. Their conversations can be resumed in a new session. The integration test covers this as a reboot leaves things: every container stopped and none removed, then the Habitat container started again. Environments that were running come back with their data, and one the user had stopped stays stopped.

### 9.1 Agent Sessions

The container and the agent process are two layers. When the container starts, it runs only one long-lived main process. Claude Code is not started automatically, except for the optional Remote Control server described below.

- **Session**: when the user asks to start working in an Environment, Habitat starts a Claude Code process in that container. This running process together with its terminal is called a session.
- **Multiple sessions**: one Environment can have several sessions at the same time. Each is an independent Claude Code process, and they share the Environment's workspace, HOME, tools, and settings.
- **Background execution**: sessions keep running after the user disconnects or closes the terminal. After reconnecting, the user can list sessions and reattach to any of them.
- **Returning to a session**: the helper keeps the most recent output of each session (256 KB). On attach that output is shown again, and the program in the foreground is told the terminal changed size, which makes full-screen programs such as Claude Code draw themselves again. What is restored is the recent output, not a reconstruction of the screen. The one thing the helper follows in older output is what the program asked of the terminal (the alternate screen, how keys and the mouse are reported, paste marks, a hidden cursor), and it asks the same of a terminal that attaches before showing the recent output. Without this, a full-screen program that has run for long would be drawn on the wrong screen and receive its keys in another form.
- **Leaving**: while attached, Ctrl-] followed by `d` leaves the session running. Ctrl-] twice sends one Ctrl-] to the program. Closing the terminal window, losing the connection, or ending the attached command with a signal also leaves it running, and the terminal is put back as it was. The program keeps running and so does not undo what it asked of the terminal; the host CLI follows those requests in the output and undoes the ones in force when it leaves, and nothing else, so a plain shell session leaves the terminal untouched. The keys are recognised in every form a terminal sends them, including the full key reports that Claude Code asks for, and when a key's sequence arrives in pieces (the rest is waited for up to 50 ms, after which what arrived is passed on, so a lone Escape is not held). Holding Ctrl-] down counts as one press. Pasted text is never read as keys: between a terminal's paste marks everything is passed on. Several terminals can be attached to one session at once; all see the same output and all can type.
- **Plain shell**: a shell session can also be opened for working in the Environment by hand, and so can a session that runs any one command.
- **Where sessions are recorded**: only in the helper's memory. A session is identified by a number that starts at 1 each time the container starts, and optionally a name. A session that ended by itself stays on record, with its exit code, until the container stops or the user removes it (the most recent 16); `habitat session list` shows it only with `--all`. A session the user stops is taken off the record at once: the helper ends it and forgets it in one request and answers which of the two it did (`outcome`: `stopped`, or `removed` for one that had already ended), and the CLI's message is that answer. Habitat does not do this as two requests of its own. Session IDs start again at 1 with every container, so a second request by ID, after the Environment was rebuilt in between, would stop a session of the new container. A container started by an earlier build (until its Environment is stopped and started again) has a helper that ends a running session and keeps it listed, and gives no `outcome`; the CLI then says that the session is not running, and how to clear the record: look at `habitat session list --all`, and if the session is there as ended, remove it by the ID in the message. The message does not repeat the name the user gave, because a name can be used again and then means the running session, which the same command would stop. Habitat does not do this check itself, for the reason above. Habitat keeps no record of its own, so there is nothing to reconcile when Habitat restarts.
- **Launch settings**: the manifest's agent entry sets how Claude Code is started in that Environment: permission mode, default model, and extra arguments. Remote Control is on by default (see 6.2). By default Claude Code asks before acting. An Environment can be set to run without asking, which is a common reason to isolate an agent in the first place.
- **Starting sessions remotely**: an Environment can keep Claude Code's Remote Control server mode running, which lets the user start a new session in that Environment from claude.ai or the mobile app without first starting one from the host. It is switched on per Environment in the manifest's agent entry and is off by default. When on, the helper starts the server when the container starts and restarts it if it exits. Each such Environment appears as its own entry in the remote list, and a session started from it runs in that Environment's container. Environments that are stopped or have it switched off do not appear. Sessions started this way are created by Claude Code's server, not by Habitat. They are reached through claude.ai and the mobile app. They do not receive the Environment's launch settings (permission mode, model, arguments) and use the shared user settings instead. Habitat can see them only as processes in the container and as conversation history, and cannot attach a host terminal to them.
- **Conversation IDs**: Habitat chooses the ID of a Claude Code session's conversation (a random UUID) and passes it with `--session-id`, unless the user's arguments already say which conversation the session is (`--session-id`, `--resume`, `--continue`, `--fork-session`). Habitat therefore knows the ID without reading anything Claude Code wrote, and a session can be started again where it left off with `--resume <ID>`, for example by a newer version of Claude Code. Nothing is stored for this: the helper keeps each session's command line, and the ID and the version are read from it when sessions are listed. The command line comes from inside the Environment, so both are taken only in the form they must have. Three limits follow. The ID read from the command line is the one the session started as; a conversation the user switches to inside Claude Code (`/clear`, `/resume`) is known only through the session's hooks (9.1.1), which report the ID with every event. A session started with `--continue`, by name, or as a fork has an ID that Habitat is not told. And the record ends with the container: after that the conversation is found in Claude Code's own list.
- **Ending**: a session ends when its program exits, or when the user stops it. Processes the session started are then ended too, found in the same way as for `env exec` (9.2). The helper sends signals to a session's processes only until it has collected the session's program, so a process ID that is later given to something else is never signalled. The Environment continues to exist. When the Environment stops, all its sessions end. Conversation history is kept in the shared configuration directory and can be resumed after the next start.

### 9.1.1 Moving Running Sessions to a New Version

Installing a new version of Claude Code does not change sessions that already run. This is how they are moved to it without the user starting each one again. It is built and tested against a stand-in for Claude Code; what is still to be seen with the real one is listed in section 15.

**When it starts.** A round begins when a version is installed or the default changes (`agent install`, `agent default`), and when Habitat starts, after every Environment has been brought back to where it should be. Nothing happens otherwise: Habitat does not look for new releases by itself.

**What a round does.** Every 30 seconds, until nothing is left to do, Habitat looks at each running Claude Code session:

1. The version it should run is the one its Environment's manifest names, or the default. A session already on it is done.
2. A session is moved only when all of this holds: its conversation ID is known; its command line is exactly what Habitat would build for it now, apart from the version (so a session started with arguments of its own is never moved: an argument could be a prompt, and starting it again would send that prompt a second time); no terminal is attached; and it is idle (below).
3. Moving is: end the session, then start one with the same name, the same terminal type, the new version, and `--resume <ID>` in place of `--session-id <ID>`, where the ID is that of the conversation the session is in now. If the new one does not start, the session is started once more with the version it had; if that fails too, the log says which conversation to resume by hand. Either way the session counts as not moved, and the next look tries again.
4. When no session is left on another version than it should run, the versions that were replaced are removed: those that were the default once and no longer are (the version store keeps that list, in the file `retired` next to `default`), unless a manifest names them, and by the same rules as `agent remove` (never while anything runs it). A version that was installed and never was the default is not touched: someone asked for it, perhaps for a manifest that is yet to be written.

Sessions that cannot be moved (step 2) keep their version, which then stays installed, and the round goes on looking every 30 seconds until they end. `session list` shows what each session says it is doing, and under the table, for each session that runs another version than it should, which version it is to move to and why it has not yet.

**By hand.** `habitat session upgrade <environment> <session>` moves one session now, whatever it is doing and whether a terminal is attached: the user has decided. It is moved as in step 3, and only if its conversation ID is known and its command line is one Habitat built, since otherwise the session that comes back would not be the same one.

**Knowing that a session is idle.** Habitat cannot tell this from outside: a session that prints nothing may be thinking or running a long command. Claude Code says it itself, through hooks. Habitat starts each session with a few hooks passed in `--settings`, next to the user's own, which run the helper's `claude-code hook` command. That command writes the session's state into a file the helper made for the session and named in the session's environment. The helper reports the state with the session.

| Hook | State |
|---|---|
| `SessionStart` | idle, except after compacting (`source` `compact`), which can happen in the middle of a turn and changes nothing. Every event's conversation ID replaces the one the session started as, which follows `/clear` and `/resume` |
| `UserPromptSubmit` | busy; the time is kept as that of the last prompt, and of the first if there was none |
| `Stop` with empty `background_tasks` and `session_crons` | finished |
| `Stop` with either not empty | waiting: the turn left work running (a command, an agent, a monitor) or scheduled (`/loop`, a wakeup). Only how many is kept, not what |
| `StopFailure`, `Interrupt` | interrupted: what the turn started may still run, and Claude Code says nothing about it |
| `Notification` of type `idle_prompt` | idle, but only after finished. It knows about agents in the background, not commands, so it does not end waiting, and it does not come after an interrupted turn |

A session is moved when all of this holds:

| Check | Why |
|---|---|
| idle for a minute, finished for 5 minutes, or interrupted for 5 minutes | `idle_prompt` is Claude Code's own word that it has waited a minute for the user; 5 minutes cover a turn after which it does not come. The minute also keeps a session that has only just started from being restarted under the user's hands |
| never while busy or waiting | waiting ends with the next `Stop` that reports nothing in the background. When a command in the background ends, Claude Code starts a turn by itself to report on it (seen on 2026-12-13, section 15), so that `Stop` comes without anyone typing |
| after an interrupted turn: no process of the session, other than Claude Code, that started after its first prompt and still runs | the helper finds the session's processes by the marker in their environment (9.2) and reads their start time in `/proc`. Processes Claude Code starts by itself, such as MCP servers, start before the first prompt. Only on Linux; elsewhere it is not known, and the session waits |
| its screen has not changed for a minute | the helper notes when the program last wrote to its terminal. Claude Code redraws while it works, so this catches work that no hook reported. When idle it still writes a few bytes up to about 80 seconds after a turn, then nothing |
| no draft | the helper follows what is typed into the session: text, pasted text and keys that make text start a draft, Enter ends it; Escape, arrows, shortcuts, the mouse, focus changes and a terminal's answers to the program change nothing. Enter counts, not `UserPromptSubmit`: the turn Claude Code starts by itself when background work ends reports a prompt while the user's draft stays in the input box | The hook command prints nothing, since what some hooks print would be added to the conversation, never fails, and does one small write. A session started with `--settings` of the user's own gets no hooks from Habitat, says nothing, and is therefore never moved.

**Limits.**

- The state comes from inside the Environment, so an agent can report what it likes, and since every session of an Environment runs as the same user, also about the other sessions of that Environment. What that changes is when sessions of that Environment are started again, which any of its processes could do anyway by ending them. The file is read in a fixed form and size, never through a link and never by waiting on a pipe, and removed when its session ends.
- Hooks turned off in the user's settings (`disableAllHooks`, or a policy that allows only managed hooks) turn off Habitat's as well. Such a session says nothing and is only moved by hand.
- Whether Claude Code itself starts long-lived processes after the first prompt (which would hold back a session after an interrupted turn) has not been seen with the real program on Linux.
- A message sent in the seconds between the last look and the restart, from the Claude app for example, interrupts nothing that is saved but may have to be sent again. Habitat asks the helper once more immediately before ending the session, and leaves it alone if anything changed.
- Work in the background that a turn did not report (a process that detached itself from the session's marker, for example) ends with the session.
- Someone reading a Remote Control session in the Claude app and about to type cannot be seen: nothing reaches the session until a message is sent. Text typed in the app and not sent is in the app, not in the session.
- Text typed and then cleared without Enter (Ctrl+C, Backspace), or a number key that answers a permission prompt, counts as a draft until the next Enter, and holds the session back until then or until it is moved by hand.
- A session that keeps a process started after its first prompt running for good (a development server, for example) and whose last turn was interrupted is not moved until that process ends, or until it is moved by hand.

### 9.2 The In-Environment Helper

A session's terminal must be held by a long-lived program inside the container in order to survive user disconnects and restarts of the Habitat container. Each Environment container runs a small helper provided by Habitat:

- It is the container's main process and keeps the container on standby.
- It starts Claude Code or a shell when Habitat asks, and holds each session's terminal so the user can reattach.
- It talks to Habitat over a socket dedicated to that Environment. The socket is a file in the Environment's `run/` directory, mounted at `/run/habitat` in the container and reached by Habitat through the data volume.
- It runs as the Environment's ordinary user, set by number when the container is created, and refuses to run as root. There is no process with root rights in an Environment container. The helper can do nothing the agent in that container cannot do itself.
- Like the Claude Code executable, it is stored centrally by Habitat and mounted read-only. Each build of the helper has its own directory, named after the program's content. Habitat copies its helper into the data volume when it starts, and removes builds that no container was started with.
- The protocol between Habitat and the helper carries a version number. A running container keeps the helper it was started with, so after Habitat is upgraded it must still be able to talk to the previous helper version and reattach to existing sessions. The helper reports which versions it speaks, and Habitat uses the highest one both know.
- The helper is set as the container's entrypoint, with no command, so an image's own `ENTRYPOINT` and `CMD` have no effect on what the main process is.
- A container counts as started only once its helper answers. If it does not, the Environment is Failed with the reason. The same check applies when Habitat starts and finds a container whose start it never recorded: it is taken over only if its helper answers, and is replaced otherwise. A running container that was created without a helper is replaced when Habitat starts.
- Besides sessions, Habitat can ask the helper to run one command to completion and return its output and exit code (`habitat env exec`). The command runs in the workspace and its output is limited in size. When the command finishes, passes its time limit, or its caller goes away, the processes it started are ended too. The helper finds them by a marker it puts in the command's process environment, so this also covers processes that moved to a session or process group of their own. It does not cover a process that deliberately replaces its whole environment; `env exec` is not a containment boundary, and stopping the Environment is what ends everything in it.
- Because the helper runs as the Environment's user, a program in the container can stop it, or take its place on the socket. Habitat therefore treats everything that arrives over the socket as untrusted input: it opens the socket file without following a link, checks that it is a socket, and connects to that same opened file rather than to the name a second time, so the name cannot be redirected between the check and the connection; it limits the size of replies, and never acts on a reply beyond passing it to the user. The words of a refusal are shown to the user, so what a terminal would act on instead of showing is replaced in them and their length is limited, as with the fields of a session. A refusal that is not in the helper's own form is shown as its status number with Habitat's own words for it, never with the words that came with it. Stopping the helper stops the container, which Habitat reports as Failed.

**How the terminal travels.** Output and keystrokes are carried as frames: input, terminal size, output, and a last frame that says how the session ended. Between the helper and habitatd, and between habitatd and the command run in the Habitat container, they travel over a WebSocket on a Unix socket. habitatd passes on only the frame types that belong to each direction. The last hop, to the CLI on the user's machine, carries the same frames over the standard input and output of `docker exec`. The terminal itself stays with the host CLI, and Docker is not asked for one: Docker does not end a command started with `exec` when the terminal it came from is closed, which would leave a process attached to the session for every closed window. For the same reason the host CLI sends a short signal every few seconds while attached, and the command in the Habitat container ends when it has heard nothing for 15 seconds.

A terminal that does not read its output slows the session's program down rather than losing output, for up to 5 seconds. After that its connection is closed, which also ends a write to it that is under way, and the session continues for the others and for whoever attaches next.

The helper has no control of Docker, cannot access the Credential Store or Profiles, and makes no decisions. An Environment's variables only pass through it on the way to a process when a session or command starts, and are not stored.

## 10. Environment Migration

The Environment package format is TAR + Zstandard.

```text
environment.tar.zst
├── manifest.yaml
├── workspace/
├── agent-state/
│   └── claude-code/           # this Environment's conversation history only
├── volumes/
├── toolchain.yaml
└── checksums.json
```

It includes the format version, runtime requirements, integrity verification, and secret references. `home/` is not exported by default and can be added with an option.

**CPU architecture**: a Mac with Apple Silicon and a typical Linux host use different CPU architectures, and compiled programs do not move between them. The package records the architecture it came from. The tools volume (`tools/`) is not exported, and tools are installed again on the target host. If the target's architecture differs, Habitat warns that compiled content inside the workspace, HOME, or volumes (for example installed dependencies) may need to be rebuilt.

Habitat runs in a container and cannot write to host folders. Export and import are therefore streamed through the host CLI: on export Habitat streams the package out and the CLI writes it to a file on the host, and on import the CLI reads the file and streams it in.

On import, Habitat recreates the container, restores persistent data, and uses the target host's shared login. The user provides external service credentials such as GitHub and GCP again. Host folder shares do not travel with the package and must be configured again on the target host.

The exclusion policy only covers known credential paths. Secrets embedded in the workspace, session records, Git configuration, or other files cannot be guaranteed to be removed, and the user must be warned clearly on export.

## 11. Security Design

### 11.1 Threat Model

- **Trusted**: the owner of the host, who is the only user.
- **Untrusted**: the agent running in an Environment and the code it runs. An agent may act in unintended ways because of prompt injection or a malicious dependency.
- **Assets to protect**: the host, each Environment's service credentials, and each Environment's workspace and HOME.
- **Design goal**: when one Environment is compromised, the host and other Environments' workspaces, HOME, tools, and service credentials are protected.
- **Not protected between Environments**: the Claude login, user-level Claude Code settings, and conversation history are shared by all Environments (see 6.2). An agent in one Environment can read the login and can change settings, including hooks, that take effect in the others. Environments are also not separated at the network level (see 8.2). Habitat therefore keeps Environments apart for organization and to protect the host. It is not a boundary between a trusted Environment and an untrusted one.
- **Out of scope**: untrusted multiple users, multi-tenancy, and attacks at the level of container escape. Container isolation is not VM-level isolation.

### 11.2 Measures

- Containers run as a non-root user and without privileged mode. No capability is added to Docker's default set, no port is published, and no namespace is shared with the host. The default set is not reduced further and `no-new-privileges` is not set yet (see To Decide in section 15); as the user is not root and the image has no `sudo`, a process has none of these capabilities unless it runs a program that grants them.
- The Docker socket is never mounted into an Environment.
- An Environment sees no host folders by default. Only folders the user explicitly shares are mounted (see 8.1). Each Environment has its own storage.
- Network: outbound connections from Environments are not restricted at first. This means there is no network-level protection if a malicious program reads the login inside a container. This is a known and accepted risk. The manifest keeps a Network field so that filtering by destination domain can be added later. Environments share one Docker network and can reach each other. Published ports are bound to `127.0.0.1` only.
- Snapshots and exports never follow symbolic links (see 5.6).
- No `sudo` inside Environments by default.
- Credential access requires authorization, and files use the minimum necessary permissions.
- Logs do not record sensitive data, and snapshots exclude sensitive authentication data by default.

### 11.3 Habitat Itself

The Habitat container mounts Docker's control socket, which is equivalent to administrator rights on the host. This is required for Habitat to manage other containers, and it means the Habitat container itself must be protected:

- Only the Habitat container receives the Docker socket. No Environment ever does.
- Habitat's API is served only on a Unix domain socket inside the container. No network interface is exposed at first. The host CLI reaches Habitat through Docker, so only someone who can operate Docker can operate Habitat.
- Habitat and each Environment's helper communicate over separate sockets, so one Environment cannot impersonate another.

### 11.4 Limitations

With Remote Control on in every Environment, anyone who can sign in to the user's Claude account can drive the agents in all Environments, including those set to run without asking. The security of that account (password, two-factor authentication) is therefore part of Habitat's security.

A login that the agent can obtain directly can also be read by other programs in any Environment. Centralized authentication does not guarantee that credentials cannot leak. Sharing authentication does not increase the account's usage quota, and must not be used to get around the provider's usage limits or account policies.

## 12. Initial Technology Choices

| Component | Technology |
|---|---|
| Core | Go |
| Container runtime | Docker (Docker SDK for Go) |
| Metadata store | SQLite |
| Environment manifest | YAML |
| Deployment | Habitat runs as a container with the Docker socket mounted |
| Persistent storage | A single Docker volume, mounted into Environments by subpath |
| Credential storage | Encrypted local store |
| Habitat API | HTTP (JSON) over a Unix domain socket. Session terminal streams use WebSocket |
| Snapshot format | TAR + Zstandard |
| Logging | Structured logging |

## 13. Development Phases

The detailed plan, with milestones and the Phase 0 experiments, is in `implementation-plan.md`.

| Phase | Goal |
|---|---|
| 0 — Feasibility | Test the assumptions with throwaway scripts. Done on one setup: the authentication gate passed. Results and remaining items are in section 15 |
| 1a — First usable version | Host CLI, Habitat container, base image, Environment lifecycle, helper, sessions, central Claude Code executable, shared login, Remote Control |
| 1b — Customizable Environments | Automatic Environment images, tools volume, host folder sharing, ports, Templates, starting sessions remotely, resource limits |
| 2 — Credentials and reporting | Credential Store, Environment credentials, login validity and expiry reporting, and the long-lived token alternative (6.3) if needed |
| 3 — Portability | Snapshot, clone, export and import, and the secret exclusion policy |
| 4 — Advanced runtime | Declared service containers (7.6), health monitoring, process recovery, execution audit, network policy, resource monitoring, remote access |
| 5 — Expansion | As needed: a second agent (the Agent Adapter interface is extracted then), multi-host support, remote storage |

## 14. Initial Non-Goals

- Agents other than Claude Code.
- Building a coding agent, LLM inference, or model training.
- Multi-agent task collaboration or an autonomous task planning engine.
- A full IDE.
- A model API proxy: any intermediary between Claude Code and Anthropic that forwards or rewrites model requests.
- Reselling personal subscription accounts or sharing them across users.
- Multi-tenant SaaS.
- Kubernetes and multi-host scheduling.
- Using Docker from inside an Environment.
- Network isolation between Environments.

## 15. Verification and Decisions

### Tested in Phase 0 (2026-12-11)

Tested with Claude Code 2.1.341 on OrbStack (macOS, arm64) with a Max plan login. Details and scripts are in `poc/RESULTS.md`.

- Login completes in a container with no browser, by opening a URL on the host and pasting a code.
- One configuration directory mounted read-write into three containers works: concurrent sessions for over an hour, no repeated login, no damaged settings files.
- Remote Control works in containers with the shared login. With `remoteControlAtStartup` in the shared user settings, every session appears in the Claude app.
- Remote Control server mode runs in a container, and sessions started from the phone run in that container at its workspace path. They are child processes of the server and do not receive Habitat's launch settings.
- History and trust are separate per workspace path. A new Environment shows only the folder trust prompt, and a trust entry written by Habitat into `.claude.json` while other sessions were running was kept.
- After a rename, moving the history folder and the trust entry is enough. The conversation can be listed and shown without rewriting the history files.
- A login made on 2026-12-11 reports `loginExpiresAt` 28 days later.
- The Claude Code executable runs from a read-only mount at an arbitrary path and writes nothing outside the configuration directory.
- Volume subpath mounts, a Unix socket shared through the volume, host folder sharing, and holding a terminal across a restart of the controlling container all work.
- Docker follows symbolic links inside the volume when resolving a subpath (see 5.6).
- The shared directory contains `sessions/`, with one registration file per server-started session, named by process ID alone. Process IDs repeat across containers. In a forced collision the second container's file replaced the first one's. No failure was seen, but the purpose of these files is not known, so Habitat mounts a separate per-Environment directory over `sessions/` (to be confirmed in Phase 1a).

### Still to Verify

- The same tests on Docker Engine on Linux, Docker Desktop, and Colima, and on amd64. On Linux, shared host folders are expected to need a matching UID.
- Whether Environments that pin different Claude Code versions can safely share one configuration directory.
- Whether use extends `loginExpiresAt`, and how running sessions and Remote Control behave when the login expires.
- Remote Control session names. Seen on 2026-12-12 with Claude Code 2.1.345, with `CLAUDE_REMOTE_CONTROL_SESSION_NAME_PREFIX` set to the Environment name: sessions in the Environments `blog` and `test3` were shown in the Claude app as `blog-logical-matsumoto` and `test3-lucky-bunny`, so a generated name starts with the Environment name. The owner asked for the Environment name without the generated words, and Habitat now passes `--name` (see 6.2). The documentation lists `--name` first among the sources of the remote title, but does not say so for a session where Remote Control comes from `remoteControlAtStartup`. The owner tried it the same day, with an unnamed and a named session, and reported that it works: the app shows the name Habitat passes.
- Whether a resumed conversation accepts new messages after its folder was moved, and whether sessions can be resumed after a restore on another host and across Claude Code versions.
- For moving sessions to a new version (9.1.1): that hooks given with `--settings` run next to those of the user's settings; that `idle_prompt` arrives in a session nobody is attached to, and after an interrupted turn; that a conversation of an older version resumes in a newer one; and what the Claude app shows for a Remote Control session that was ended and resumed under the same name. The owner reported on 2026-12-13 that a conversation resumed with `--resume <ID>` keeps its ID, and tried the hooks by hand that day with their own Claude Code: hooks given with `--settings` ran, next to a hook of the project's settings file for the same event; `idle_prompt` arrived 60 seconds after `Stop`; pressing Esc during a turn ran `Interrupt`, and no `idle_prompt` was recorded after it (how long was waited is not known, which is why a finished turn counts after 5 minutes). A second run that day, with a command left running in the background for 90 seconds, showed: `Stop` gives a hook from `--settings` `background_tasks` (one, of type `shell`) and `session_crons`; `idle_prompt` arrived a minute later while the command still ran, which is why it does not end waiting; when the command ended, Claude Code ran `UserPromptSubmit` and `Stop` by itself, the latter with empty lists, and `idle_prompt` followed a minute after; once idle, the terminal received a few dozen bytes around 50 and 80 seconds after a turn and nothing in the two minutes after that. Still open: `idle_prompt` with no terminal attached, resuming across versions, and the Claude app.
- Whether mounting a per-Environment directory over `sessions/` has any side effect.
- That a long-running session never attempts to update itself.

The official documentation does not state a limit on concurrent sessions or on using one login from several containers, and does not state that it is allowed. It says plan limits "assume ordinary, individual usage".

### Confirmed from Official Documentation (checked 2026-12-10)

These were read from Anthropic's documentation and terms, not tested:

- A `claude setup-token` token is valid for one year, requires a paid subscription plan, and cannot establish Remote Control sessions or fetch claude.ai connectors.
- Remote Control requires a claude.ai login through `/login`. It is turned on for all sessions with the user setting `remoteControlAtStartup`.
- `claude auth status` reports authentication status as JSON and exits with 0 when logged in and 1 when not.
- `CLAUDE_CONFIG_DIR` relocates settings, session history, plugins, the `.claude.json` file, and the `.credentials.json` file.
- Session transcripts are stored per project, keyed by the working directory path.
- `DISABLE_UPDATES` blocks all update paths.
- A workspace can be pre-trusted through `hasTrustDialogAccepted` in `.claude.json`.
- Anthropic's terms state that subscription OAuth authentication is for ordinary use of Claude Code and other native Anthropic applications, that the Claude Code binary must not be modified, and that developers may not collect, store, or intermediate claude.ai credentials on behalf of their users. A user signing in to the unmodified Claude Code with their own subscription is explicitly allowed. Habitat's default design relies on this: the user signs in to the unmodified Claude Code themselves, and Habitat never holds the credential. The long-lived token alternative (6.3) does make Habitat store a credential, which is closer to the restricted wording and is one reason it is not the default. This is the project's reading of the terms, not legal advice.

### To Decide

- Whether Environment containers should drop Docker's default capabilities (`--cap-drop ALL`) and set `no-new-privileges`. Section 11.2 was written as if they did; they do not. It would stop a program in an Environment from gaining rights through a setuid program, and can break tools that rely on one. The owner has said that Habitat keeps agents' environments apart and is not meant as a strict boundary, so this is left as it is until asked for.

If a Phase 0 result invalidates any assumption, the affected sections must be discussed again.

## 16. Long-Term Vision

Just as Docker decoupled applications from the underlying execution environment, Habitat aims to decouple coding agents from user identity, working environment, external service authentication, and infrastructure.

Agents can then be created, run, replaced, migrated, and managed without repeatedly setting up development environments or reconfiguring every service.
