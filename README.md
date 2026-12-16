<p align="center">
  <img src="assets/logo.svg" alt="Habitat logo" width="128" height="128">
</p>

<h1 align="center">habitat</h1>

Habitat gives each coding agent a container of its own to work in, and manages those containers for you. Every project gets an Environment: an isolated place with its own workspace, home directory and tools, where Claude Code runs and keeps running when you close your terminal. You sign in to Claude once, and every Environment uses that login.

## Status

Early development. Claude Code is the supported agent. What works today is described below; what is planned is in `docs/implementation-plan.md`, and the reasons behind the design are in `docs/design.md`.

## Contents

- [What you need](#what-you-need)
- [Install](#install)
- [Quick start](#quick-start)
- [How it fits together](#how-it-fits-together)
- [Environments](#environments)
- [Sessions](#sessions)
- [Claude Code](#claude-code)
- [Sharing a folder of your computer](#sharing-a-folder-of-your-computer)
- [Keys, tokens and settings: profiles](#keys-tokens-and-settings-profiles)
- [The manifest](#the-manifest)
- [The Habitat service](#the-habitat-service)
- [When something is wrong](#when-something-is-wrong)
- [Removing Habitat](#removing-habitat)
- [Command reference](#command-reference)
- [Development](#development)

## What you need

- macOS or Linux.
- Docker, Engine 26 or newer (Docker Desktop on macOS), running on the same computer.
- Go and `make`, to build Habitat. There are no released binaries yet.

## Install

```sh
git clone https://github.com/cfsghost/habitat.git
cd habitat
make all
```

This builds three things:

| What | Name | Purpose |
|---|---|---|
| The command you run | `bin/habitat` | Runs on your computer and talks to the service |
| The service image | `habitat:dev` | The Habitat container, which manages everything else |
| The base image | `habitat-base:dev` | What every Environment's container is made from |

The examples below write `habitat`. Either put `bin` on your `PATH` or type `bin/habitat`.

## Quick start

```sh
habitat agent install            # download Claude Code (once)
habitat agent login              # sign in to Claude (once, for every Environment)
habitat env create blog          # create and start an Environment named blog
habitat session start blog --claude
```

The last command puts you in Claude Code, running inside the Environment in `/workspace/blog`. To leave it running, press Ctrl-] and then `d`. To come back:

```sh
habitat session list
habitat session attach blog 1
```

To work on a project you already have on your computer, make its folder the Environment's workspace before starting a session:

```sh
habitat share add blog ~/code/blog --workspace
habitat env rebuild blog
```

The first `habitat` command starts the Habitat service by itself. There is nothing else to start.

## How it fits together

```
your terminal ── bin/habitat ──▶ Habitat container (the service)
                                   │  manages, through Docker
                                   ├──▶ Environment "blog"   (a container)
                                   └──▶ Environment "shop"   (a container)
```

- **The Habitat container** runs the service. It keeps its data in one Docker volume, `habitat-data`, and is restarted by Docker after a reboot.
- **An Environment** is one container for one project. Inside it:

  | Path | What it is | Kept across a rebuild |
  |---|---|---|
  | `/workspace/<name>` | The workspace: the project's files. Commands and sessions start here | Yes |
  | `/home/dev` | The home directory of the user `dev` | Yes |
  | `/opt/tools` | A place to install tools; `/opt/tools/bin` is on `PATH` | Yes |
  | Everything else | The container's own filesystem, from the image | No |

- **The base image** is Debian with git, curl, Python 3 (with `uv`), Node.js (with `npm`) and common command-line tools. The user is `dev`, without `sudo`. Tools the agent needs beyond those go into `/opt/tools`.
- **Environments keep their files apart.** One cannot see another's workspace, home directory or tools, and none can see a folder of your computer unless you share it. They are not walled off from each other on the network: an Environment can reach a service running in another one by its name, and the internet. What they do share is Claude Code's configuration and login (see [Claude Code](#claude-code)).

## Environments

```sh
habitat env create web                     # create and start an Environment
habitat env create web --memory 4g --cpus 2 --description "the web site"
habitat env create -f manifest.yaml        # or from a manifest (see below)
habitat env list                           # all of them, with phase and last error
habitat env show web                       # one of them in detail
habitat env stop web                       # removes the container; workspace, HOME and tools are kept
habitat env start web                      # makes a new container from what was kept
habitat env rebuild web                    # replaces the container with a new one
habitat env exec web -- git status         # run one command and print its output
habitat env delete web --yes               # removes the container and all of the Environment's data
```

- **Names** use lowercase letters, digits and hyphens, start with a letter and do not end with a hyphen.
- **Stop and start** keep the workspace, the home directory and the tools. What was written elsewhere in the container is lost, and the running sessions end.
- **Rebuild** is how a change takes effect: an edited manifest, a newly shared folder, a new version of the base image. If Habitat can see beforehand that the new container cannot be made (a missing image, a manifest it cannot read), the running one is left alone.
- **Exec** runs one command without a terminal and returns its output and exit code. It ends the command after `--timeout` seconds. For anything interactive or long-running, use a session.
- **Delete** cannot be undone. It removes the Environment's workspace, home directory and tools. It never touches a folder of your computer that was shared with the Environment.

Each Environment is in one of these phases, shown by `env list`:

| Phase | Meaning |
|---|---|
| `Pending`, `Provisioning` | Being created or started |
| `Running` | Its container is running |
| `Stopped` | You stopped it; its data is kept |
| `Failed` | It could not be started. `env list` shows why; `env start` tries again |
| `Deleting` | Being removed |

## Sessions

A session is a shell, or a command, on a terminal of its own inside an Environment. It keeps running when you leave it or close your terminal.

```sh
habitat session start web                          # a shell, attached
habitat session start web --name build -- make watch
habitat session start web --detach                 # start without attaching
habitat session list                               # running sessions of all Environments
habitat session list web                           # of one Environment
habitat session list --all                         # also those that ended, with how they ended
habitat session attach web 1                       # by ID or by name
habitat session stop web build                     # ends it and takes it off the list
```

While attached:

| Keys | What happens |
|---|---|
| Ctrl-] then `d` | Leave; the session keeps running |
| Ctrl-] twice | Send a Ctrl-] to the program |
| Closing the terminal | The session keeps running |

These keys are Habitat's own; hold Ctrl, press `]`, let go, then press `d`. They also work when the program in the session (Claude Code, for example) has asked the terminal to report keys in full. Pasted text never counts as these keys. When you leave, your terminal is put back the way it was before: the normal screen, the cursor, and the usual key and mouse behaviour. When you return, a full-screen program gets its screen back.

Sessions survive a restart of the Habitat container. They end when their Environment stops or is rebuilt, and when the computer reboots.

## Claude Code

Claude Code is downloaded once and used by every Environment. Habitat installs a download only if its release manifest is signed by Anthropic's release key and the executable has the size and checksum that manifest states.

```sh
habitat agent install                # the latest version; or: stable, or a number such as 2.1.332
habitat agent list                   # the installed versions and which is the default
habitat agent default 2.1.332        # the version Environments use unless their manifest names one
habitat agent remove 2.1.300         # refused while it is the default or runs in an Environment
```

**Updating Claude Code** is one command: `habitat agent install --default` downloads the latest version and makes it the default. Sessions that already run are then moved to it by Habitat, one by one, each at a moment when that interrupts nothing:

- Habitat looks right away and then every 30 seconds, for as long as a session is left on the old version.
- A session is moved when no terminal is attached to it and Claude Code itself says it is waiting for you: it has been idle for a minute, or its last turn ended at least 5 minutes ago. On top of that, its screen has not changed for a minute, and nothing was typed into it that Enter has not sent.
- A turn that left work in the background (a command, an agent, a `/loop`) holds the session back until a later turn ends without any. A turn that was interrupted (Esc) counts after 5 minutes, and only when nothing the session started after its first prompt still runs.
- `habitat session list` shows what each session says in the `ACTIVITY` column (`idle`, `busy`, `finished`, `waiting`, `interrupted`), and under the table why each session that is still on the old version has not moved yet.
- `habitat session upgrade web <session>` moves a session now, whatever it is doing.
- Moving is: the session is ended and started again with the same name, the new version, and `--resume` with the ID of the conversation it was in. The conversation goes on where it was. Anything still running in the session ends.
- A session you started with arguments of your own (anything after `--`) is not moved, because starting it again would repeat them, and one of them may be a prompt. It keeps its version until you end it. The same goes for a session that has said nothing about what it is doing.
- When every session has moved, the version that was replaced is removed. A version is only ever removed this way if it was the default before: one you installed for later, or that a manifest names, stays.

Environments whose manifest names a version keep that version.

### Signing in

```sh
habitat agent login                  # open the address it shows and paste the code back
habitat agent status                 # whether there is a login, and when it expires
habitat agent logout
```

You sign in once. `agent login` runs Claude Code's own login in a short-lived container and connects your terminal to it; Habitat does not read, copy or store the login. Every Environment then uses it.

Because the login is shared, an agent in any Environment can read it, and logging out logs out all of them. Conversations are kept per Environment but are stored in the same shared directory, so an agent in one Environment can read those of another.

### Running it

```sh
habitat session start web --claude                 # Claude Code in the Environment, attached
habitat session start web --claude -- --continue   # what follows -- is passed to Claude Code
habitat session start web --claude --name review --detach
```

- Claude Code starts in the Environment's workspace, at the version and with the settings of the Environment's manifest.
- **The session's name** is the Environment's (`blog`), or `blog-build` for a session started with `--name build`. It is passed to Claude Code as `--name`, which is what the Claude app is expected to show. If you pass `-- --name mine` yourself, yours is used.
- **The conversation's ID** is chosen by Habitat and passed to Claude Code as `--session-id`. `habitat session list` shows it, next to the version of Claude Code that runs the session. To start a session that goes on with an earlier conversation: `habitat session start web --claude -- --resume <ID>`. If you pass `--session-id`, `--resume` or `--continue` yourself, Habitat adds nothing; the list then shows the ID only when your arguments name one. A conversation you switch to inside Claude Code (`/clear`, `/resume`) is followed: the list shows the one the session is in now.
- **What it is doing** is reported by Claude Code itself, through hooks that Habitat passes with `--settings`; they run next to your own hooks and only note `idle`, `busy`, `finished`, `waiting` (work left in the background; only how many pieces, not what) or `interrupted` for `habitat session list`. If you pass `--settings` yourself, Habitat adds none, and the session reports nothing.
- **Remote Control** is on by default, so a session can be continued from the Claude app on your phone. Habitat writes `remoteControlAtStartup: true` once, into Claude Code's shared `settings.json` when there is none, and never changes that file afterwards. To turn it off, change it there.
- **Fullscreen rendering** is on by default too, written into that same first `settings.json` as `tui: "fullscreen"`, so Claude Code does not ask about it. To go back to the classic display, run `/tui default` in Claude Code; the choice is saved for every Environment.

## Sharing a folder of your computer

An Environment sees none of your computer's folders unless you share one with it:

```sh
habitat share add web ~/notes                 # read-only, at /workspace/notes
habitat share add web ~/data /data --rw       # at a path you choose; the agent can change it
habitat share add web ~/code/web --workspace  # the folder becomes the workspace (read-write; --ro for read-only)
habitat share list web
habitat share remove web /workspace/notes     # or: --workspace
habitat env rebuild web                       # a change takes effect with a new container
```

- **A change waits for a rebuild.** A share is mounted when the Environment's container is made, so adding or removing one changes nothing in a running Environment until `env rebuild`, which ends the sessions in it. `share list` shows what is mounted and what is waiting.
- **A folder as the workspace.** With `--workspace` the folder takes the place of the workspace Habitat keeps for the Environment, which stays stored and is used again when the share is removed. Use this for a project you also open in an editor on your computer: both sides see each other's changes at once.
- **Where a share can go.** A share inside the home directory, over a system directory or over one of Habitat's own is refused. `/workspace/<something>` always works.
- **What the agent can do with it.** It can read everything in a shared folder, and change it if the share is read-write. Share a project folder, not your home folder. Habitat warns about folders that usually hold keys or logins, and refuses those that would hand over control of Docker.
- **The folder must exist.** If it is gone when the Environment starts (an unplugged disk, for example), the Environment is `Failed` and says so. Put the folder back or remove the share, then `env start`.
- **Docker has to run on this computer.** With a Docker engine reached over the network (`ssh://`, `tcp://`), `share add` is refused, because the path would name a folder of that other computer.
- **If Docker does not answer**, Habitat says that it cannot tell what is mounted. A share you removed may then still be open to the agent until you rebuild.
- **Shares belong to this computer.** They are not part of the manifest. Deleting an Environment never touches a shared folder.
- **Permissions.** On Linux the Environment's user has user ID 1000. A folder owned by another user is readable only as far as its permissions allow others, and writable only if they do. On macOS Docker maps ownership for you, and the folder has to be one Docker is allowed to share (your home folder is, by default).

## Keys, tokens and settings: profiles

Tools in an Environment need your keys and logins: an SSH key GitHub knows, a `gh` login, an npm token. A **profile** keeps a set of them, files for the Environment's HOME and environment variables, so you can put them into Environments when you make them.

```sh
# From a template: what a common tool keeps, found on this computer
habitat profile templates                       # which there are, and what of each you have
habitat profile template show github            # what it would take; nothing is read
habitat profile create --template github        # shows the list and asks before reading

# From files and values you name
habitat profile create github --file ~/.ssh/id_ed25519 --file ~/.gitconfig --env GITHUB_TOKEN
habitat profile create npm --file ~/work/npmrc:.npmrc --env NPM_TOKEN=abc123

# Or from an Environment you set up by hand
habitat profile capture github --from web --path .ssh --path .config/gh --env GITHUB_TOKEN

# Use them
habitat env create api --profile github --profile npm   # or profiles: [github, npm] in the manifest
habitat profile apply github web                        # into an Environment that exists
habitat profile list
habitat profile show github                             # paths and names, never values
```

- **`--file`** takes a file or a folder (all of it). It goes to the same place under HOME as it is under your home folder; to put it elsewhere, write `SOURCE:PATH-IN-HOME`. **`--env KEY`** takes the value your shell has; `--env KEY=VALUE` gives one. The `habitat` command reads them on your computer and sends them on its standard input, not as arguments.
- **Templates** name what tools keep: `github`, `gitlab`, `aws`, `gcloud`, `npm`, `docker` and `kube` so far. They hold no content: what one names is read as `--file` and `--env` are, once you have seen the list and said yes (`--yes` to not be asked). Several can be combined, and `--file` and `--env` given with them take the place of what they take for the same path or name. A profile made without a name is named after its first template.
- **Nothing is read through a folder an Environment can change.** In a folder shared with `--rw` or as a writable workspace, an agent could put a link that leads to any file of your computer, such as a key. So `--file` and templates refuse a file whose way passes through such a folder, and a folder you name is read without them. In a folder you name, a link is followed only when it leads to a file in that folder; to take one that leads out, name it with `--file`. A file you name that is a link is shown with where it leads, and read once you have said yes.
- **Notes on what will not work as it is.** A file can be right on this computer and wrong in an Environment, which runs Linux. A profile made from a template says so when it can: `UseKeychain` in `.ssh/config` (ssh on Linux stops at it), sign-ins kept in the macOS Keychain (`gh`, `git`, `docker`), paths of this computer. Nothing is changed for you.
- **A profile is copied, not linked.** Each Environment can change what it got, and changing the profile later (`profile add`, `profile remove`) does not change Environments it was applied to. Apply it again to bring one up to date.
- **Nothing is overwritten silently.** If the Environment has one of the profile's files or variables with other content, `profile apply` changes nothing and lists them. Add `--force` to replace them.
- **Files go only into a running Environment.** A profile with only variables can be applied any time.
- **The agent can read all of it**, as the tools that use it must. Give each Environment only the profiles it needs.
- **Not for Claude.** Claude Code's login is shared by every Environment already (see [Signing in](#signing-in)). A profile cannot hold `.claude`, `.claude.json`, or variables starting with `CLAUDE_` or `ANTHROPIC_`.
- **Where they are kept.** In Habitat's database in its data volume, readable only by the Habitat service, not encrypted. `profile delete <name> --yes` removes one; Environments keep their copy.

An Environment's own variables can also be set directly. They reach the shells, commands and Claude Code sessions started afterwards; they are not set on the container, and not written to a file in HOME:

```sh
habitat env set web GITHUB_TOKEN          # the value this shell has
habitat env set web REGION=eu-west-1
habitat env vars web                      # names only
habitat env unset web REGION
```

## The manifest

An Environment is described by a manifest. `env create <name>` writes one from its options; `env create -f` takes one you wrote:

```yaml
name: web
description: the web site          # optional
image: habitat-base:dev            # optional; must be built on the Habitat base image
resources:                         # optional
  cpus: 2
  memory: 4g                       # a number with k, m or g
profiles: [github, npm]            # optional; applied when it is created, in order
agents:                            # optional
  - type: claude-code
    version: 2.1.332               # optional; the default version otherwise
    permissionMode: plan           # optional; passed as --permission-mode
    model: opus                    # optional; passed as --model
    args: ["--verbose"]            # optional; added after those
```

- These are all the fields supported so far. A manifest with another field is refused, so that a setting is never silently ignored.
- Habitat does not pull images yet. An image named in a manifest has to be on the computer already.
- Renaming an Environment is not supported yet.

## The Habitat service

```sh
habitat up                # start the Habitat container (any other command does this too)
habitat up --recreate     # replace it, to use a rebuilt habitat:dev image; Environments keep running
habitat down              # stop and remove it; the data volume is kept
habitat version           # the versions of the command and of the service
```

After a reboot of the computer, Docker starts the Habitat container, and Habitat starts the Environments that were running.

The command reads these environment variables:

| Variable | Default | Meaning |
|---|---|---|
| `HABITAT_IMAGE` | `habitat:dev` | Image of the Habitat container |
| `HABITAT_CONTAINER` | `habitat` | Name of the Habitat container |
| `HABITAT_VOLUME` | `habitat-data` | Name of the data volume |
| `HABITAT_DOCKER_SOCKET` | See below | Path of the Docker engine's socket on the Docker host |

The Docker socket is mounted into the Habitat container, and only there: never into an Environment. On Linux the default is the socket the `docker` command is using, so rootless Docker works. Elsewhere it is `/var/run/docker.sock`.

## When something is wrong

| What you see | What to do |
|---|---|
| An Environment is `Failed` | `habitat env list` shows the reason. Fix it, then `habitat env start <name>` |
| "the helper in the Environment does not answer" | `habitat env rebuild <name>` replaces the container and keeps workspace, HOME and tools |
| An Environment made with an older Habitat cannot run Claude Code, or its sessions have no name | `habitat env rebuild <name>` once |
| A share is listed as "not yet" mounted | `habitat env rebuild <name>` |
| An Environment is `Failed` after adding a share | The folder is missing, or Docker is not allowed to share it. `habitat share list <name>`, then put the folder back or remove the share, and `habitat env start <name>` |
| The command and the service "may be of different versions" | `habitat up --recreate` |
| Habitat cannot reach Docker from its container | Set `HABITAT_DOCKER_SOCKET` to the socket's path and run `habitat up --recreate` |
| Sessions are gone after a reboot | Sessions do not survive a reboot. A Claude Code conversation can be resumed: `habitat session start <name> --claude -- --continue` |
| `agent status` shows no login, or one that has expired | `habitat agent login` |

The service's log is the Habitat container's output: `docker logs habitat` (one JSON object per line).

Before Habitat changes the layout of its database for a new version, it keeps a copy of the old one next to it in the data volume (`metadata/habitat.db.schema-<number>`).

## Removing Habitat

```sh
habitat env delete <name> --yes      # for each Environment
habitat down
docker volume rm habitat-data        # all remaining data, including the Claude login and downloads
docker rmi habitat:dev habitat-base:dev
```

Folders of your computer that you shared are not touched by any of this.

## Command reference

`habitat help` prints the full list. In short:

| Command | What it does |
|---|---|
| `up [--recreate]`, `down`, `version` | The Habitat service |
| `env create <name> [--image I] [--cpus N] [--memory SIZE] [--description TEXT]` | Create and start an Environment |
| `env create -f <manifest.yaml>` | The same, from a manifest |
| `env list`, `env show <name>` | Look at Environments |
| `env start`, `env stop`, `env rebuild <name>` | Start, stop, or replace the container |
| `env delete <name> --yes` | Remove an Environment and its data |
| `env exec <name> [--timeout SECONDS] -- <command>` | Run one command and print its output |
| `env create <name> --profile P ...` | Create an Environment with profiles applied |
| `env vars <name>`, `env set <name> KEY[=VALUE]...`, `env unset <name> KEY...` | The Environment's own variables |
| `profile create <p> [--file PATH[:IN-HOME]]... [--env KEY[=VALUE]]...` | Keep files and variables as a profile |
| `profile create [<p>] --template T... [--yes]` | Make a profile from what a tool keeps, after showing it |
| `profile templates`, `profile template show <t>` | The templates, and what each finds on this computer |
| `profile add`, `profile remove <p> [--file ...] [--env ...]` | Change a profile |
| `profile capture <p> --from <env> [--path P]... [--env KEY]... [--all-env]` | Take them from an Environment |
| `profile list`, `profile show <p>`, `profile delete <p> --yes` | Look at and remove profiles |
| `profile apply <p> <env> [--force]` | Copy a profile into an Environment |
| `session start <env> [--claude] [--name NAME] [--detach] [-- <arguments>]` | Start a shell, a command, or Claude Code |
| `session list [--all] [<env>]` | List sessions |
| `session attach <env> <session>`, `session stop <env> <session>` | Return to a session, or end it |
| `session upgrade <env> <session>` | Move a Claude Code session to the version it should run, now |
| `agent install [<version>\|latest\|stable] [--default]` | Download and verify Claude Code |
| `agent list`, `agent default <version>`, `agent remove <version>` | Manage installed versions |
| `agent login`, `agent status`, `agent logout` | The Claude login shared by all Environments |
| `share add <env> <folder> [<path-in-env>] [--rw]` | Share a folder, read-only unless `--rw` |
| `share add <env> <folder> --workspace [--ro]` | Use a folder as the workspace |
| `share list <env>`, `share remove <env> <path-in-env> \| --workspace` | Look at and remove shares |

## Development

```sh
make all            # bin/habitat, the habitat:dev image and the habitat-base:dev image
make test           # unit tests
make test-linux     # the unit tests on Linux, in a container
make integration    # end-to-end test against the local Docker, with its own container and volume
make vet
```

After changing the service, run `make image` and then `habitat up --recreate`. After changing the base image, run `make base` and rebuild the Environments that should use it.
