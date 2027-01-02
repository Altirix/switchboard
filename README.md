# switchboard

[![CI](https://github.com/Altirix/switchboard/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Altirix/switchboard/actions/workflows/ci.yml?query=branch%3Amain)
[![CodeQL](https://github.com/Altirix/switchboard/actions/workflows/codeql.yml/badge.svg?branch=main)](https://github.com/Altirix/switchboard/actions/workflows/codeql.yml?query=branch%3Amain)
[![Coverage](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/Altirix/switchboard/badges/coverage.json)](docs/developer-guide.md#5-coverage)
[![Mutation score](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/Altirix/switchboard/badges/mutation.json)](docs/developer-guide.md#6-deep-checks)
[![Lighthouse performance](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/Altirix/switchboard/badges/lighthouse-performance.json)](docs/developer-guide.md#11-browser-checks)
[![Lighthouse accessibility](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/Altirix/switchboard/badges/lighthouse-accessibility.json)](docs/developer-guide.md#11-browser-checks)
[![Release](https://img.shields.io/github/v/release/Altirix/switchboard?include_prereleases&sort=semver)](https://github.com/Altirix/switchboard/releases)
[![Go](https://img.shields.io/github/go-mod/go-version/Altirix/switchboard)](go.mod)
[![NixOS module](https://img.shields.io/badge/NixOS-module-5277C3?logo=nixos&logoColor=white)](docs/nixos.md)
[![License](https://img.shields.io/badge/license-PolyForm%20Noncommercial%201.0.0-blue)](LICENSE)

One MCP address for many agents. Each agent session gets its own server process, workspace and git branch.

<p align="center">
  <img src="docs/screenshots/phone-overview.png" width="190" alt="The overview: sessions, projects and kinds of a host.">
  <img src="docs/screenshots/phone-sessions.png" width="190" alt="The live sessions, with their branch, state and idle time.">
  <img src="docs/screenshots/phone-session.png" width="190" alt="One session, with its tool calls and the end and restart buttons.">
  <img src="docs/screenshots/phone-project.png" width="190" alt="A project in dark mode, with its MCP address to copy.">
</p>

Switchboard is an MCP gateway for servers that agents cannot safely share. Examples are a reverse engineering tool with one open project, or a CAD tool with one open board. Switchboard starts one copy of the server for each agent session. Each copy works in its own directory, on its own git branch. Many agents can then work on one project at once, and each claims the parts it changes.

A web portal shows the sessions, projects, samples, units, branches and resource use. The owner can end, restart or drain sessions there.

Status: version 0.2. The [gateway status](docs/gateway.md#1-status) lists what is done and what is not.

## Use it

The owner gives you the MCP address of a project, such as `https://mcp.example.org/firmware/mcp`. Add it to your MCP client as a Streamable HTTP server. In Claude Code:

```bash
claude mcp add --transport http firmware https://mcp.example.org/firmware/mcp
```

Then use the server's tools as usual. Your session gets its own copy of the server and its own branch. Switchboard adds a few tools of its own:

| Tool | What it does |
|---|---|
| `workspace_status` | Shows your branch, your changes and your workspace |
| `workspace_save` | Commits your work. The relay then pushes the branch through the gate. |
| `workspace_checkout` | Moves your session to another branch |
| `workspace_restart` | Restarts the server, and keeps the workspace |
| `list_units`, `claim_unit`, `release_unit` | Shows which parts of the project are free, and claims or frees one |
| `plan_units` | Lets the lead plan units, and keep a unit for one client |
| `unit_submit` | Runs the project's checks, pushes your work, and marks a unit as ready for review |
| `request_change`, `list_changes`, `resolve_change`, `sync_shared` | Asks the owner of a shared part, such as an interface, for a change, and takes its new version |
| `samples_list` | Lists the project's samples, which are read-only |
| `cache_lookup`, `cache_build` | Finds the analysis of a sample, made one time for the whole project |

Add `?branch=agent/<name>` to the address to start on a branch of your choice. Only one session can write to a branch at a time.

## Run it

Switchboard runs on NixOS. Add the flake, turn on the gateway, and name the servers it runs:

```nix
services.switchboard.gateway = {
  enable = true;
  settings.kinds.firmware = {
    capabilities = [ "workspace" "relay" ];
    workspace = "git";
    projects = true;
    server.command = [ (lib.getExe pkgs.my-mcp-server) "--root" "{workspace}" ];
  };
};
```

Then add projects from the portal, with no deploy. The [NixOS module](docs/nixos.md) guide has the full setup, the relay and the secrets. The [gateway](docs/gateway.md) guide has every option of the config.

## Build on it

The [developer guide](docs/developer-guide.md) explains how Switchboard is built. It shows the layout, how to run the tests, and how to make a release. Read [Contributing](CONTRIBUTING.md) before you send a change.

### Checks on every change

Each pull request must pass these checks before it merges. The badges at the top show the latest results on `main`.

| Check | What it guards |
|---|---|
| Unit tests with coverage | At least 91.8% of statements must run, and 80% of the lines a change adds. All tests run with the race detector. |
| Lint | Strict Go lint: a complexity limit, checked errors, and no I/O in pure packages |
| Dead code and vulnerabilities | No unused code, and no dependency with a known vulnerability |
| End-to-end tests | The portal runs in a real browser, with an accessibility check in light and dark |
| Audits | Nix lint, workflow security, a secret scan, and the known vulnerabilities of every dependency |
| Docs and design map | Short sentences, working links, and each portal screen matched to its design board |
| Security scan | CodeQL looks for security problems on each change and every week |

A release also runs mutation testing, fuzzing, stress runs and a load run. It also runs the benchmark gate, Lighthouse and the NixOS VM test. [CI](docs/developer-guide.md#8-ci) has the commands and the limits.

## Why Switchboard

| | |
|---|---|
| **One address** | Agents connect to one MCP address for each project. Switchboard starts and stops the server copies. |
| **No shared state** | Each session has its own process, directory and home. One agent cannot break the open project of another. |
| **Git for each agent** | Each session works on its own branch. Work is committed and pushed when the session ends, even when it is idle. |
| **Keys stay away** | The deploy keys live on the relay's host. The gateway's host never holds them. |

## Features

### Sessions

- **One process for each session.** The server starts on the first call that needs it. It ends after an idle time, or when the client ends the session.
- **Limits.** Each project has a session limit, and the host has a memory budget. Each client that the edge names can have a limit too. At a limit, a new session can end the session that is idle longest.
- **Crash recovery.** The gateway finds a crashed server, and `workspace_restart` starts it again. After a gateway restart, the work of each old session is committed and pushed.
- **Live view.** The portal shows each session's client, branch, state, idle time and last tool calls. End it with a WIP push, or restart it.
- **Views.** A kind can name a display, such as noVNC for a browser. You can then watch an agent work. Each session can have a display of its own. A `render` view shows images of each commit, such as board sheets, with a diff to the base branch.

<p align="center">
  <img src="docs/screenshots/sessions.png" width="400" alt="The sessions list">
  <img src="docs/screenshots/session.png" width="400" alt="One session with its tool calls">
  <img src="docs/screenshots/view.png" width="400" alt="The display of a kind with a vnc view">
  <img src="docs/screenshots/render.png" width="400" alt="The images of a commit from a render view">
</p>

### Projects and kinds

- **Kinds in Nix.** A kind is one type of MCP server: its command, its environment, and the capabilities it uses.
- **Projects as data.** Add a project from the portal, with a repository and a base branch. It is live at once, with no deploy.
- **Capabilities.** A kind turns on only what it needs: `workspace`, `relay`, `units`, `shared`, `records`, `store`, `cache`, `sidecars` or `view`.

<p align="center">
  <img src="docs/screenshots/new-project.png" width="400" alt="The new project form">
  <img src="docs/screenshots/kinds.png" width="400" alt="The kinds from the Nix config">
</p>

### Git

- **A branch for each session.** A `git` workspace is a clone on a branch of its own. A `scratch` workspace is an empty directory, deleted at the end.
- **Push through a gate.** The relay pushes each branch to the remote. The gate refuses protected branches, files outside a claim, and samples.
- **Nothing is lost.** When a session ends, its work becomes a WIP commit and is pushed. A failed push parks the session for the owner, for 7 days by default.
- **Branches page.** The portal lists each project's branches, ahead and behind the base branch, with a GitHub compare link. Old branches are marked.
- **Deploy keys.** The relay can make a key for each project. The portal shows it, and "Check access" tests it against the remote.

### Units and claims

- **Split the work.** A unit is a part of the project, such as one board or one sample. An agent claims a unit before it changes it.
- **Claim on touch.** A change to a free unit claims it. A change to a unit that another session holds fails, and names the holder.
- **Ranges of addresses.** A unit can cover spans such as `0x08004000-0x08008000`. The smallest span that holds an address owns it.
- **A lead.** One session can plan the units with `plan_units`. Workers submit a unit with `unit_submit`, and the owner reviews it.
- **Shared units.** A unit can have an owner. Others ask for a change to it, and the owner resolves the request in the portal.
- **Records.** Tool results become records for each address. The lead merges them with `reduce_records`, and the owner picks a winner for each conflict.

<p align="center">
  <img src="docs/screenshots/units.png" width="400" alt="The units and their claims">
</p>

### Samples

- **A sample store.** Upload binaries and assets in the portal. Each project sees its samples as read-only files.
- **Out of git.** The gate refuses a push that holds a sample, so large files never reach the repository.
- **Analysis cache.** A kind can build one analysis of each sample, which every session then reads.
- **Evidence.** For each sample, the portal shows the merged records and the saved files. You can download each file.

<p align="center">
  <img src="docs/screenshots/samples.png" width="400" alt="The samples of a project">
  <img src="docs/screenshots/sample.png" width="400" alt="One sample">
</p>

### Operations

- **Drain.** Before a host reset, drain it. New sessions are refused, and each live session saves and pushes its work.
- **Drain one project.** Drain a single project, and leave the rest of the host running.
- **Several hosts.** One portal, the hub, can show the gateways of other hosts. The Hosts page lists their state. You can add, change and remove hosts there.
- **Endpoints.** The Endpoints page lists every MCP endpoint that your probe checks, from your metrics store.
- **Audit log.** Each owner action and each session start and end is recorded, with who did it.
- **Resources.** The portal shows the memory and CPU of each project against its caps. A chart shows the last 24 hours.
- **Runner.** Each server and sidecar can run in a systemd unit of its own, with its own user. Nix caps its limits, and the owner can set lower ones in the portal.
- **Light and dark.** The portal follows the system setting, and works on a phone.

<p align="center">
  <img src="docs/screenshots/drain.png" width="400" alt="The drain page">
  <img src="docs/screenshots/audit.png" width="400" alt="The audit log">
  <img src="docs/screenshots/resources.png" width="400" alt="Memory and CPU of each project, with a 24 hour chart">
  <img src="docs/screenshots/hosts.png" width="400" alt="The Hosts page of the hub">
  <img src="docs/screenshots/endpoints.png" width="400" alt="The Endpoints page">
</p>

## Servers it can run

Switchboard runs any MCP server that speaks stdio. It starts the server from an absolute command, in the session's work directory.

| Server | Fit |
|---|---|
| A stdio server with one open project or file | Good. This is what Switchboard is for. Use `workspace = "git"`, plus `units` to split the work. |
| A stdio server that writes files or keeps global state | Good. Use `workspace = "scratch"`, so each session has its own directory. |
| A stdio server that already isolates each client | It works, but is not needed. The Playwright MCP server with `--isolated` is an example. |
| A server that speaks only Streamable HTTP or SSE | Not in this version. The gateway speaks stdio to its servers. |
| A server that needs a second process for each session, such as an engine on a socket | Good. Use `sidecars`, so each session gets its own engine. |
| A server with a display to show in the portal | Good. Use `view` with the `vnc` type for a live display, or `render` for images of each commit. |

## Good to know

| Topic | What to expect |
|---|---|
| Trust | Without the runner, each server runs as the gateway's user. Turn on the runner to give each server its own user and unit. See [NixOS module](docs/nixos.md#4-the-runner). |
| Sign in | The portal has no login of its own. Put it behind a proxy with single sign-on. |
| Hosts | One gateway's portal can show several hosts: it is the hub. See [gateway.md](docs/gateway.md#101-several-hosts-the-hub). |
| NixOS only | The project ships a NixOS module. There is no container image. |

## How it works

The gateway speaks Streamable HTTP to the clients and stdio to the servers. It keeps a session table, starts a server for each session, and adds its own tools to the server's list. The relay runs on the host with the deploy keys. It pulls each branch from the gateway, checks it with the gate, and pushes it. The [design](docs/design.md) explains the capabilities, the git design, claims and security.

## Documents

| Document | Question it answers |
|---|---|
| [Design](docs/design.md) | How is the gateway built? What are its capabilities, git design, claims and security? |
| [Gateway](docs/gateway.md) | How do I run the gateway today? What does it do, and what is not done yet? |
| [Relay](docs/relay.md) | How do session branches reach the remote? How do I run the relay? |
| [Edge](docs/edge.md) | How do I put MCP servers outside Switchboard behind one address, with one log? |
| [NixOS module](docs/nixos.md) | How do I run the gateway and the relay on NixOS? |
| [Portal](docs/portal.md) | What does each portal screen show, and how does the owner use it? |
| [Screenshots](docs/screenshots) | All portal pages, made with `make screenshots` from the demo data |
| [Design map](design/README.md) | Which board on the design canvas belongs to which screen, and how is that checked? |
| [Release notes](docs/releases) | What did each release add, change and fix? |
| [Developer guide](docs/developer-guide.md) | How do I build, test and release it? Which checks run, and when? |
| [Testing rulebook](docs/testing.md) | How must a test be written? What may it check? |
| [Contributing](CONTRIBUTING.md) | What does a change need before review? |

## Layout

| Path | Content |
|---|---|
| `cmd/switchboard` | The one binary, with the `gateway`, `runner` and `relay` sub-commands. |
| `internal/` | The product code: `gateway`, `child` (the stdio bridge), `jsonrpc`, `gate`, `relay`, `portal`, `store`, `units`, and the capabilities in `cap/`. `testmcp` is a fake server for tests. |
| `ci/` | The check programs that CI runs |
| `tools/` | The pinned versions of the check tools |
| `nix/` | The Nix package, the NixOS module and its VM test |
| `docs/` | Design records and the developer guide |
| `design/` | Design map for the portal |

## Licence

Switchboard uses the [PolyForm Noncommercial License 1.0.0](LICENSE). You can use, change and share it for any noncommercial purpose. Commercial use needs a separate licence from the owner.

The portal includes the font Pragmasevka, under the SIL Open Font License 1.1. Its licence text is in [`internal/portal/static/fonts`](internal/portal/static/fonts).
