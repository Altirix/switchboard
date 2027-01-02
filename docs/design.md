# Switchboard: design

Status: proposal. No code exists. This document is the design only.

Switchboard lets several AI agents work on one project at the same time. It gives each MCP session its own
process, its own checkout on its own git branch, and a claim on one unit of work. The portal lets the owner manage
samples and sessions in a browser. The first two adapters are REA (reverse engineering) and KiCad (PCB design).

All values of a real lab (names, domains, addresses) stay out of this file and out of the package.
Examples use `example.com` and `192.0.2.0/24`. Lab wiring belongs in the repo that deploys the package
(nix-config in the current setup).

## 1. Goals and non-goals

### Goals

| # | Goal |
|---|------|
| G1 | Several agents work on one project at once, in REA and in KiCad. |
| G2 | Each MCP session has its own server process and its own workspace on its own git branch (or joins an existing branch). |
| G3 | Work lives on GitHub branches. Pushes go through the existing push gate: no main, no force, no delete. Main changes by pull request. |
| G4 | On idle timeout the gateway makes a WIP commit, pushes it, and cleans up. |
| G5 | Samples (firmware, binaries, maybe proprietary or large) never go to GitHub. The owner manages them in a portal. Sessions read them, never write them. |
| G6 | A read-only analysis cache, keyed by sample hash, so only the first session pays for Ghidra analysis. |
| G7 | A work unit model: a session claims a unit (a board, a sample, a region). The gateway enforces the claim. Shared state between units has an explicit owner and a change process. |
| G8 | One gateway, one portal, one git design, one store layout and one resource model for both types. Type-specific parts are small adapters. |
| G9 | The portal lists and ends sessions, shows branches and evidence, shows resource use, and breaks claims. It sits behind the edge sign-in. |
| G10 | The generic code (Go, NixOS module, tests) lives in this repo, Altirix/switchboard. MCP server packages stay in nix-packages. Lab wiring lives in nix-config. |
| G11 | Setup is declared, user data is not. Everything a deploy sets up is in Nix. Everything the owner makes while using it (projects and their files) is data in the state folder. The portal never changes setup. |

### Non-goals

- No new MCP server for REA or KiCad. The gateway wraps the existing ones.
- No live co-editing of one file by two sessions. Two sessions never hold the same PCB file.
- No CI, no merge bot and no code review. Pull requests are merged by the owner on GitHub.
- No multi-tenant hosting. One owner, a few clients, one lab.
- No Git LFS. Large files are samples or assets and stay outside git.
- No new edge. The edge still enforces each path, and the hub only answers its key check (section 12.3). A scope
  profile can open a path of a server outside Switchboard through that check. The gateway trusts only what the edge
  and the router let in.

## 2. What exists today

The design builds on the current code. Paths are in nix-config unless marked.

| Area | Today | File |
|------|-------|------|
| REA sessions | supergateway starts one REA stdio process per MCP session. Idle sessions end after 30 min. | `modules/services/mcp/servers/rea.nix`, `config/rea-gateway.json` |
| REA per-project config | One gateway per project, static `cwd` and `env`. One `-cli` server beside it. | `config/rea-gateway-project.json` |
| REA files | `samples/` (nginx uploads), `shared/evidence/<branch>__<agent>.json`, `scratch/<agent>`, `home/`. | `servers/rea.nix`, `config/rea-nginx.conf` |
| REA isolation | One user per project (`rea-<project>`). `TemporaryFileSystem` hides other projects. One `rea.slice` with `MemoryMax` 75% of the VM. No session cap. | `servers/rea.nix` |
| REA VM | No egress, no secrets. Router drops everything it opens. Root is reset from a snapshot. `/var/lib/rea` is a separate volume. | `hosts/virtual/rea/default.nix`, `modules/services/mcp/README.md` |
| REA analysis | Snapshots hold evidence records, not a Ghidra database. Each session pays about 90 s of analysis. | `modules/services/mcp/README.md` (Projects and sharing) |
| REA protocol quirk | The bundled SDK also speaks the stateless 2026-07-28 protocol. supergateway then gives no session. A package patch turns it off. | `rea/rea.nix` (nix-packages, `postInstall`) |
| KiCad servers | One KiCad MCP Pro and one headless `kicad-cli api-server` per project, shared by all agents. One selected board per project. | `servers/kicad.nix`, `kicad/kicad-mcp-pro-headless.patch` (nix-packages) |
| KiCad git | The server's git has no key. Two sockets (upload-pack, receive-pack) run git as the project's sync user with the deploy key. | `servers/kicad.nix` |
| Push gate | A bare repo. `pre-receive` refuses protected branches, non-branch refs and deletes, and pushes on to GitHub inside the same push. | `scripts/kicad-push-gate.sh` |
| KiCad steps | After each call the server commits the repo state to `refs/kicad-mcp/steps` through its own index. Never pushed. | `modules/services/mcp/README.md` (KiCad) |
| KiCad shell | `shell_run`, `file_write` and `file_edit` reach the whole repo as the project user, with internet egress. | `kicad/kicad-mcp-pro-workspace.patch` |
| Edge | `mcp` site: bearer token per client, access log names the client, agentgateway audits tool calls and denies listed tools. | nix-config edge host `services.nix` (`mcp` site), `modules/services/web` |
| Edge sign-in | `sso` sites: OIDC sign-in through oauth2-proxy. The upstream gets `X-Forwarded-User`. | `modules/services/sso/README.md` |
| Header trust | Paperless, InvenTree and Open WebUI accept `X-Forwarded-User` only from `trustedProxies`. | `modules/services/paperless/default.nix` |
| Packaging | agentgateway (binary), supergateway (npm), REA (npm), KiCad MCP Pro (patches), delegate-mcp and fdfdb (Python with the `mcp` SDK). Balance has a generic NixOS module and a VM test. | `web/agentgateway.nix`, `mcp/supergateway.nix`, `rea/rea.nix`, `kicad/`, `balance/` (nix-packages) |
| Tests | NixOS VM tests for REA and the MCP VMs. | `tests/rea.nix`, `tests/mcp.nix`, `tests/mcp-call.py` |

Limits this design removes:

1. KiCad: one selected board and one headless KiCad per project, shared by every agent.
2. REA: `cwd` and `env` are static per project, so a session cannot get its own checkout.
3. REA: evidence is a flat shared directory. Names and annotations die with the session unless an agent exports them.
4. REA: samples are uploaded through nginx with the same token as the agents. Any token holder can delete them.
5. Both: no session cap, no view of who runs what, no way to end one session.

## 3. What is unified and what is not

### Unified (one implementation)

| Part | One design for both types |
|------|---------------------------|
| Gateway | One MCP front end: sessions, routing, injected tools, idle handling. |
| Portal | One web UI and one API. |
| Git | One bare cache per project, one clone per session, one push gate, one branch naming scheme. |
| Store | One layout for samples and assets, one cache layout. |
| Resources | One admission model: reservations against a slice, caps per project, eviction rules. |
| Units | One claim model: units, leases, dependencies, shared-state owners, change requests. |
| Injected tools | `workspace_*`, `list_units`, `claim_unit`, and so on, the same for both types. |

### Type adapters (small, per type)

An adapter is a Go package behind one interface. It answers six questions.

| Adapter question | REA | KiCad |
|------------------|-----|-------|
| Server command and env for a session | `rea mcp`, `HOME` and `cwd` in the session dir, Ghidra heap. | `kicad-mcp-pro` plus a per-session `kicad-cli api-server` and its socket. |
| Unit discovery (default units) | One unit per sample. | One unit per board (`.kicad_pcb` with its project and root schematic). |
| Finer units | Address range or function set inside one sample. | One schematic sheet. |
| What a claim covers on disk | `notes/<sample>/` of the claimed region, `evidence/<session>.json`. | The claimed board files, plus the interface and library files the unit owns. |
| Shared state and reducer | Names, types and annotations per sample. A reducer merges records. | Interface files, libraries, design rules. No automatic merge: owner and change requests. |
| Claim checks on tool arguments | `set_addresses_names`, `annotate_native_function`: address inside the claim. | `kicad_set_project`, `sch_*`, `file_write`, `file_edit`: path inside the claim. |

### Not unifiable

| Difference | Why it stays separate |
|------------|----------------------|
| Trust and VM | REA runs the samples it analyses. Its VM has no egress, no keys, and a reset root. KiCad's VM holds deploy keys and has egress to known APIs. So there are two gateway instances, one per VM, and two git shapes (section 8). |
| Process model | REA is one stdio JVM-based process per session. KiCad needs two processes per session (MCP Pro and a headless KiCad on a socket). |
| Merge semantics | REA evidence is JSON records. A reducer can merge them. KiCad files are s-expressions with coordinates and UUIDs. Automatic merge breaks boards, so the answer is exclusive ownership. |
| Claim granularity | KiCad claims are file paths. REA claims are address ranges inside a file that never changes. |
| Analysis cache | Only REA has one. KiCad has nothing equivalent (libraries are already read-only store paths). |
| Asset need | REA needs samples. KiCad needs samples only for optional assets (datasheets, STEP files) that do not belong in git. |
| Tool arguments | The claim check reads different tool names and argument shapes. |

### Modular core: capabilities, not types (decided by the owner)

The gateway must be reusable for any MCP server that needs one process or one workspace per session, not only REA and
KiCad. So the core is a set of capabilities. A project turns on only the ones it needs. REA and KiCad are the first
two users, not special cases.

| Capability | What it gives | Needs | REA | KiCad | Plain single-tenant server |
|------------|---------------|-------|-----|-------|----------------------------|
| `transport` (always on) | MCP front end, a session id per client, one process per session started at first call, idle end, caps and eviction | Nothing | Yes | Yes | Yes |
| `workspace` | A directory per session: `none`, `scratch` (empty, deleted at end) or `git` (clone with alternates, 5.3) | `transport` | `git` | `git` | `scratch` or `none` |
| `sidecars` | More processes per session, started before the server, with a socket or port passed in its env | `transport` | No | Yes (headless KiCad) | Optional |
| `relay` | Branch push through the gate, WIP push on idle, pull relay (8.4) | `workspace = git` | Yes | Yes | No |
| `units` | Units, claims, leases, lead role, injected `list_units`, `claim_unit`, `release_unit` | `workspace = git` | Yes | Yes | No |
| `shared` | Shared-state owners, `request_change`, stale marks, an optional reducer | `units` | Reducer | Owners only | No |
| `store` | Content-addressed samples and assets, read-only views per project | `transport` | Yes | Optional (datasheets, STEP) | Optional |
| `cache` | Results keyed by input hash, shared between sessions | `store` | Yes (Ghidra) | No | No |
| `view` | A view in the portal: `vnc` (embed a display) or `render` (images per commit, 12.6) | `transport`, `relay` for `render` | No | `render` | `vnc` for a display |

Rules for the modules:

1. Each capability is its own Go package with its own tests. The core imports none of them. Each one registers its
   injected tools, its portal pages and its database tables.
2. A project names its capabilities in Nix. The module refuses a project whose capabilities lack a dependency in the
   table above.
3. An adapter is mostly data, set in Nix: the server command and env templates (`{workspace}`, `{session}`,
   `{sidecar.<name>.socket}`), sidecar commands, unit discovery globs, and claim checks as declarative rules (tool
   name, argument path, kind: `path` or `range`). Go code is only for family logic that data cannot say: the records reducer (14d),
   or a unit discovery that must parse files.
4. A new user of the gateway needs no Go change if the declarative adapter is enough. Example: a stdio MCP server that
   holds global state gets `transport` and `workspace = scratch`, and nothing else.
5. The portal shows only the pages of the capabilities a project uses.
6. Main makes the state that the capabilities share, once for each gateway, in package `internal/cap/services`. It
   gives that state to each capability's factory and to the portal. No capability keeps a global value.
7. The core carries the relay's reports, and the relay capability keeps what they say (`gateway.RelayBook`). The core
   keeps only the relay API, the outbox and the policy hooks.

Where it can be reused in this lab (candidates, none planned yet):

| Server | Today | Fit |
|--------|-------|-----|
| playwright (both browsers) | One browser, a fresh context per client (`--isolated`) | Not needed. It already isolates sessions. Use `transport` only if a session ever needs its own browser process or a kept profile. |
| memory | One file per namespace (separate work) | Not needed while namespaces are fixed. `transport` with `workspace = scratch` would give per-session graphs if wanted. |
| Any single-tenant stdio server added later | Shared by all clients | `transport`, plus `workspace` if it writes files. |

## 4. Architecture

```mermaid
flowchart LR
  agent["Agents (several)"] -->|"HTTPS, Bearer token<br/>Mcp-Session-Id"| edge
  owner["Owner (browser)"] -->|"HTTPS, SSO sign-in"| edge
  subgraph edge["The edge"]
    nginx["nginx<br/>token check or sso check"] --> ag["agentgateway<br/>audit, tool deny"]
  end
  ag -->|"tunnel, router rule<br/>MCP listener"| gw
  nginx -->|"tunnel, router rule<br/>X-Forwarded-User"| portal
  subgraph vm["Project VM (one gateway per VM)"]
    gw["gateway<br/>MCP listener"] --> mgr["session manager<br/>claims, leases, units"]
    portal["portal<br/>web UI and API listener"] --> mgr
    mgr -->|"spawn(project, id, claim)"| runner["session runner (root, tiny)<br/>transient systemd units"]
    runner --> s1["session A<br/>clone on branch A<br/>server process"]
    runner --> s2["session B<br/>clone on branch B<br/>server process"]
    cache[("bare cache per project")] -.->|"alternates, read-only"| s1
    cache -.-> s2
    store[("sample store<br/>sha256, read-only to sessions")] -.->|"ro bind mount"| s1
    store -.-> s2
    acache[("analysis cache<br/>per sample hash")] -.->|"ro"| s1
    mgr --> db[("state: sqlite, audit log")]
    portal --> store
  end
  subgraph keyvm["Key-holding VM (sync user, deploy keys)"]
    relay["git relay"] --> gate["push gate<br/>no main, no force, no delete"]
  end
  mgr <-->|"relay pulls over the API"| relay
  gate -->|"ssh, deploy key"| gh["GitHub: project repo<br/>branches, pull requests"]
  gh -->|"fetch main"| relay
```

### Components

| Component | Runs as | Job |
|-----------|---------|-----|
| `switchboard-gateway` | Own unprivileged user | MCP front end (Streamable HTTP), session table, tool injection, idle timers. |
| session manager | Same process | Units, claims, leases, admission control, state in SQLite. |
| `switchboard-portal` | Same process, second listener | Web UI and JSON API for the owner. |
| `switchboard-runner` | root, no network | Creates the transient units for sessions. Takes only validated requests. |
| git relay | The sync user (key holder) | Moves refs between the project's cache, the push gate and GitHub. |
| adapters | Compiled in | REA and KiCad specifics (section 3). |

One binary, with the roles `gateway`, `runner`, `relay` and `edge` (0.10), chosen by sub-command. This keeps packaging
simple. The edge serves MCP servers outside Switchboard, which agentgateway did before. See edge.md.

## 5. Session lifecycle

### 5.1 Steps

1. The client sends `initialize` to `/<project>/mcp`. The gateway answers itself. It picks a stateful protocol version
   (2025-era) and never the stateless one. It returns a new `Mcp-Session-Id`. The capabilities come from a probe of the
   child done once at gateway start. No process exists yet.
2. The client sends `tools/list`. The gateway returns the child's cached list plus the injected tools (section 6.4).
3. The agent may call `workspace_checkout` (section 5.2) and `claim_unit` (section 9). Both are optional.
4. The first call that needs the server (any tool that is not injected) triggers `bind`:
   1. Admission control reserves memory (section 11). On failure the call returns an error with the holders.
   2. The manager chooses the branch (section 5.2) and the unit (claim on touch, section 9.4).
   3. The relay or the local cache fetches the branch if it exists on GitHub.
   4. The manager creates the session workspace from the bare cache (section 8.2).
   5. The runner starts the server process in a transient unit with `cwd` and env set for this session.
   6. The gateway replays the client's `initialize` and `initialized` to the child and drops the replies.
   7. The gateway forwards the call.
5. Later calls go to the same child. The gateway tracks the last activity time. A running call is not idle.
6. The session ends in one of five ways: client `DELETE`, idle timeout, owner action in the portal, claim break,
   or crash. All go through the same end path (section 5.5).

### 5.2 Branch selection

MCP has no connect-time parameters. Three ways to choose a branch:

| Option | How | For | Against |
|--------|-----|-----|---------|
| A. Tool call | Agent calls `workspace_checkout(branch, create, base)` before other tools. | Works with every client and every URL. The agent can switch later. Easy to explain in a prompt. | Needs the agent to call it. Needs a fallback when it does not. |
| B. URL path or query | `/<project>/mcp?branch=feature-x` or `/<project>/b/<branch>/mcp`. | Fixed before the session starts. Good for scripted agents. Visible in the edge log. | One config entry per branch. Clients cache config. Branch names with `/` need escaping. Edge proxies may drop queries (must be tested). |
| C. Default only | Branch `agent/<session-id>`, created on first use. | Zero effort. Always safe. | Hides the intent. Many throwaway branches. |

Recommendation: C as the default, A as the main control, B as an optional query parameter.

1. With no hint, the session works on `agent/<client>-<short-id>`. `<client>` comes from `clientInfo.name`
   (or an edge header, section 12). The branch starts from the project's default branch.
2. `workspace_checkout(branch, create=true, base=<ref>)` selects a branch before bind. After bind it fails with a clear
   message. `restart=true` ends the child and binds again. The agent is warned that its open target is lost.
3. `?branch=<name>` in the URL acts like an early `workspace_checkout`. It is a convenience. Nothing depends on it.
4. The gateway never accepts `main` or a protected branch for writing. A session may read `main` as a base.

Joining an existing branch:

| Case | Result |
|------|--------|
| Branch has no live writer | The session takes it. A lease records one writer per branch. |
| Branch has a live writer | The new session gets a derived branch `<branch>+<short-id>` from its tip. The agent merges by pull request or by `git merge` later. |
| Read-only join | `workspace_checkout(branch, readonly=true)` gives a detached, read-only clone. Many readers are allowed. |

One live writer per branch avoids races inside one clone. It matches how claims work (section 9).

### 5.3 Workspace: clone with alternates, not a shared worktree (decided)

The owner asked for git worktrees. A real `git worktree` shares one object store, one `refs/` and one `config` with its
cache. KiCad MCP Pro has `shell_run` and `file_write`, and REA runs samples as the project user. One compromised or
careless session could then rewrite refs, hooks or objects for every other session.

Decision (owner): each session gets its own clone made with `git clone --shared`-style alternates:

| Choice | Worktree | Clone with alternates (recommended) |
|--------|----------|-------------------------------------|
| Disk cost | Smallest | Small. Objects are read from the cache. New objects stay in the session. |
| Isolation | Shares refs, config and hooks with the cache | Own refs and config. Cache is read-only to the session. |
| Cache gc | Safe | Needs care: the cache must not prune objects a live session uses. Gateway disables `gc.auto` on the cache and prunes only when no session is live. |
| Crash cleanup | `git worktree prune` | `rm -r` of one directory |
| Looks like | A worktree | A folder of files to the agent. The git directory is kept apart (below). |

Hardening for both: `core.hooksPath=/dev/null`, `core.fsmonitor=false`, `protocol.allow=never` with only the needed
transports, as in `servers/kicad.nix` (`gitGuard`). The cache's config is bind-mounted read-only, as the KiCad unit
does with `.git/config` today. Plain worktrees stay possible as an option for trusted agents without a shell.

The git directory of a session clone is not in the work tree (decided after an audit). The gateway runs `git add`,
`commit` and `status` as its own user. A `.git` that the session can write would control those commands. A
`filter.<name>.clean` entry runs a command. A `core.worktree` entry commits files from outside the session. So:

1. The clone is made with `--separate-git-dir`. The git directory is `<state>/projects/<p>/private/<id>/git`.
2. The gateway deletes the `.git` file that clone writes in the work tree. The session sees files, not a repository.
3. Every gateway command in the clone sets `GIT_DIR` and `GIT_WORK_TREE`. Git then takes no `.git` in the work tree for the repository of the session. A save also starts no git in a repository that the session makes in a folder.
4. Before each command, the gateway checks that both folders are real folders, not symbolic links.
5. The private directory is outside `sessions/<id>`, so the session unit does not see it (section 13.1).

An agent that needs history reads it through the gateway's tools, not through git. A later runner may mount the git
directory read-only into the unit. The agent never gets write access to it.

### 5.4 Idle handling

| Timer | Default | Action |
|-------|---------|--------|
| Warn | 25 min idle | Next response carries a notice. Portal shows "idle". |
| Idle timeout | 30 min (as today) | End path (5.5) with WIP push. |
| Hard max age | none by default | Optional. Ends the session even when active. |
| Call timeout | 1 h (as at the edge) | A call longer than this is cancelled. |

Idle means no JSON-RPC request and no running call. An open GET stream does not count as activity.

### 5.5 End path (idle, DELETE, portal, claim break)

1. Mark the session `ending`. Refuse new calls with a clear error.
2. Send SIGTERM to the server. Wait up to 10 s. Then SIGKILL (same as KiCad's `shell_cancel`).
3. Adapter hook `before_commit`: KiCad saves nothing more (the server already saves after each call). REA writes its
   last evidence export if the child can still do it (best effort, the gateway also calls the adapter's export step when the
   child is alive).
4. WIP commit: `git add -A` with the project's ignore rules. Message `WIP: session <handle> (<reason>)`. Trailers
   record the session's handle, client name and unit. Skipped when the tree is clean.
5. Push the branch through the push gate (section 8). Wait for the relay's ack.
6. On success: release claims, delete the session directory, stop the units, write the audit entry.
7. On failure: state `parked`. Keep the directory. Retry with back-off. The portal shows a red flag and a retry
   button. Claims are released after 24 h even when parked, but the directory stays until pushed or the owner discards it.

`end_without_push` is a portal option for broken sessions. It needs a confirm and an audit entry.

### 5.6 Crash recovery

The session record and the parked record of each session are in the state store, `<state>/state.db`. The file
`workspace.json` is in the private directory, `<state>/projects/<p>/private/<id>`. Both are on the persistent volume.
The session cannot write to either. Recovery reads only these, and it checks the saved branch with the rules of
`workspace_checkout`. A saved branch that is protected or outside `agent/` parks the session.

1. Gateway restart: the manager scans the session directories. A session without a live unit is `orphaned`.
2. Orphaned sessions run the end path (5.5, steps 3 to 7, skipping the SIGTERM). With the runner, the gateway first waits
   until the runner has stopped their units. Their MCP session ids are dead.
3. A client that sends a dead `Mcp-Session-Id` gets HTTP 404. The MCP spec tells it to initialize again. The new session
   can rejoin the old branch with `workspace_checkout(<branch>)`. The old WIP commit is its starting point.
4. A server process that dies alone (OOM, bug) leaves the session `broken`. The next call returns an error that says so.
   The agent may call `workspace_restart` (same branch, new process). Memory-bound kills are reported by name.

### 5.7 VM snapshot reset (REA)

Today the REA VM root is rolled back to a clean snapshot when no session runs. The volume at `/var/lib/rea` survives
(it is a separate disk, not in the snapshot). The rule for the design: everything that must survive lives on that volume.

| State | Where | Survives reset |
|-------|-------|----------------|
| Bare cache, session clones, SQLite, audit log | Gateway state directory on the volume | Yes |
| Sample store and analysis cache | On the volume | Yes |
| Gateway binary and unit files | In the Nix closure (root) | Replaced by the snapshot. Same version. |
| Transient units, sockets, `/run` | tmpfs | No, and that is fine |

Procedure to reset safely:

1. Owner presses "drain" in the portal (or calls the API). The gateway refuses new sessions, and `GET /readyz` gives
   503.
2. It runs the end path for each live session and waits for every ack.
3. The portal shows "safe to reset". The owner rolls the snapshot back.
4. After boot the gateway starts, scans state and finds nothing live.

An unplanned reset still works: orphan recovery (5.6) pushes the WIP commits that were on the volume.
Limit: the root of this VM is assumed lost when a sample is hostile. The volume is not reset. So volume content is
treated as untrusted by the gateway: it re-hashes samples on demand and checks cache manifests (section 10.4).

## 6. The gateway in the MCP path

### 6.1 Options

| Option | Description | Verdict |
|--------|-------------|---------|
| 1. Wrap supergateway | Keep supergateway. Add a sidecar that edits its config. | Rejected. Its config is static: `cwd` and `env` cannot differ per session (`config/rea-gateway-project.json`). No tool injection. No per-session claim. |
| 2. Own MCP proxy with a stdio bridge | The gateway speaks Streamable HTTP to clients and stdio to children. It replaces supergateway. | Recommended. Full control of start, `cwd`, env, injected tools, idle, claims. |
| 3. Reverse proxy to per-session HTTP servers | Each child runs `mcp-proxy` or its own HTTP on a loopback port. The gateway only routes. | Possible later. More processes per session. Still needs tool interception for injection and claims. Keep as a backend kind in the adapter interface. |

Recommendation: option 2. It drops one hop and one Node process per project. The REA protocol quirk (stateless
protocol) is handled by the gateway answering `initialize` itself. The package patch stays as a second guard.

### 6.2 Transport

The gateway implements the Streamable HTTP server side that stateful clients use:

| Method | Behaviour |
|--------|-----------|
| `POST /<project>/mcp` with `initialize` | Create a session. Reply with JSON and `Mcp-Session-Id`. |
| `POST` with a session id | Forward the JSON-RPC message to the child. Reply as JSON, or as an SSE stream when the child sends notifications first. |
| `GET` | Optional SSE stream for server-to-client messages. Used for gateway notices and child notifications. |
| `DELETE` | End the session (5.5). |
| Header `MCP-Protocol-Version` | Checked. The gateway offers 2025-06-18 and 2025-03-26 only. |

Requests with an unknown or ended session id get 404. Requests without one (not `initialize`) get 400.
Batches are split and answered in order. The gateway keeps a request id map per session so cancellations and progress
tokens reach the right child.
A batch holds at most 100 messages. The replies of one POST stop at 16 MiB: the requests after that get an error.
A second request with the id of a running call is refused, so each id names one call.

Streams must pass unbuffered. The edge already sets this (`proxy_buffering off`, 1 h timeouts). The gateway sets
`X-Accel-Buffering: no`.

agentgateway at the edge sees the `Mcp-Session-Id` and the tool names. The injected tools show up in its audit like any
other tool. Whether agentgateway forwards a `?branch=` query and the `GET` stream must be tested in phase 1.

### 6.3 Where the adapter plugs in

```
type Adapter interface {
    Name() string
    Spawn(ctx SessionContext) (ProcessSpec, error)      // command, env, cwd, mounts, extra units
    DiscoverUnits(tree string) ([]Unit, error)          // default units from the repo
    CheckCall(s *Session, call ToolCall) *Refusal       // claim check on tool arguments
    ClaimMounts(s *Session, claim Claim) []Mount        // read-only mounts outside the claim
    PathPolicy(claim Claim) PathPolicy                  // allowed changed paths for the push gate
    SharedState() []SharedStateSpec                     // owners, reducers, change-request rules
    BeforeCommit(s *Session) error                      // export, save
}
```

An adapter is about 300 to 600 lines. A new project type (Android apps, FPGA) is a new adapter, not a new gateway.

### 6.4 Injected tools

The gateway adds these tools to every `tools/list`. Names are fixed. Descriptions tell the agent what to do and
how to recover from errors.

| Tool | Purpose |
|------|---------|
| `workspace_status` | Branch, base, unit, claim, dirty files, last push time, pending notices (stale interfaces, change requests). |
| `workspace_checkout` | Choose or switch branch before bind (5.2). |
| `workspace_save` | Commit and push now. Agents call it after each finding worth keeping. |
| `workspace_restart` | Restart the server process on the same branch. |
| `samples_list` | Samples of the project: name, size, sha256, tags, path inside the session. Read only. |
| `list_units` | Units with state: free, held (by branch), stale (dependency changed), owner of shared state. |
| `claim_unit` / `release_unit` | Take or give back a unit (section 9). |
| `request_change` / `list_changes` / `resolve_change` | Interface change requests (section 9.5). |
| `plan_units` | Lead only. Create, split and assign units (section 9.6). |

The tools sit in the `workspace_` and `unit` families so the edge can deny or allow them as a group
(`edgeDeny` style lists by name).

### 6.5 Privilege split

The gateway faces the network and parses untrusted JSON. It must not be root. Starting a unit with a mount layout needs
root. So a second tiny process does that:

| Option | Properties from | Dynamic mounts (claim read-only mounts) | Verdict |
|--------|-----------------|------------------------------------------|---------|
| Template units plus a narrow polkit rule | Unit file only. Instance name gives `%i`. | No | Good for phase 1 (REA, no mount per claim). |
| `switchboard-runner` (root) over a unix socket | NixOS config for the project type, plus validated parameters | Yes | Recommended from phase 2. |
| Gateway as root | Anything | Yes | Rejected. A bug in JSON parsing would give root. |

The runner:

1. Dials the gateway's unix socket, as a remote runner dials the gateway's TCP port (6.6). It is the same agent and
   protocol, in shared mode. Root thus listens on no socket. Only the gateway's user may enter the socket's folder.
   The runner refuses a gateway that runs as the user of a kind.
2. Accepts only `spawn(project, session-id, claim-paths)`. Project settings (user, slice, memory, binaries, allowed
   mount roots) come from its own NixOS-generated config, never from the request. The request names the kind and
   the endpoint. A build names its builder. The runner takes the command and its env from that config. It fills in
   each template with a value that it makes or checks itself.
3. Validates each path: absolute, inside the session directory, no symlink, no `..`. systemd resolves a path again
   later. A unit of the session must not be able to swap in a link before. Locked paths are `ReadOnlyPaths`, which
   systemd resolves in the unit's view. A live bind happens while the slice is frozen.
4. Calls systemd `StartTransientUnit` over D-Bus. It sets `User`, `Slice`, `MemoryMax`, `TasksMax`, the hardening set
   of `modules/services/mcp/hardening.nix`, `TemporaryFileSystem` and `BindPaths` for the session only, and
   `BindReadOnlyPaths` for everything outside the claim.
5. Creates a socketpair, gives one end to the unit as `StandardInputFileDescriptor` and
   `StandardOutputFileDescriptor`, and sends the other end to the gateway with `SCM_RIGHTS`. This is the stdio bridge.
6. Starts each sidecar of a session in a unit of its own, with the same settings as the server's unit. The units of a
   session share the session's socket folder. The runner stops a sidecar's unit when the gateway's connection closes.
   At its start, a runner first stops the units that an earlier run left. It knows them by their text in systemd.
   With `sharedTmp`, they also share one private `/tmp` in that folder, such as for an X display and a browser.
7. Refuses memory and task limits above the kind's cap in its own config. Lower limits in a request apply to the
   unit. The owner sets them in the portal (gateway.md 15.1).
8. Puts each unit in `switchboard.slice`: servers, sidecars, probes and cache builds. The NixOS module sets the
   slice's total `MemoryMax`, and optionally `TasksMax`, `CPUWeight` and `CPUQuota`. Thus all the units together
   cannot take the whole machine (gateway.md 15.2).

### 6.6 Remote runners

A gateway and its runner of section 6.5 share one host. A lab whose kinds need different hosts would need one gateway
per host. Each would have its own portal, MCP address and projects. The hub joins the portals, but the hub dials each
peer. That breaks a host that must open nothing.

So a remote runner runs on another host and dials the gateway, as the relay does. The gateway's host opens no
connection. The gateway uses the remote runner as it uses the local one.

| Choice | Decision | Why |
|---|---|---|
| Who dials | The runner | The gateway's host may have no egress. |
| Transport | TLS, then HTTP/2 over the same connection, with the gateway as the HTTP/2 client | One connection has many streams: control, each session's stdio, each view, the sidecars' lines. The standard library has all of it. |
| Check of the gateway | A pinned certificate, or a CA file | The runner sends its token only to the right gateway. |
| Check of the runner | A token of at least 32 characters, in a file on each side, compared in constant time | As the relay's secret. A refusal goes to the audit. |
| Commands | The runner's own config | A start names the kind, the project, the session, the client and limits. Nothing else is accepted. |
| Templates | The runner fills them in | The paths are the runner's own. |
| Kinds | One runner a kind | The gateway refuses a config with a kind on two runners. At connect, it refuses a runner that does not offer its kinds. |
| Workspace | `scratch` only | A `git` work tree and the samples are on the gateway's host. A later version can sync them. |

The gateway probes a remote kind when its runner connects, not at start. Until then, a new session of the kind gets a
retryable error. The gateway tries a failed probe again, with longer waits, until the connection ends.

Threat model:

| Who is taken over | Can | Cannot |
|---|---|---|
| The gateway | Start, stop and signal sessions of the runner's kinds. Read their memory and CPU. Talk to their servers and sidecars. | Run another command, user or environment on the runner's host. Start a kind that the runner does not offer. Pass the runner's caps. Reach a unit that the runner did not start. |
| The runner | Run any command as root on its own host. Answer the gateway's calls for its kinds with false data. | Reach the gateway's other kinds, projects, project keys, deploy keys or other runners. Run a command on the gateway's host. Connect without its token. |
| The network between | Stop the connection | Read or change it, when TLS and the pin or the CA hold. |
| A session's server on the runner | What a local server can, in its unit | Reach the runner's token or the gateway's port, or the local network without `lan`, when the host's firewall holds. |

When the connection drops, the runner keeps its sessions for `reconnectGrace`, 2 minutes by default. Each server goes
on, and its output waits on the runner. A call in the meantime gets a retryable error. When the runner is back, the
gateway takes each server again on a new stream. Past the grace, the runner ends the sessions and the gateway parks them
with the reason `runner lost`. Section 16 of gateway.md has the protocol.

## 7. Implementation stack

| Option | For | Against |
|--------|-----|---------|
| Go (recommended) | One static binary. `net/http` and `httputil` stream well. Cheap goroutines for many open streams. `os/exec`, unix sockets and `SCM_RIGHTS` in the standard library. `buildGoModule` gives a reproducible package. Pure-Go SQLite (`modernc.org/sqlite`) needs no C. `html/template` for the portal. Easy VM tests. | A Go project of its own (nix-packages is Python, Nix, Rust and Node). No official MCP SDK needed: the gateway uses a small JSON-RPC layer. |
| Python with the `mcp` SDK (like delegate-mcp, fdfdb) | Same stack as other tools in this repo. SDK parses messages. | The SDK is for writing servers and clients, not for a transparent proxy. Streaming proxy and fd passing are more work. Higher memory per session. `asyncio` plus `starlette` is fine but larger closure. |
| Rust | Fast, safe. agentgateway is Rust. | Longer builds and a bigger vendoring step. More code for the same result. |

Go wins on proxying, packaging and test effort. The MCP layer needed is small: `initialize`, `tools/list`,
`tools/call`, ping, cancellation, progress, notifications. Everything else is passed through as opaque JSON.

Portal UI: server-rendered HTML with `html/template`, plain forms, and about 100 lines of JavaScript for
live tables (polling every 5 s, or SSE) and upload progress. No SPA, no npm build, no node_modules in the closure.
Assets are embedded with `embed`.

State: SQLite (WAL) for sessions, claims, units, samples, tags, change requests and the audit table. JSON Lines
audit log beside it. Everything else is files.

## 8. Git design

### 8.1 Pieces

| Piece | Where | Job |
|-------|-------|-----|
| Cache | `<state>/projects/<p>/cache.git`, bare | Local mirror of GitHub. Source for session clones (alternates, read-only to sessions). |
| Session clone | `<state>/projects/<p>/sessions/<id>/work` | The session's workspace. Files only. |
| Clone git directory | `<state>/projects/<p>/private/<id>/git` | Own refs and config. Gateway only, never in the session (section 5.3). |
| Push gate | Bare repo of the sync user (existing design) | Refuses protected branches, non-branch refs, deletes, force. Pushes on to GitHub inside the same push. |
| Relay | Runs where the deploy key is | Fetches GitHub into the cache. Takes session branches and pushes them through the gate. |
| Deploy key | Key-holding VM only | One per repo, write access. Never in a session, never in the gateway. |

The existing code is reused: the sync user, the two sockets, `scripts/kicad-push-gate.sh`. The generic package ships the
relay and gate hook as NixOS module options. The lab keeps the key paths in nix-config.

### 8.2 Creating a session clone

1. Relay fetches the branch (or the base) from GitHub into the cache. Cheap when the cache is warm.
2. Gateway runs `git clone --shared`-style (alternates to the cache) into the session directory, as the project user.
3. It checks out the branch, or creates it from `base`. It writes a local `info/exclude` for scratch paths.
4. It sets `remote.origin.url` to a per-session socket (below). No other remote exists.

### 8.3 Per-session push socket

The pull relay (8.4) took the place of this design, with the same gate checks. See relay.md, sections 3 and 6.

Today one pair of sockets serves all agents of a project, so any agent can push to any branch. In the new design the
runner creates a socket per session. The git service behind it gets two arguments from the gateway:
the allowed branch (one name) and the allowed path set (from the claim). The gate hook checks both.

Gate checks, in this order, for every ref update:

1. Only `refs/heads/*`. Refuse tags and other refs.
2. Refuse the protected branches (default: the default branch). Refuse delete. Refuse non-fast-forward.
3. The branch equals the session's allowed branch.
4. Every path changed between the old and new tip is in the allowed path set (claim paths, owned shared files,
   the session's evidence or notes directory, and a short allowlist like `.gitattributes`). The same check applies
   to each new commit against its parents. So a later commit cannot hide a change.
5. Blob policy: refuse any blob above a size limit (default 1 MiB) and any blob whose sha256 matches a registered sample.
   This is best effort. It stops accidents, not a determined agent that hex-encodes a sample.
6. Pass the push on to GitHub, never forced.

The gate can only reject what it can see. Steps 3 and 4 close the "session A pushes into branch B" and "board 1 session
edits board 2" holes at the one place every commit must pass.

### 8.4 One relay shape: pull

The REA VM has no egress, no keys, and a root that may be lost. KiCad's VM has keys and may reach GitHub.
Both use the same pull relay. Only the relay's `remote` differs. (Decided by the owner.)

| Used by | Relay runs on | Relay pulls from |
|---------|---------------|------------------|
| REA | The key-holding VM | The REA gateway's git endpoint, over one router rule |
| KiCad | The KiCad VM (it holds the keys) | The KiCad gateway's git endpoint, over loopback |

Why one shape:

1. One code path for git, events, checks and acks. Fewer bugs, one set of tests.
2. The gateway never holds or reads a deploy key, on either VM. The relay is a separate user.
3. The keys can later move off the KiCad VM to a dedicated key VM. Change `remote` from loopback to the VM address.

Cost: a long-poll per project and one extra local listener on the KiCad VM. The delay is small (seconds).

Pull relay details:

1. The REA gateway serves git smart HTTP for the cache on an internal port. It also serves a long-poll of commands
   (`GET /v1/commands?after=N`). The commands come from an outbox in the state store.
2. The relay long-polls commands. On `push` it fetches `refs/heads/agent/*` into a quarantine repo on its own VM.
3. It runs `git fsck`, the blob policy of 8.3, and a path check against the claim data from the API. The path
   check applies to the branch and to each new commit. What a merge of the base branch brings is not the branch's
   change. For the repository's own machinery, the relay finds the base branch itself and does not ask the gateway.
4. It pushes through the gate to GitHub. Its report acks the command and gives the commit id to the gateway.
   It does not push a commit again after the owner deletes the branch on GitHub.
5. It also pushes the project's default branch from GitHub into the REA cache, so new sessions start from current main.

Router impact: one new inbound rule from the key-holding VM to the REA VM on one port. The current rule "REA opens
nothing" stays true. The alternative, a push from the REA VM to the key VM, opens a connection from a box that runs
hostile samples. The owner chose pull.

### 8.5 Branch naming

| Kind | Name |
|------|------|
| Default per session | `agent/<client>-<short-id>` |
| Chosen by the agent | `agent/<type>/<unit>-<topic>`, for example `agent/kicad/board-main-routing` |
| Derived (second writer) | `<branch>+<short-id>` |
| Owner or lead branches | Free names, outside `agent/` |

`agent/` is the only prefix sessions may push. Protected: default branch, and any name the project lists.

### 8.6 Pull requests

Deploy keys cannot call the GitHub API, so `gh` cannot open a PR with them. Options:

| Option | How | Secret needed | Verdict |
|--------|-----|---------------|---------|
| Compare link | Portal shows `https://github.com/<owner>/<repo>/compare/<base>...<branch>?expand=1`. The owner clicks. | None | Always on. |
| GitHub Actions on push | A workflow in the repo opens a PR for each `agent/**` branch with the built-in `GITHUB_TOKEN`. The package ships a template. | None outside GitHub | Recommended when the owner wants automatic PRs. |
| Token held by the relay | Fine-grained token (pull requests write, one repo). Portal button "open PR". | One secret on the key VM, never in sessions | Opt-in. |

The portal shows PR state through the same token when set (read-only is enough), or just the link when not.

### 8.7 Conflicts and merge guidance

| File type | Merge | Guidance |
|-----------|-------|----------|
| `.kicad_pcb`, `.kicad_sch` | Not mergeable in practice | One session per file (claims). Never rebase boards. If two branches touched one board, the owner picks one and replays the other by hand. |
| `.kicad_pro`, `.kicad_dru`, library tables | Text, but order and counters change | Owned by the `shared` unit (section 9.3). |
| REA notes (`names.jsonl`) | Union | One file per session. A `.gitattributes` `merge=union` rule covers accidents. A reducer builds the merged file (section 9.2). |
| REA evidence bundles | One JSON per session | Never edited twice. No conflicts. |
| Generated files (BOM, Gerbers, renders) | Do not commit from sessions | Ignored in the project. The owner generates them at release. |

## 9. Work units, claims and shared state

### 9.1 Model

| Term | Meaning |
|------|---------|
| Project | A GitHub repo with a project type (`rea`, `kicad`). |
| Unit | A piece of work that one session owns at a time. Has an id, a type, covered paths, and dependencies. |
| Claim (lease) | The gateway's record that session S holds unit U on branch B. Renewed by activity. Visible and breakable in the portal. |
| Shared state | Data that more than one unit reads or depends on. Has an owner and a change process. |
| Lead | A role. May define units, assign them and resolve change requests. |
| Worker | A session with no lead rights. Claims free units. |

Rules:

1. A unit has at most one live claim.
2. A session holds at most one unit by default (`maxUnitsPerSession`, default 1). A lead may hold more.
3. Definitions live in git (`.sessions/units.yaml` on the default branch). Leases live in the gateway database.
   Git is the plan. The database is who is working now.
4. With no `units.yaml`, the adapter derives default units from the repo (one per board, one per sample).
   Small projects need no config.
5. The claim is enforced in three layers (section 9.7).

### 9.2 REA

Units:

| Unit | Id example | Covers |
|------|-----------|--------|
| Sample | `sample:3fa9c1` | All names and notes for one sample (default). |
| Region | `region:3fa9c1/0x08004000-0x08008000` | Names and notes for an address range. |
| Function set | `funcs:3fa9c1/crypto` | A named list of addresses in `units.yaml`. |

Everything is readable by every session. Only writes to notes are scoped by the claim. A session can analyse any part of
the sample (it is its own process) but may only commit names in its claim.

Shared state: the evidence and naming data for one sample.

Layout in git (replaces `shared/evidence/<branch>__<agent>.json`):

```
evidence/<sample-sha8>/<session>.json     export_evidence_bundle output, one file per session, never edited again
notes/<sample-sha8>/<session>.jsonl       names, types, annotations: one JSON record per line
notes/<sample-sha8>/merged.jsonl          generated by the reducer, committed only by the lead or on the default branch
notes/<sample-sha8>/conflicts.md          generated, lists open conflicts
```

Record: `{addr, kind, value, why, session, unit, ts, supersedes?}`. Kinds: `name`, `type`, `comment`, `sig`, `region`.
Notes carry the reason the session believed it. This is what `set_addresses_names` and `annotate_native_function` apply
(`modules/services/mcp/README.md` says names should go in the repo as "address, name, why").

Merge rules (the reducer, run by the gateway on `merged.jsonl` when a branch is submitted):

1. Records from the session that owns the region at that address win.
2. A record that carries `supersedes: <record id>` replaces that record if its author owns the region or is the lead.
3. Otherwise two different values for the same `(addr, kind)` are both kept. The reducer writes a conflict entry.
4. The conflict list is shown in the portal and returned by `list_changes`. The lead or the owner picks a winner with
   `resolve_change`. The winner becomes a `supersedes` record.
5. A session that starts imports `merged.jsonl` for its sample (read), plus its own earlier notes.

The gateway validates at the boundary:

- At commit (WIP and `workspace_save`), the adapter filters note records outside the claim into
  `notes/<sample>/rejected-<session>.jsonl` and tells the agent.
- At tool call, `set_addresses_names` and `annotate_native_function` calls with addresses outside the claim return an
  early error that names the region owner. This is a hint. The commit filter is the rule.

Analysis cache (section 10.4) lowers the cost of many sessions per sample, which makes sample-level units cheap.

### 9.3 KiCad

Units:

| Unit | Id example | Covers |
|------|-----------|--------|
| Board | `board:main` | The `.kicad_pro`, `.kicad_pcb`, root `.kicad_sch` and its sheets, `fp-info-cache` excluded. |
| Sheet | `sheet:main/power.kicad_sch` | One schematic sheet file. Needs the lead to split it. The PCB update from the schematic still belongs to the board unit. |
| Interface | `iface:main-to-io` | The interface file (below). |
| Libraries | `libs` | Project symbol and footprint libraries and library tables. |
| Shared rules | `rules` | Project-wide `.kicad_dru`, shared netclass data, `.gitignore`, fab limits. |

Never two sessions on the same `.kicad_pcb` or the same sheet file.

Shared state and who owns it:

| Shared state | Owner | Changed by | Readers notified |
|--------------|-------|-----------|------------------|
| Interface file (connector pinout, mating connector, cross-board net names) | The unit `iface:<name>`. Held by one session, the lead, or the owner. | Direct edit by the owner session. Others use `request_change`. | Boards that list it in `requires`. |
| Libraries | Unit `libs` | Same | All boards that use the library |
| Design rules, fab limits | Unit `rules` | Same | All boards |
| BOM | Nobody. Generated from the merged boards at release. | Not edited by sessions | Not applicable |
| Each board's own netlist | The board unit | Same session | Its interface partners via the check |

Interface file, `interfaces/<name>.yaml` in the repo:

```yaml
name: main-to-io
version: 3                       # integer, bumped by the owner on each accepted change
boards:
  main: { ref: J12, footprint: Connector_PinHeader_2.54mm:PinHeader_2x10_P2.54mm_Vertical }
  io:   { ref: J1,  footprint: Connector_PinSocket_2.54mm:PinSocket_2x10_P2.54mm_Vertical, mate: reverse }
pins:
  - { pin: 1,  signal: VBUS_5V,   main_net: /power/VBUS, io_net: VBUS, kind: power, max_current_a: 2 }
  - { pin: 2,  signal: SPI_CLK,   main_net: /mcu/SPI_CLK, io_net: SPI_CLK, kind: signal }
```

Dependent boards declare `requires: [iface:main-to-io@3]` in `units.yaml`. Interface changes follow this procedure:

1. A worker on board `io` needs pin 7 swapped. It calls `request_change(target="iface:main-to-io", text, patch?)`.
2. The gateway stores the request, marks both boards "interface pending", and shows it in the portal.
3. The owner of the interface (the lead, the owner, or the session that holds the unit) calls `resolve_change` with
   accept, reject or counter. Accepting makes the owner edit the file and bump `version`.
4. The change is pushed on the owner's branch. The gateway sees the new version on that branch (not yet on main).
5. For each unit that requires the interface, the gateway sets `stale: iface main-to-io 3 -> 4` and posts a notice:
   - `workspace_status` and `list_units` show it.
   - The next tool response of that session gets an extra text block with the notice.
   - If the session has a GET stream, a `notifications/message` goes out.
6. The affected session calls `interface_sync`. This is a type tool, injected by the KiCad adapter. It merges the new
   interface file into the session branch (only that file), then runs `interface_check`.
7. `interface_check` reads the board with the headless KiCad API. For each connector named in the interface it compares
   pad numbers and nets with the pin table, flags footprint mismatch, and flags a missing or mirrored mate. It returns a
   list of fixes needed.
8. `unit_submit` (a type tool) refuses to mark the unit "ready for review" while a required interface is stale or the
   check fails. ERC and DRC run in the same call.

The same flow covers libraries and rules, without the pin check: stale notice, `workspace_sync`, ERC and DRC again.

Blocking policy, in order of strictness (project setting `staleness`):

| Setting | Effect |
|---------|--------|
| `notice` | Notice only. |
| `submit` (default) | Notice plus `unit_submit` refuses until synced. |
| `push` | Gate refuses pushes of a stale unit's `.kicad_pcb`. WIP pushes still allowed through a `wip/` suffix. Stricter, and it can strand work. |

Schematic and PCB of one board belong to one unit, because "update PCB from schematic" writes both. When a lead splits
a board into sheet units, sheet workers push only sheet files. The board unit holder pulls their sheet changes and runs
the update. Sheet workers cannot edit the `.kicad_pcb`.

### 9.4 Claim flow and enforcement

Claim on touch keeps this easy for agents:

1. The first call that opens a board (`kicad_set_project` with `pcb_file`) or a sample (REA target open) claims the
   matching unit automatically.
2. If the unit is free: claim succeeds. The response carries one line, `claimed board:main (lease 30 min, renew by working)`.
3. If the unit is held: the call fails with `board:main is held by branch agent/x-4f2 (idle 3 min). Free units: board:io, libs.`
   No claim exists. The agent can pick a free unit, wait, or ask the owner.
4. `claim_unit` and `release_unit` exist for agents that plan ahead. Release also runs a WIP push.

Lease rules:

| Rule | Default |
|------|---------|
| Lease length | The idle timeout. Any call renews it. |
| Session ends | Claim released after the end path pushes. |
| Owner breaks a claim | Session gets a notice on the next call, WIP push runs, the session loses write access to the unit (read-only remount, 5.5 path with `claim_break` reason). |
| Two units, one session | Refused unless the lead role is set. |
| Dead holder (parked) | Claim kept until the push succeeds or 24 h pass. |

Enforcement layers, strongest last:

| Layer | What | Strength | Applies to |
|-------|------|----------|------------|
| 1. Tool argument check | `CheckCall` in the adapter reads path and address arguments. Refuses outside the claim with a helpful message. | Friendly, can be bypassed by `shell_run` | Both |
| 2. Read-only mounts | The runner adds `BindReadOnlyPaths` for every KiCad board and sheet file outside the claim, and for all shared files the session does not own. | Hard for the session's processes, including `shell_run` | KiCad (phase 2) |
| 3. Push gate path policy | Gate refuses any push that changes a path outside the allowed set (8.3, step 4). | Hard, covers everything that reaches GitHub | Both |

Layer 2 does not apply to REA the same way: REA notes are append-only files under the session's own directory.
The filter at commit (9.2) is its second layer.

### 9.5 Change requests

A change request is a small record: `{id, target, from_session, text, patch?, status, resolution}`. Targets are an
interface, library or rules unit (KiCad), or a region owner (REA). Status values: `open`, `accepted`, `rejected`,
`superseded`. The portal lists them. Tools: `request_change`, `list_changes`, `resolve_change`. Workers can open and read.
Only the owner of the target, the lead, or the portal can resolve. The state keeps the last 100 resolved requests.
Each check of the policy reads the state, so it must not grow for ever.

### 9.6 Lead role and plan

The lead splits the project into units and assigns work. It can be:

- The owner, using the portal (create units, assign names to branches, pre-claim for a named client).
- One agent session promoted by the owner in the portal ("make lead"). There is at most one lead per project.
  The promotion is not an MCP call. A token holder cannot make itself lead.

Lead tools (`plan_units` with an `action` field):

| Action | Effect |
|--------|--------|
| `create` | New unit with id, paths or addresses, dependencies. |
| `split` | Split a board into sheet units, or a sample into regions. |
| `assign` | Reserve a unit for a client name or branch. Others see it as reserved. |
| `set_requires` | Dependencies between units and interface versions. |
| `set_owner` | Owner of a shared-state unit. |

`plan_units` writes `.sessions/units.yaml` on the lead's branch. Decided in 0.2: the file is `.sessions/units.json`,
so the gateway needs no YAML parser. The portal shows a diff and the pull request link.
When merged to the default branch, the gateway reloads it. Runtime assignments (reservations) are in the database and
take effect at once, so work does not wait for a merge.

Typical day:

1. Owner opens the portal, uploads samples, promotes a lead session.
2. Lead calls `list_units`, `plan_units(split ...)`, assigns three workers.
3. Workers connect, call `list_units`, get their reserved units (or claim on touch), work, and call `workspace_save`.
4. A worker needs a pin change. It calls `request_change`. The lead resolves. The affected worker gets a stale notice.
5. Workers call `unit_submit`. The portal shows ready branches with PR links. The owner merges on GitHub.

Without a lead the system still works: workers claim free default units on touch.

### 9.7 Keeping it simple for agents

- Defaults need no tools. Connect, work, get a branch and a claim.
- Errors name the fix: the holder, the free units, the tool to call.
- Notices ride on responses the agent already reads.
- Injected tool descriptions are short. They state when to call (for example "call after each finding worth keeping").
- The gateway never blocks reads. Only writes outside the claim fail.

## 10. Samples, assets and caches

### 10.1 Layout (both types)

```
<state>/                                  persistent volume
  db/gateway.sqlite                       sessions, claims, units, samples, tags, changes, audit rows
  audit/audit.jsonl                       append-only, one JSON object per event
  store/sha256/<aa>/<hash>                content-addressed blobs, 0444, owned by the gateway user, not visible to sessions
  projects/<p>/
    cache.git                             bare cache
    samples/<name>                        hardlink to a store blob, the project's view, 0444, flat
    analysis/<hash>/<toolver>/            read-only analysis cache for sessions
    sessions/<id>/work                    session clone
    sessions/<id>/scratch                 session scratch (not in git)
    sessions/<id>/home                    session HOME
  trash/                                  deleted blobs, kept for a grace period
```

The gateway sets this up. The store, `db` and `audit` are visible to the gateway only. A session sees its own directory,
the project's `samples/` and `analysis/`, both read-only.

### 10.2 Dedup and visibility

Dedup is by sha256. A sample uploaded twice, or to two projects, is one blob. A project's `samples/` holds hardlinks,
so one project cannot see another project's names or blobs, and the project user cannot change a file.
Hardlinks need one filesystem for `store/` and `projects/`. `fs.protected_hardlinks` is fine because the gateway
owns the files. Deleting a sample removes the hardlink. The blob is deleted when its link count is zero and no other
project references it.

Without the runner, the session's server runs as the gateway's user. It can then write `samples/` and
`samples.json` of its project. With the runner, it sees `samples/` read only. The gateway drops each entry of `samples.json` with a bad name or sha256. It opens a
sample only inside the project's `samples/`, and never follows a link out of it.

### 10.3 Portal sample functions

| Function | Detail |
|----------|--------|
| Upload | Streamed `PUT` or multipart `POST`. The gateway computes sha256 while writing to a temp file in the store, then renames. Limit per file (default 1 GiB, set in the module). Quota per project. |
| List | Name, size, sha256, tags, notes, uploaded by, date, analysis state, sessions using it. |
| Hash | Shown and verified on demand (re-hash). A mismatch shows red (volume content is untrusted, 5.7). |
| Tag | Free tags and a few typed fields: `kind`, `arch`, `source`, `proprietary` (yes/no), `license`. |
| Delete | Removes the project link. Refused or confirmed when a live session has the file open. Blob goes to `trash/`. |
| Download | Optional, owner only. Logged. |
| Compat | `PUT /<project>/samples/<name>` with a token for scripts. Off by default. The owner uses the portal. |

Agents cannot upload or delete. They see samples through `samples_list` and the read-only directory. This closes the
hole in `config/rea-nginx.conf` where any token holder can `PUT` and `DELETE`.

### 10.4 Analysis cache (REA)

Ghidra analysis takes about 90 s for a 1 MB firmware. Today each session repeats it, and snapshots carry only
evidence records (`modules/services/mcp/README.md`).

Design:

1. Key: `<sample sha256>/<analysis profile>/<tool versions>`. The profile covers the loader, base address and processor.
2. A cache builder job runs headless Ghidra once per key, in its own transient unit, with the sample read-only and no network.
   It writes to a temp directory, then renames into place with a `manifest.json` (file hashes, builder version).
3. Sessions mount `analysis/<hash>/` read-only. Entries of the cache: the exported decompiled C
   (`config/ghidra/ReaExportDecompiled.java` does this today), function list, strings, firmware extraction trees.
4. The portal triggers a build on upload ("analyse"), and shows state (none, building, ready, failed).
5. Any session that asks for a sample whose cache is `building` gets a message with the wait time. It may start
   its own analysis meanwhile.

Spike required in phase 1: can REA open an existing Ghidra project instead of importing? REA is an npm package with
its own project handling. If it cannot, the cache serves the derived artifacts above (decompiled C, function list,
strings) to agents as files, and REA still pays analysis for interactive use. Two possible code changes if needed:
a patch to REA (like `rea/rea.nix` already patches the SDK), or a request to upstream. Do not promise the 90 s saving
before the spike. Record the result in this document.

Poisoning: a hostile sample could exploit Ghidra while the builder runs. The builder writes only the entry for that
sample's own hash. Other entries are untouched, and the cache directory is not writable by session units. The manifest
check at mount time catches changed files. The portal has "purge cache". Root compromise on the VM is still assumed
possible (it is for any REA state).

KiCad has no analysis cache. Its read-only shared data (symbols, footprints, 3D models) already sit in the Nix store.

## 11. Resource management

### 11.1 Model

| Level | Limit | Source |
|-------|-------|--------|
| Runner slice (`switchboard.slice`) | `MemoryMax` (default 80%), optional `TasksMax`, `CPUWeight`, `CPUQuota` | NixOS config (`runner.slice`) |
| Project | `maxSessions` (default 3) and `memoryShare` | Module option |
| Session | `MemoryMax`, `TasksMax`, `CPUWeight` in its transient unit | The runner's cap from Nix, or a lower limit that the owner sets in the portal |
| Job inside a session (KiCad) | Niced, killed first (today's `OOMPolicy=continue`) | Adapter |

Session reservation (admission control):

| Type | Reservation | Basis |
|------|-------------|-------|
| REA | `ghidraHeap * 1.5 + 512 MiB` | README: "about 1.5 times Ghidra's heap" per target |
| KiCad | `2 GiB` plus `2.5 GiB` while a routing job runs (cap per session `6 GiB` as `memoryMax` today) | README: KRT peak 2.5 GB, `memoryMax` 6G |

The manager keeps `sum(reserved) <= slice limit * 0.9`. Real use (from cgroup `memory.current`) is shown in the
portal against the cap, per session and per project.

### 11.2 At the cap

When a new session would break `maxSessions` or the memory budget:

1. Find sessions idle longer than `evictAfterIdle` (default 5 min). End the oldest one through the full end path.
   WIP is pushed. Retry the admission.
2. If none qualifies, answer `initialize` normally but fail the `bind` call with a JSON-RPC error. The text lists
   the project's live sessions (client, branch, unit, idle time) and the retry time. HTTP stays 200 for the error.
   The gateway does not queue.
3. The portal shows a "capacity" banner and a button to end a session.
4. Option `queueSeconds` (default 0) waits for a slot before failing. It is off because a held HTTP call blocks the agent.

When a session reaches its own `MemoryMax`, the kernel kills a process in that session's unit only. When all the
units together reach the slice's `MemoryMax`, the kernel kills a process somewhere in the slice. That process can be
in a session that did not grow. In both cases systemd stops the unit of the killed process. The gateway marks the
session `broken`, and `workspace_restart` starts a new server. A killed sidecar starts again with the server.

## 12. Portal

The page design (screens, flows, wireframes, checks) is in [portal.md](portal.md).

### 12.1 Features

| Area | Functions |
|------|-----------|
| Projects | List, session count, caps, health of cache and relay, start and stop (for KiCad: the project's units), "drain" for a VM reset. |
| Sessions | Table: project, client, branch, unit, worktree path, start, last activity, state, memory and CPU (cgroup), idle timer. Actions: end with WIP push, end without push (confirm), restart, promote to lead, open details. |
| Details | Recent tool calls (names, times, no arguments by default), last commits, dirty file count, the notice queue. |
| Units | Per project: units, holder, state, dependencies, stale flags. Break claim, reserve, assign, create. |
| Changes | Change requests and REA conflicts. Resolve. |
| Branches | `agent/*` branches with last commit, ahead and behind the default branch, PR state or compare link. |
| Evidence | REA evidence and notes per sample: view, download, merged view, conflicts. |
| Samples | Section 10.3. |
| Resources | Use against caps for each project and for the slice. History for 24 h. |
| Audit | Filterable log of owner actions and gateway events. |
| Endpoints | Every MCP endpoint at the edge, not only the gateway's: up or down, tool count and probe time (the probe metrics), calls per hour and errors per client and tool (agentgateway's metrics), the token profiles that reach it, and links to the playwright views. Read-only. See 12.5. |

### 12.2 API

JSON over HTTP under `/api/v1/`. The UI uses the same API. No other client is required.

| Method and path | Purpose |
|-----------------|---------|
| `GET /projects` | Projects and summary. |
| `GET /projects/{p}/sessions` | Live and parked sessions. |
| `POST /sessions/{id}/end` | Body `{push: true|false}`. |
| `POST /sessions/{id}/role` | Body `{role: lead|worker}`. |
| `GET /projects/{p}/units` | Units and claims. |
| `POST /units/{id}/break` | Break a claim. |
| `POST /projects/{p}/units` | Create or edit a unit (writes a plan branch). |
| `GET /projects/{p}/branches` | Branches with commit and PR data. |
| `GET /projects/{p}/samples` | List. |
| `PUT /projects/{p}/samples/{name}` | Upload. |
| `PATCH /projects/{p}/samples/{name}` | Tags and notes. |
| `DELETE /projects/{p}/samples/{name}` | Delete. |
| `POST /projects/{p}/samples/{name}/analyse` | Build the analysis cache. |
| `GET /projects/{p}/evidence/...` | Evidence and notes. |
| `GET /projects/{p}/changes` and `POST .../{id}/resolve` | Change requests. |
| `GET /resources` | Memory and CPU. |
| `POST /projects/{p}/drain` | Stop new sessions and end live ones with push. |
| `GET /events` | Server-sent events for the UI. |
| `GET /v1/commands?after=N` (relay listener only) | Command outbox for the pull relay. See relay.md, section 4. |
| `GET /readyz` (MCP listener only, no token) | Readiness for the edge: 200 or 503, with the name and state of each check. See gateway.md, section 12.3. |

### 12.3 Authentication

The edge's `sso` site pattern: SSO sign-in at the edge, then the upstream gets `X-Forwarded-User`
(`modules/services/sso/README.md`). The portal follows Paperless and Open WebUI
(`modules/services/paperless/default.nix`):

1. Two listeners. The MCP listener never reads `X-Forwarded-User`. The portal listener never serves MCP.
2. The portal listener accepts the header only from addresses in `trustedProxies`. Other source addresses get 403.
3. The edge site sets `sso.groups` to an owner group. Only that group reaches the portal. The portal does not check groups itself.
4. Mutating calls need a CSRF defence: a custom header (`X-Portal-Request: 1`) and an `Origin` check. The sign-in cookie
   is `SameSite=Lax` at the edge.
   The portal answers only to its own host names (`publicNames`, 0.9). Without that, a site could point its own name
   at the portal, and its page would pass the `Origin` check.
5. The relay listener (pull relay, REA) has its own port and a shared secret or mTLS. It only serves git and the event
   stream.
6. The router rules allow the edge to the MCP and portal ports, and the key VM to the relay port. Nothing else.

Edge uploads: 1 GiB bodies need `proxy_request_buffering off` and a body limit on the portal site
(`maxBodySize` in `modules/services/web`). Check that the sso check does not buffer the body.

The session id is a credential (0.6, after an audit). Other agents of a project read its commits and records. So a
session has a public handle for those, and a secret id for the transport only:

1. The handle names the session in folders, commits, records, claims, notices, events, the audit, the log and the portal.
2. The `Mcp-Session-Id` is the handle, a dot and 128 random bits. Only the transport reads it. No file holds it.
3. A request with only the handle gets 404. The gateway compares the secret part in constant time.
4. The full id of an older session is its handle. Thus old records, claims and parked sessions still match.

The edge adds a client name header for MCP (`X-MCP-Client`) from the token name (`config/token-map.conf` already maps token
to client). The gateway uses it as `client` in the session table and the audit. Without it the gateway falls back to
`clientInfo.name`. The header is only trusted from `trustedProxies`. Built in 0.3.1: the MCP listener has its own
`trustedProxies`, and `maxSessionsPerClient` counts only the sessions that the edge named.

Scopes (0.5, asked by the owner). Before 0.5, an edge token could reach every project of a host by its address. A
scope closes that gap and keeps the setup without a deploy: scopes, keys and members are data on the hub.

1. A scope holds projects, maybe of several hosts, and profiles. It has one key. Each new project gets a scope of its
   own, and the portal shows its key once. A scope of several projects suits a board and its firmware.
2. A profile is a privileged server outside Switchboard, from Nix: a name, a description, paths, and the flags `web`
   and `data`. The owner ticks profiles in the portal. Nothing in the portal or an agent can widen the paths.
3. The rule: a scope cannot mix web reading with your data or with git. A `web` profile cannot sit with a `data`
   profile. It cannot sit with a project whose kind pushes through the relay, or whose kind is marked `data`. The portal
   refuses such a scope. When a config change breaks the rule, the check opens none of the scope's profiles.
   A kind can be marked `web` too, such as a browser (0.8). Its projects count as web reading. When a config change
   makes the projects alone break the rule, the check opens nothing of the scope.
   For a peer's kind, the hub's own config gives these flags (`peers.<host>.kinds`, 0.9). A kind that is not in it
   goes with nothing that the rule is about.
4. The edge's check: nginx `auth_request` asks the hub with the key and the original path. The hub answers 200 with
   `X-Switchboard-Scope`. It answers 401 for a bad key or none, and 403 for a path that the scope does not open. The edge
   caches each answer for 30 seconds, so a new key stops the old one within that time.
5. The gateway's own check: the edge passes `X-Switchboard-Scope` on. The gateway reads it only from
   `trustedProxies`, as `X-MCP-Client`. It refuses a scope that does not hold the project. The hub sends each gateway
   which scopes hold its projects, never a key or a hash. The client is `scope:<name>`, and it counts for
   `maxSessionsPerClient`.
6. Keys: `sbk_` and 256 random bits. The hub keeps a SHA-256 of each key: a key has full entropy, so a slow hash
   adds nothing. The check finds the scope by a map read of the hash. It writes the last use with the peer poll, not
   for each check.
7. Upgrade: `scopes` is `optional` by default. A request with no scope works as before, so a running lab keeps
   working. Set `required` when the edge does the check for every project.
8. Code (0.7): the package `internal/authz` holds the scopes, the keys, the rule and the check. It renders no page and
   writes no audit. The portal shows and changes scopes through it, and writes the audit.
9. Users (0.8, 0.9): the check takes an OAuth access token in place of a key, and finds its user. The hub asks the
   identity provider about the token (RFC 7662). The provider grants one coarse scope (`sb`). The portal keeps the
   users of each scope, so a new scope needs no deploy. A request has one scope, so the rule holds. The audit names
   the user, and `maxSessionsPerClient` can count by user. A scope can refuse its key (`oauthOnly`).

Decisions in this design, and why:

| Decision | Why |
|---|---|
| Keys belong to scopes, not to projects | One agent often needs related projects on two hosts, and the owner wants one key for it. |
| One key for each scope, with "New key" | The scope's name is the client's name. Two keys of one scope could not be told apart in the audit. |
| The check is on the hub's portal listener | The edge reaches it already. The scopes and their keys stay on one host, and a peer never holds a key. |
| The key header of the check is `portal.keyHeader` | An edge may use `Authorization` for its own token. This is the small part of a configurable client header. |
| The gateway does not see the key | The edge checks the key. The gateway checks only the scope's name, from the edge's address. A peer thus holds no secret of a scope. |
| Scopes are a package of their own | The rule and the check are the security boundary. Their tests run without the portal, and the portal cannot skip the rule. |
| A failed check is limited, a good one is not | A key has 256 bits, so guessing fails anyway. The limit bounds the work and the log of a flood. A token counts before the hub asks the provider, unless it was good in the last hour. |
| `scopes` is a gateway setting, not one for each kind | The edge checks each host as a whole. One setting is simpler to reason about during an upgrade. |
| Scope users are in the portal, not in the identity provider (0.8) | A group for each scope would need a deploy of the identity provider for each new scope. |
| The hub checks the token, not the edge (0.9) | In 0.8 the edge verified it, and named the user with a shared secret. Now the edge has one path for keys and tokens, and no secret. |
| The hub asks the provider, and does not read the token (0.9) | The next Kanidm (1.13) encrypts the access tokens of OpenID clients, so a check with its public keys would stop. The provider also knows when a sign-in ended early. |
| One scope for each request, also for a user (0.8) | A token with two scopes could otherwise join a web scope with a data scope, and break the rule. |

### 12.4 Audit log

One JSON object per event, append-only file plus a table in SQLite, also written to the journal so the lab's log
shipping picks it up:

`{ts, actor (user or client), project, session, action, target, result, detail}`

The actor of a client is `client:<name>`. The agent chooses the name, so the prefix keeps it apart from an SSO user.
With `X-MCP-Client` from the edge, the name is the token's name. Without it, the agent chooses the name.

Logged: session start, bind, claim, release, break, end (reason), push result, upload, delete, download, tag change,
role change, drain, change request and resolution, any rejected claim check, any gate refusal. Tool calls are not
in the audit. The gateway writes each one to its log, with the first 2 KiB of the arguments (0.10). An edge that proxies
the projects as plain HTTP sees no tool calls, so its log cannot replace this one. See
[gateway.md](gateway.md), section 12.4.

### 12.5 Endpoints page: read-only, built on the monitoring stack

The owner wants one place to see all MCP endpoints. The portal shows them, but it does not measure anything itself:

1. Data comes from the lab's metrics store: the probe metrics (`mcp_probe_up`, `mcp_probe_tools`,
   `mcp_probe_seconds`) and agentgateway's call metrics. The portal queries it with PromQL over HTTP. The URL is a module
   option (`endpoints.metricsUrl`). Without it, the page is hidden.
2. The list of endpoints comes from the same metrics (`target` label), so the portal needs no copy of the edge config.
3. History, graphs and alerts stay in the monitoring dashboards. Each row links to its dashboard (`endpoints.dashboardUrl`
   template).
4. No actions on other endpoints. The portal cannot restart or reconfigure servers it does not run. Those servers are on
   other VMs. Control there would need keys or a remote shell from the portal, which this design avoids. A restart is
   still a deploy or `systemctl` on that VM.
5. Endpoints that the gateway runs show their sessions too, with a link to the Sessions page.

### 12.6 Views: live desktops and renders

The portal replaces the lab's separate browsers page. Two kinds of view, one per need:

| Kind | Used by | What the owner sees | How |
|------|---------|---------------------|-----|
| `vnc` | playwright-chromium, playwright-firefox | The live display, to watch an agent or solve a challenge | The portal page embeds the existing noVNC view through the edge, behind the same SSO. The view services stay on their VM. A display can also be one per session (below). |
| `render` | KiCad | Per session or unit: schematic sheets and board images at the last commit, with a diff to the default branch | A `render` command in the adapter (`kicad-cli sch export svg`, `pcb export svg` or `pcb render`). It runs after each WIP push, in the session's slice. Images are cached by commit id. |

No live desktop for REA or KiCad:

1. KiCad: a GUI per session costs about as much memory as the session. It also writes the same files the agent
   edits, and the agent's next save would undo the owner's change. Renders show the state. Edits by the owner go
   through git on a workstation, or a change request.
2. REA: Ghidra opens a project for one writer, and the session holds it. A GUI on the VM that runs hostile samples also
   adds attack surface. The evidence and notes pages show what the agent found. For a deep look, the owner downloads
   the sample and the session's evidence and uses Ghidra on a workstation.
3. The other endpoints (fetch, searxng, docs servers) have no display. Their view is the Endpoints row.

A headed browser with a display for each session keeps the agents apart: one agent's window does not hide another's. The display is then one per session, in one of two ways:

1. The view address holds `{session}`. The edge or another host serves each session's display at its own address.
2. A sidecar of the session runs the display: Xvnc, and websockify on the sidecar's unix socket. The server, the browser, draws on that Xvnc. The portal passes the display's WebSocket on to the socket of the session. No TCP port is open, and the socket folder is shared only through the units' group.

With a sidecar, the display comes from the portal's own address. But a session's server and its sidecar run as one user, and both can write the socket folder. Agent code in the server can thus replace the sidecar's socket. A page from that socket would run as the portal's site, with the owner's sign-in. It could call the portal's API. So the portal trusts only the bytes of the WebSocket from the sidecar. It serves noVNC's page and files itself, from a folder of the gateway's config (`view.web`). It checks the owner, the session, and the Origin of the WebSocket. It sets its own security headers on the display.

noVNC itself still reads the bytes of a hostile session. A bug in it could give a script on the portal's site. So the page runs in a sandbox with an origin of its own (0.9):

1. The `sandbox` policy is on the answer too, so it also holds in a tab of its own. The page has no sign-in, no portal page and no connection.
2. Such a page sends no sign-in cookie, so the edge would refuse each file that it loads. The portal thus gives the page as one document, with its modules in an import map.
3. The page cannot open the WebSocket either. The portal's page around it opens it and passes the bytes through a message port. The page in the sandbox does not choose the address.

A second host name for displays gives the same, but each edge would need one more site and certificate.

`view` is a capability like the others in section 3. A project or endpoint names its kind. The Endpoints page shows a
view link where one exists.

### 12.7 Several hosts: the hub

There is not one MCP server for all endpoints. Each host (VM) runs its own gateway and runner: today `rea`, `kicad` and
`tools` (the browsers). The owner still wants one portal and one "what needs me" list. So one gateway also serves the
portal for all hosts. It is the hub. The others are its peers.

1. The hub is a role. Its peers come from Nix, `portal.peers = { rea = { url = "http://192.0.2.14:8102"; tokenFile = ...; }; ... }`,
   or from the Hosts page. A gateway that is not a peer is a hub of its own host, until the owner adds a peer.
2. The hub reads each peer's host API (`GET /api/v1/host`) for the Hosts page. It passes each request under
   `/<peer>/` on to that peer: the pages, their API under `/<peer>/api/v1/` and the event stream. For a page, the hub
   asks for the page as data (`X-Switchboard-Page: data`). It renders the page with its own templates (0.7). It
   writes nothing of its own about a peer: a peer's data stays on the peer.
3. A peer runs no script on the portal's site. A peer may run hostile samples or web pages. Its own script on the
   hub's site would have the owner's sign-in. It could call the hub's API, read other hosts' pages, and add scopes or
   keys. All hosts run the same binary, so the pages need only the hub's own files. The hub thus does these things:
   - It keeps only a short list of the peer's headers, such as the type, the length and the cache. So a peer sets no
     cookie, no security header, no CORS header and no service worker scope.
   - It sets its own security headers on each answer, with `nosniff`. A page gets the hub's Content-Security-Policy:
     script, style and fonts from the portal's site only, no inline script, no eval, no worker and no plugin. A peer's
     page frames only the hub's views, the peer's sidecar displays and the plain origins of its view addresses.
   - A peer's HTML never reaches the portal's origin. The hub refuses a page as HTML and a page that it does not
     know. It also refuses page data that does not fit the page's type. Its templates escape each value. It refuses a
     page with a form, an upload or a frame at the address of another host.
   - The hub checks each change through a peer's page or API with its own form token and Origin test. The peer
     trusts a change that comes with the hub's token, and audits it as the owner's.
   - It passes on only page data, JSON, the event stream, plain text, an image and a download. Each one that is not a
     page gets a `sandbox` policy that runs no script. A download has `Content-Disposition: attachment`. The hub
     refuses any other type, such as a script or a style sheet, with "Bad Gateway". It refuses a redirect to another
     site too.
   - It serves `/static` itself and never asks a peer for `/<peer>/static/`.
   - A peer's sidecar display (12.6) gets its page and files from the hub's own folder: `portal.viewWeb`, else the
     `view.web` of the hub's first kind with one. The NixOS module sets `portal.viewWeb` to noVNC. Only the display's
     WebSocket goes on to the peer, with the `Origin` of the portal's page.
4. Peer trust: each peer names the hub's address in `portal.hub` and needs the hub's token (sops, one per peer). A request
   from that address without the token gets HTTP 403. The hub forwards the owner's name from the edge, so the peer's
   audit log names the owner, not the hub.
5. Owner actions on a peer (end a session, drain) go to that peer's API. The peer checks and audits them as if the owner
   called it.
6. A peer that does not answer: the hub keeps its last answer with a time, shows it as last known, and turns that peer's
   actions off. It retries with backoff. Sessions on the peer go on running; only the view is lost.
7. Versions: each peer reports its version and capabilities (`GET /api/v1/version`). The hub renders a peer's pages,
   so the hub must be at least as new as its peers. All hosts run the same binary, so a NixOS switch of each host
   keeps them equal. Hosts with an older gateway are flagged on the Hosts page.
8. Placement: the hub must be able to reach its peers, and it holds a token for each. In the lab it runs on `kicad`: `rea`
   has no egress, and `tools` runs untrusted web pages. The edge routes the portal site to the hub only.
9. MCP traffic does not go through the hub. Each project keeps its own MCP address on its own host.
10. Hosts added on the Hosts page are user data, as projects are (section 14a). The hub keeps them in
   state store, `<stateDir>/state.db`: the name, the address and the name of a token file. The tokens are not user data. Each one
   is a file in `portal.hostTokenDir`, outside the portal's data. The owner or a secrets tool writes it. The hub reads
   the file each time it calls the host. The file may be a link, as a secrets tool makes. The hub refuses a file that
   the group or other users may use. It also refuses a folder that they may write to. No token goes in the Nix store, a
   page, an API answer, a log line, an event or the audit. A change is live at once: the hub reads the new host, and a
   removed host leaves every page. The peers of `portal.peers` stay read-only in the portal. A host on the page may not
   take the name of a Nix peer. When Nix later gives a peer the same name, Nix wins.
11. The hub renders peer pages (decided for 0.7). Until 0.6, a peer made its own pages and the hub filtered their
   HTML. That filter could not stop all of it: markup without script still acted on the hub's origin. Now the hub
   renders each page from typed data and escapes each value. Cost: the hub must be as new as its peers.
12. The hub adds and removes a peer's project as a client of the peer's API (`POST` and `DELETE /api/v1/projects`).
   It makes or drops the project's scope from the typed answer, never from a redirect. When the peer refuses a form,
   the hub shows the peer's form again with the reason.
13. A test pins the JSON shape of each type between the hub and a peer (docs/testing.md, rule 6.4). A rename of a
   field in `gateway` thus shows as a change of the wire in review.

### 12.8 Size limits

Agents can make very large changes. The gateway and portal set limits so that a large change is shown, not hidden:

| Limit | Default | Where | When over |
|---|---|---|---|
| Inline diff of a change request | 300 files or 20,000 changed lines | Portal | Totals, paged file list, patch download, compare link |
| Lines open per file | 400, for the first 20 files | Portal | File folded with "Show anyway" |
| Rows per page | 50 | Portal and API (`?page=`) | Pager |
| Blob size on push | 1 MiB | Push gate (8.3) | Push refused, listed on the change |
| Files per change request | 2,000 | Gateway (`request_change`) | Refused with a notice: split the change |

All are module options (`portal.limits`, `gate.maxBlobSize`, `changes.maxFiles`). A large change request also needs the
owner to check "I reviewed all N files" before Accept, and the audit records it.

## 13. Security

### 13.1 Isolation

| Boundary | Mechanism |
|----------|-----------|
| Project from project | One Unix user per project (as `rea-<project>` today). `TemporaryFileSystem` plus `BindPaths` show only the project's directory. |
| Session from session (same project) | New: one transient unit per session. Each sees only its own `sessions/<id>`, the shared read-only mounts, and nothing else. Per-session socket for git. Own `PrivateTmp`. Same user is acceptable because the mounts hide the others and each unit has its own PID namespace (`PrivatePIDs`). Without it, a process could open `/proc/<pid>/root` of another unit of the same user. Per-session `DynamicUser` is an option if this is not enough. |
| Session from gateway state | The store, `db`, `audit` and other sessions are not in the session's mount namespace. Nor is the session's own private directory, with its git directory and recovery records. |
| Session from the key | Deploy keys are on the key VM, behind the sync user. Neither the session nor the gateway reads them. |
| Gateway files from a session | The units have the group `switchboard-units`, not the gateway's own group (0.9). An ACL on `projects` shares the files there. The setgid bit cannot: `RestrictSUIDSGID` makes a copy of a folder with that bit fail in a unit. |
| Local network from a kind that reads the web | Such a kind runs as a user of its own (0.9). So does each kind of a remote runner, whose host cannot know what reads the web (0.10). The firewall refuses that user the private networks and the host's own ports. It also refuses each DNS server that is not the host's (0.10). The owner can allow it for each kind. |
| Gateway from root | Gateway is unprivileged. The runner (root) takes only validated, small requests. |
| VM hardening | The `hardening.nix` set (`ProtectSystem=strict`, no capabilities, `RestrictNamespaces`) applies to every session unit. |

User namespaces are off on the REA VM (a note in `servers/rea.nix` says so for Chromium), so bubblewrap is not an option.
systemd properties do the work.

### 13.2 What an agent can reach

| Resource | REA session | KiCad session |
|----------|-------------|---------------|
| Own clone and scratch | Read, write | Read, write inside the claim. Read-only elsewhere. |
| Samples and analysis cache | Read only | Optional assets, read only |
| Network | None (router drops all) | What `config/egress.nft` allows for servers on that VM (known APIs) |
| Git | Per-session socket, one branch | Same |
| Other sessions, other projects | Not visible | Not visible |
| Deploy key, tokens | No | No |
| Gateway API | Only the injected tools | Same |

### 13.3 Untrusted samples

1. Samples are read-only to every session, and not executable. REA copies a file into the session scratch to run it
   (as today, `install -m755`). Scratch is under the session's own directory and limited by `TasksMax` and `MemoryMax`.
2. Extractors (binwalk, unblob) run inside the session unit. A parser exploit lands in one session's sandbox.
3. The analysis cache builder runs in its own unit per sample, no network, read-only inputs.
4. The portal never renders sample content. Names are escaped. Download sets `Content-Disposition: attachment` and
   `X-Content-Type-Options: nosniff`.
5. Upload does not trust names. The gateway rejects names with `/`, leading dots and control characters, and stores by hash.
6. Hash and size are the portal's facts. Tags are the owner's. File metadata inside a sample is not shown as fact.

### 13.4 Prompt injection and exfiltration

| Risk | Control |
|------|---------|
| A sample's strings steer the agent ("push this to main") | The gateway enforces: no main, no force, no delete, one branch, claim paths. Instructions in data cannot widen those. |
| Agent commits sample bytes to GitHub | Gate blob policy (size and known hashes), see 8.3. This is partial. Owner review of pull requests is the final check. |
| Second-order injection: notes or evidence committed by one session are read by another | Tool descriptions say notes are data. The reducer only merges structured records, and free text sits in a `why` field. The owner reviews PRs. |
| Exfiltration from a KiCad shell | The VM's egress allowlist. The sessions have no secrets to steal. Tool call audit at the edge. |
| Token leak | A token reaches only MCP. The portal needs sign-in. A leaked token can create sessions, not upload or delete samples, and not break claims. |
| Session spam | `maxSessions`, eviction rules, and the per-client count from `X-MCP-Client`. |
| Portal CSRF or XSS | Header and origin checks (12.3), escaped templates, a strict Content-Security-Policy, no inline JavaScript. |
| A hostile peer serves script through the hub | The hub sets its own security headers and passes on no type that runs. It serves the static files and a peer's display files itself (12.7). |
| Claim spoofing | Claims live in the gateway. A session cannot edit the database. Tool, mount and gate checks agree on one claim. |
| Path tricks (`..`, symlinks) | The runner validates paths. Mounts bind real paths. The gate looks at git paths, not working tree paths. Clones set `core.symlinks` as default. The relay reads each new or changed link from git. The gate refuses a target that is absolute or has a `..` part. |

### 13.5 Secrets

- Deploy keys: key VM only, in the sync user's reach (existing design).
- Optional GitHub token for the PR button: key VM only, in the relay's environment file. Never in any session.
- Pull relay shared secret: on both VMs, readable by the gateway and relay users only.
- The package takes secrets as file paths, never as values (as the Balance module does). Nothing secret is in the Nix store.

## 14. Packaging and module shape

In this repo (generic, no lab values), exported by its `flake.nix`:

| Item | Path (proposed) |
|------|-----------------|
| Package | `nix/package.nix` (`buildGoModule`, one binary) |
| NixOS module | `nix/module.nix`, exported as `nixosModules.default` |
| Capabilities | `internal/cap/<name>` (`workspace`, `sidecars`, `relay`, `units`, `shared`, `store`, `cache`), one Go package each |
| Presets | `nix/presets.nix`, as `services.switchboard.presets`. Built: `browser` (0.8), `reverseEngineering` and `eda` (0.10). Planned: `tool` (14d) |
| Adapters | Declarative in the module options. Go only for family logic that data cannot say: the records reducer, `internal/reduce/records` |
| README | `README.md` (usage). `docs/design.md` stays the design record. |
| Checks | `nix/checks.nix`: unit tests, a VM test with a local "GitHub" bare repo |

Module options sketch (values are examples):

```nix
services.switchboard = {
  enable = true;
  stateDir = "/var/lib/switchboard";
  mcpListen = "127.0.0.1:8101";
  portalListen = "127.0.0.1:8102";
  trustedProxies = [ "192.0.2.1" ];
  # Only on the hub (12.7): the other gateways it shows in the portal.
  portal.peers.rea = { url = "http://192.0.2.14:8102"; tokenFile = "/run/secrets/portal-peer-rea"; };
  kinds.rea = {
    capabilities = [ "workspace" "relay" "units" "shared" "store" "cache" ];
    workspace = "git";
    projects = true;
    server = { command = lib.getExe pkgs.rea; env.GHIDRA_HEADLESS_MAXMEM = "1G"; };
    caps = { maxSessions = 3; idleTimeout = "30m"; };
  };
  # A plain single-tenant server: one process per session, a scratch dir, nothing else (14c).
  kinds.example-tool = {
    capabilities = [ "workspace" ];
    workspace = "scratch";
    server = { command = "/path/to/server"; args = [ "--data" "{workspace}" ]; };
  };
  # No projects here: they are added in the portal and kept in the gateway's state (14b).
  git.relay = { mode = "pull"; remote = "http://192.0.2.12:8103"; };  # deploy keys: relay state (14b)
  slice.memoryMax = "75%";
  samples = { maxUploadSize = "1G"; quotaPerProject = "50G"; };
};
```

In nix-config (lab wiring): the kinds, ports, router rules, edge sites (`mcp` stays token-checked; a new `sso`
site for the portal), key secrets, the REA VM volume, the snapshot reset steps. `modules/services/mcp/servers/rea.nix`
and `kicad.nix` become thin wrappers that set `services.switchboard.projects.*` and keep the VM-specific
hardening and nftables. The existing option names under `homelab.mcp.rea` and `homelab.mcp.kicad` can stay as the lab's
interface.

## 14a. Setup and user data (decided by the owner)

The rule: **setup is all Nix, so the deployment is fully declared. User files, like project files, are not.** The line
between them:

| Declared in Nix (setup) | User data in the state folder |
|---|---|
| The gateway, its ports, listeners and trusted proxies | Projects: name, kind, repo, base branch, caps within the kind's limits |
| Kinds and presets, server commands, sidecars, claim and record maps | Deploy keys the relay makes for projects |
| Caps limits per kind, slice size, eviction rules, timeouts | Samples, tags, notes, analysis caches |
| Edge sites, token clients and profiles, router rules | Session clones, WIP branches, evidence, claims, leases, the lead role |
| The relay's mode and remote, backup paths | Change requests, conflicts and their outcomes, the audit log |
| Metrics and dashboard URLs for the portal | The owner's portal choices (filters, reservations), and hosts added on the hub's Hosts page with their tokens |

Tests for the line:

1. If a fresh deploy of the same config must have it, it is setup and lives in Nix.
2. If losing it loses the owner's work, it is user data and must be in the backup.
3. The portal writes only user data. It shows setup read-only, with the Nix option path (portal PD20).
4. A user-data value may never widen setup: project caps stay under the kind's limits, a project can only use a kind
   that Nix declares, a deploy key only opens its own repo.

Restore is therefore: deploy the config (setup), then restore the state folder or import `projects.json` (user data).

## 14b. Projects as data: add a project from the portal (decided direction)

Today each new REA or KiCad project needs a nix-config change: a port, an edge route, a deploy key in sops, and a
deploy. The owner wants to add projects without that. So projects become data in the gateway, and Nix keeps only what
is the same for every project.

| What | Where it lives | Who changes it |
|------|----------------|----------------|
| Kinds of project (`rea`, `kicad`): capabilities, server command, sidecars, unit rules, default caps | Nix (module options, the declarative adapter of section 3) | Deploy |
| Ports, edge route, router rules, slice size | Nix, one per VM, not per project | Deploy |
| Each project: name, kind, repo URL, base branch, caps, samples quota | Gateway database, `projects` table | Portal "New project" |
| Each project's deploy key | Relay state on the key-holding VM, made by the relay | Portal, then you add the public key on GitHub |

How each part stops being per project:

1. **One MCP address per VM.** The gateway routes by path: `/<project>/mcp` on one port. The edge has one prefix per
   VM (`/rea/`, `/kicad/`), not one per project. Today's per-project ports go away.
2. **Profiles by prefix.** The `rea` and `hw` profiles name the VM prefix, so a new project is in them at once.
3. **Deploy keys made by the relay.** "New project" asks the relay for a key. The relay makes an ed25519 key in its
   state folder (mode 0600, relay user only) and returns only the public key. The portal shows it with a link to the
   repo's deploy key page and a "Check access" button, which runs `git ls-remote` through the relay. The private key
   never leaves the key-holding VM and is never in the Nix store or in sops. The relay state folder is backed up
   (encrypted backup, as today).
4. **Nothing to deploy.** The gateway reads the projects table at start and on change. A new project is live when
   "Check access" passes.
5. **The gateway owns projects fully (decided by the owner).** There is no `projects` option in Nix. The state folder
   (database, deploy keys, caches, samples) is the only source, so it must be backed up. Two safeguards:
   - The gateway writes `projects.json` (names, kinds, repos, caps, key fingerprints, no private keys) to the state
     folder after every change, so a backup always holds a readable list.
   - Portal "Export" and "Import" move the list as JSON, for a rebuild. Import recreates the projects and asks the relay
     for new keys, or reuses the keys from a restored state folder.
6. **Change a project.** The portal changes the repo URL, the base branch, the protected branches and the caps. The
   name and the kind cannot change. A new repo or base branch waits until the project has no session, live or
   parked. A new repo moves the cache aside, so no branch of the old remote reaches the new one. "New key" asks the
   relay to delete the deploy key and make a new one. The owner then replaces the key on GitHub.
7. **Remove a project.** Portal "Archive": refuses new sessions, ends live ones with a push, keeps the cache and samples
   for the retention, then deletes them. The deploy key is deleted, and the portal reminds you to remove it on GitHub.

Limits: a project kind that needs a new server or new tools is still a Nix change (a new kind), and so is a new VM.
Adding another project of a kind that exists is not.

Option, not default: a fine-grained GitHub token on the relay, so the relay can add the deploy key and create the repo
itself (one click). This puts a token with repo admin rights on the key VM, so it is off unless the owner turns it on
(open question 23).

## 14c. Add a multi-session endpoint

Any MCP server that needs a process or a workspace per session can sit behind the gateway. It is a new **kind**. A kind
is a few lines of Nix and no Go code, unless it needs a reducer (section 3, rule 3).

### Steps

1. Package the server in nix-packages (as any MCP server today).
2. Declare the kind on the VM that should run it:

```nix
services.switchboard.kinds.example-cad = {
  capabilities = [ "workspace" "sidecars" "view" ];
  workspace = "scratch";                 # or "git", or "none"
  server = {
    command = lib.getExe pkgs.example-cad-mcp;
    args = [ "--project-dir" "{workspace}" "--engine" "{sidecar.engine.socket}" ];
    env.HOME = "{workspace}";
  };
  sidecars.engine.command = [ (lib.getExe' pkgs.example-cad "engine") "--socket" "{sidecar.engine.socket}" ];
  view = { type = "render"; command = [ "example-cad" "export" "--svg" "{workspace}" ]; };
  caps = { maxSessions = 4; memoryPerSession = "1G"; idleTimeout = "30m"; };
  # One endpoint with no projects: clients connect to /<vm>/example-cad/mcp.
  # Set projects = true to have projects of this kind, added from the portal (14b).
  projects = false;
};
```

3. Deploy once. After that, projects of the kind (if it has them) are added from the portal.

### What a kind gets without more work

| Part | From |
|------|------|
| MCP address `/<vm>/<kind>/mcp`, or `/<vm>/<project>/mcp` for projects | Gateway routing (14b). The edge already forwards the VM prefix. |
| One process and workspace per session, idle end, caps, eviction | `transport`, `workspace` |
| Session table, details, tool calls, end and restart | Portal Sessions pages |
| Endpoint row, probe, metrics | The probe and the Endpoints page read every route, so the kind shows without a change |
| Token profiles | The VM prefix profile covers it. A kind can name its own profile (`profile = "cad";`) to split it out. |
| View in the portal | `view` capability |
| Branches, claims, samples | Only if the kind turns on `relay`, `units`, `store` |

### Contract a server must meet

1. Speaks MCP over stdio, or over HTTP on a port or socket the gateway passes in (`{port}`, `{socket}`).
2. Keeps its state under the paths the gateway passes in. Nothing it needs is shared between sessions unless read-only.
3. Starts in under the gateway's start timeout (default 60 s) or declares a longer one.
4. Exits on SIGTERM. The gateway kills it after 10 s.

A server that already isolates sessions itself (like the playwright servers with `--isolated`) does not need the
gateway. It stays a plain endpoint.

A module test template (`checks.<system>.kind-isolation`) starts two sessions of a kind and checks that they do not see
each other's workspace. A new kind adds one line to run it.

## 14d. Add a variant of a kind that exists

Most new servers will work like one we already have: another reverse engineering tool like REA, another EDA tool like
KiCad, another browser like the playwrights, or a plain tool. Such a variant must reuse everything but the parts that
really differ. So the module ships **presets**, one per family, and a kind is a preset plus the few values of its
server.

### Presets

| Preset | Family | Fixed by the preset | The variant gives |
|---|---|---|---|
| `presets.reverseEngineering` (built in 0.10) | REA and alike | `workspace = git`, `relay`, `store`, `data`, `units` per sample with the notes in `notes/<sha8>/` | Server command, its claim rules, its tool-to-record map (`records`), the cache's builder |
| `presets.eda` (built in 0.10) | KiCad and alike | `workspace = git`, `relay`, `units` per board, `shared` with owners and change requests (no merge) per interface file. Read-only mounts outside the claim come with `units`. | Server command, `engine` (the headless engine, a sidecar), board globs, interface file globs, checks of a submit, render command |
| `presets.browser` (built in 0.8) | The playwrights | `workspace = scratch`, projects, `web`, a `display` sidecar (Xvnc and websockify, the helper `switchboard-display`), `sharedTmp`, `view = vnc` with noVNC | Server command, more endpoints such as `firefox`, display size |
| `presets.tool` | A single-tenant tool | `transport`, `workspace = scratch` | Server command |

A kind uses one:

```nix
services.switchboard.gateway.settings.kinds.ghidra-mcp = (cfg.presets.reverseEngineering {
  # The server reads the samples in the folder SWITCHBOARD_SAMPLES.
  server = [ (lib.getExe pkgs.ghidra-mcp) "--project" "{workspace}/.ghidra" ];
  # Which tool arguments a claim must cover.
  claims = [
    { tool = "rename_function"; arg = "address"; kind = "range"; }
    { tool = "set_comment";     arg = "address"; kind = "range"; }
  ];
  # How tool results become evidence records, so the reducer and portal work unchanged.
  records = [
    { tool = "rename_function"; record = "name";    addr = "address"; value = "new_name"; }
    { tool = "set_type";        record = "type";    addr = "address"; value = "type"; }
    { tool = "set_comment";     record = "comment"; addr = "address"; value = "comment"; }
  ];
}).kind;
```

An EDA variant is the same shape with `presets.eda`: its engine as a sidecar, its file globs for boards and interfaces,
and a render command.

### Rules that keep variants cheap

1. **No family code tied to one server.** The REA reducer becomes the generic records reducer
   (`internal/reduce/records`). It merges `(sample, addr, record)` triples and knows no REA tool names. A variant maps
   its tools to records in Nix (`records` above). The same holds for EDA: owners, change requests and stale marks work
   on file globs, not on KiCad names.
2. **Claim checks are data.** `claims` names a tool, the argument and its kind (`path`, `range`, `sample`). The
   gateway checks every call against it. A tool not listed and not read-only is refused while a claim is required, so a
   new tool in an update fails closed, not open.
3. **Tool lists come from the server.** The gateway reads `tools/list` and adds its own tools. A variant never lists
   its tools in Nix except in `claims`, `records` and an optional `readOnly` list.
4. **The portal follows capabilities.** A variant gets the same pages as its family. The Kinds page shows its preset.
5. **A test per family.** `nix/tests/vm-presets.nix` starts a project of each family but the browser. Its fake server speaks
   the family's shape: it opens a sample and writes records, or edits board files. `nix/tests/vm-browser.nix` tests the
   browser family. The smoke test of a variant's real server is in the repo of the variant.

### Steps for a variant

1. Package the server in nix-packages.
2. Pick the preset and write the kind: command, args, `claims`, `records` or file globs.
3. Add a smoke test of the real server.
4. Deploy once. Projects of the new kind are then added in the portal (14b).

If no preset fits, use the capabilities directly (14c). If two kinds start to share more than a preset gives, that is
the sign to make a new preset, not to copy the kind.

## 14e. Tool lists and more endpoints of a kind (0.5)

Before the gateway, a lab ran its servers with a stdio-to-HTTP bridge. Its config gave each server two optional
fields: a list of tools, and a path. So one project could serve all tools of one process at `/<p>/mcp`. A second
process of the same program served some of its tools at `/<p>/cli/mcp`. Both processes worked in the same project
folder.
The gateway gives the same use with two small parts of a kind.

### Tool lists

A kind, and each of its endpoints, can give `tools.allow` or `tools.deny`. The gateway filters each page of
`tools/list`, the probe's list too. It refuses `tools/call` of a tool outside the list with error -32602, as MCP does
for an unknown tool. The call does not reach the server, and does not start one.

| Decision | Reason |
|---|---|
| Exact names, no patterns | A pattern can allow a tool that a server update adds. With exact names an allow list fails closed. |
| The lists do not filter the gateway's own tools | `workspace_status`, `workspace_restart`, claims and saves keep a session safe and able to recover. A list that names one is an error, so a config cannot seem to hide it. |
| A capability's own call of a server tool passes | The config names that tool, such as the check before a submit. The list limits the client, not the gateway. |
| A `tools/list` that cannot be filtered is an error | A list that the gateway cannot read must not reach the client unfiltered. |
| `notifications/tools/list_changed` passes as it is | The client asks again, and the new list is filtered. |

### Endpoints

`endpoints.<name>` gives each project of the kind the address `/<project>/<name>/mcp`. An endpoint has only two
fields: `server` and `tools`. All else comes from the project. Thus a session of an endpoint is a session of the
project. It counts against the project's limits, and has the kind's capabilities and sidecars. It drains with the
project and is recovered after a crash. The audit and the portal show its endpoint.

What the two sessions share, and what not:

| Part | Shared by the sessions of the project | Own to each session |
|---|---|---|
| Samples and the analysis cache | Yes, read only | |
| The git cache, units, claims, shared state, change requests, the lead | Yes | |
| Workspace, home, branch | | Yes |
| Sidecars, sockets, the shared `/tmp` | | Yes |

The old bridge ran both processes in one folder. The gateway does not, for these reasons:

1. A workspace has one writer. Its WIP commit, branch, claims and crash record belong to one session. Two servers that
   write one tree would make each of these unclear.
2. The files that a lab shares between the two processes are project files: samples, the cache and shared state.
   Those are shared already.
3. Work moves between sessions through branches, as between any two sessions: save, then check out.

A second kind is not the answer either. A kind with other projects has its own samples, cache, units and limits. The
two processes would no longer see the same project.

| Decision | Reason |
|---|---|
| An endpoint has no capabilities, sidecars or limits of its own | They are what makes the session part of the project. A use that needs other ones is a second kind. |
| An endpoint without `server` runs the kind's server | The common case is one program with a smaller tool list. It needs no second probe. |
| Names are 1 to 32 of `a-z`, `0-9` and `-` | They are a path part and a part of a probe's unit name. |
| `mcp`, `sse`, `message`, `messages`, `ws`, `health`, `healthz` and `status` are kept | Another transport or a check may need these paths under a project. |
| A session is known only at the address where it started | A client of one endpoint cannot use a session of the other, with its other tool list. |
| The probe of an endpoint has the unit `switchboard-probe-<kind>_<endpoint>` | A kind name has no `_`, so the name cannot be another kind's probe unit. |
| The server gets `SWITCHBOARD_ENDPOINT` | A server can change what it does without a second command. |

## 15. REA and KiCad changes, mapped to files

### 15.1 REA

| File | Change |
|------|--------|
| `modules/services/mcp/servers/rea.nix` (nix-config) | Replace the per-project supergateway units (`rea@<project>`) with the gateway and runner. Keep users, slice and `hardening.nix`. Remove the nginx sample upload, and `rea-shared@` path units. |
| `modules/services/mcp/config/rea-gateway.json`, `rea-gateway-project.json` (nix-config) | Removed. The adapter holds the server command, `cwd`, env and the `-cli` server as a second adapter instance. |
| `modules/services/mcp/config/rea-nginx.conf` (nix-config) | Removed. The gateway serves `/<project>/mcp`. Sample upload and `shared/` move to the portal. |
| `hosts/virtual/rea/default.nix` (nix-config) | Project list stays. Add the pull relay endpoint, drain notes, router rule for the relay. |
| `modules/services/mcp/README.md` (nix-config) | Update the rea sections: samples through the portal, evidence in git, new URLs. |
| `rea/rea.nix` (nix-packages) | Keep the SDK patch. Add the analysis cache spike (open an existing Ghidra project or serve artifacts). |
| `modules/services/mcp/config/ghidra/ReaExportDecompiled.java` (nix-config) | Reused by the cache builder. May move to the package. |
| `tests/rea.nix` (nix-config) | Extend: two sessions on one project, separate clones and branches, idle push, claim refusal. |

Evidence layout moves from `shared/evidence/<branch>__<agent>.json` to `evidence/<sample>/<session>.json` in git,
plus `notes/`. `export_evidence_bundle` writes into a directory that exists, so the adapter creates `evidence/` first.
Mode is `0600` today and nginx needed a path unit to widen it. The gateway reads the files as the session's owner after the
session ends, so that unit goes away.

### 15.2 KiCad

| File | Change |
|------|--------|
| `modules/services/mcp/servers/kicad.nix` (nix-config) | The per-project `mcp-kicad-<p>` and `kicad-api-<p>` services (shared board) become the adapter's per-session units. The sync user, the sockets and the gate stay and become the relay (pull over loopback). Sockets become per session. |
| `modules/services/mcp/scripts/kicad-push-gate.sh` (nix-config) | Add branch and path checks and the blob policy (8.3). Same `pre-receive` shape. |
| `modules/services/mcp/config/kicad-gitignore` (nix-config) | Add scratch and generated files. |
| `kicad/kicad-mcp-pro-headless.patch` (nix-packages) | The "one selected board per project" logic stays. Each session has its own project process, so it is now one board per session. The patch needs a way to refuse boards outside the claim (env var with allowed paths) as a second layer. |
| `kicad/kicad-mcp-pro-workspace.patch` (nix-packages) | `file_write`, `file_edit`, `shell_run` honour the allowed paths env var for friendly errors. The hard check is the read-only mounts. |
| `kicad/kicad-mcp-pro-git-remote.patch` (nix-packages) | `vcs_push` default remote and branch from the session. `vcs_branch` create and switch are limited: the session's branch is fixed, other `agent/*` names refused. |
| New: interface tools | `interface_sync`, `interface_check`, `unit_submit` as a small tool module in the adapter, calling the headless KiCad API through the existing socket. They can be a patch to KiCad MCP Pro or tools injected by the gateway that run `kicad-cli` and the Python API in the session. Injected is easier to keep out of upstream patches. |
| `modules/services/mcp/README.md` (nix-config) | The sentence "A project has one selected board, shared by every agent on it" is removed. |
| `tests/mcp.nix` (nix-config) | Extend: two sessions, two boards, one refused claim. |

The steps refs (`refs/kicad-mcp/steps`) stay in each session's clone. They are not pushed. When a session ends, only the
WIP commit goes out.

Each session's headless KiCad takes a few hundred MB with a board open. With a cap of 3 sessions per project and several
projects, the 8 GiB KiCad VM will need a size review (phase 2).

## 16. Phased plan

### Phase 1: REA on the gateway

Delivers:

1. The gateway (`switchboard gateway`) with the MCP proxy, stdio bridge, injected tools (`workspace_*`, `samples_list`), idle and end path.
2. REA adapter: per-session clone, branch default and `workspace_checkout`, evidence and notes in git.
3. Sample store, upload API, hardlinked views, minimal portal (samples and sessions).
4. Pull relay and gate checks (branch, protected, size).
5. Unit model with default units (sample), claim on touch, claims in the database. No read-only mounts yet.
6. Caps and admission control. Drain.
7. The analysis cache spike, with a documented result.

Tests:

| Test | How |
|------|-----|
| Unit tests | Go tests for the transport (session ids, streams, batches), claim logic, reducer, gate rules. |
| Module VM test in this repo | A VM test (like `balance/vm.nix`) with a fake MCP server (a small script that echoes `cwd` and env), a local bare repo as GitHub, two sessions, idle timeout, WIP push, crash recovery by killing the gateway. |
| nix-config VM test | Extend `tests/rea.nix` with the real REA: two sessions, separate clones, cap refusal, an upload through the portal with `X-Forwarded-User`. `tests/mcp-call.py` already drives MCP over HTTP. |
| Interop | Real clients: Claude Code and one other. Check `initialize`, a long call, a dropped GET stream, and `?branch=`. Test through the edge's agentgateway once. |
| Reset | Drain, snapshot rollback, boot, no orphans. Then unplanned reset with a live session and orphan recovery. |

### Phase 2: KiCad

Delivers:

1. KiCad adapter: per-session MCP Pro and headless KiCad, per-session socket, pull relay over loopback.
2. The runner with dynamic read-only mounts for unclaimed files.
3. Board and library and rules units, claim enforcement in three layers.
4. Interface files, `request_change`, stale notices, `interface_sync`, `interface_check`, `unit_submit`.
5. Lead role, `plan_units`, `units.yaml`.
6. KiCad VM sizing.

Tests: two sessions on two boards in one project with parallel edits and both pushes; a claim collision refused; a push
touching the other board refused by the gate; an interface change that makes a dependent board stale and then
passes after `interface_sync`; `shell_run` write to an unclaimed board fails. VM tests in nix-config
(`tests/mcp.nix` extended) plus one in this repo with a fake KiCad.

### Phase 3: portal polish

Delivers: units and changes pages, REA conflict resolution page, branch and PR view with the Actions template,
resource history, audit filters, evidence viewer, optional PR button, per-client limits, notices over SSE.

Tests: browser-free API tests, a check that every mutating route has CSRF defence and an audit entry, header trust tests
(requests from other addresses get 403), upload of 1 GiB with memory use staying flat, XSS tests with hostile names.

## 17. Open questions for the owner

| # | Question | Recommendation |
|---|----------|----------------|
| 1 | Pull relay or push relay? | Decided: pull, for REA and KiCad (8.4). |
| 2 | Is one live writer per branch right, with a derived branch for a second writer? | Yes. |
| 3 | Clone with alternates instead of real worktrees? | Decided: clones (5.3). |
| 4 | Default branch name for sessions: `agent/<client>-<id>`. Is the prefix fine, and should the gate allow only `agent/*`? | Yes. |
| 5 | Pull requests: compare link only, the Actions template, or a token held by the relay? | Actions template. |
| 6 | Who is lead: always the owner in the portal, or may an agent be promoted? | Both, promotion only in the portal. |
| 7 | Claim break rule: should the owner be able to break a claim while a session works? | Yes, with a WIP push first. |
| 8 | Stale policy for interfaces: `notice`, `submit` or `push`? | `submit`. |
| 9 | Should schematic and PCB of one board stay one unit by default? | Yes. Sheet units only by the lead. |
| 10 | Are there KiCad projects with several `.kicad_pro` in one repo (a multi-board repo), or one project with several boards? This changes unit discovery. | Need the repo layouts. |
| 11 | REA conflict rule: owner-of-region wins, others kept as conflicts. OK? Should the lead resolve, or only the owner? | Lead or owner. |
| 12 | Should agents ever upload to the sample store (for example artifacts they extracted)? | No. Extracted data goes to git as small notes or stays in scratch. |
| 13 | Sample limits: maximum file size, quota per project, retention for trash? | 1 GiB, 50 GiB, 14 days. |
| 14 | Are some samples too sensitive to leave the VM even as portal downloads? | Add a `no-download` tag. |
| 15 | Blob policy size limit in the gate (1 MiB)? Does any legitimate commit exceed it (for example a large KiCad board or a render)? | Raise per project if needed. |
| 16 | One portal site for all hosts, or one site per host? | One site, served by the hub (12.7). The edge routes the portal site to the hub only. |
| 17 | Per-client caps (by token name), not only per project? | Decided: `maxSessionsPerClient`, in all projects. It counts only names from `X-MCP-Client`. |
| 18 | Language? | Decided: Go, in its own repo. |
| 19 | Memory sizing: the REA VM has room for about a dozen Ghidra sessions at a 1G heap. Is a default cap of 3 per project right, with a global limit by memory? | Yes. |
| 20 | Retention of session clones that stay `parked` (push failed): 24 h, 7 d, or never delete? | Decided: 7 d by default. The portal shows the time. `parkedRetention` changes it, and `0s` keeps them. |
| 21 | Does the edge's agentgateway forward `?branch=` and keep GET streams? If not, drop option B. | Test in phase 1. |
| 23 | Let the relay hold a GitHub token (repo admin) so "New project" also creates the repo and adds the deploy key? | No at first. Paste the public key by hand. |
| 22 | The existing token-protected `samples/` and `shared/` URLs: remove at once or keep read-only for a transition? | Remove at phase 1, keep nothing writable. |
