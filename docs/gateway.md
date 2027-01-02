# Gateway

This document tells you how to run the gateway and what it does today. The design is in [design.md](design.md), sections 3, 5 and 6.

## 1. Status

Version 0.2 holds most of phase 1 and the parts marked 0.2. This table shows each part and its state.

| Part | State |
|---|---|
| MCP transport: Streamable HTTP to the client, stdio to the server | Done |
| One server process for each session, started on the first call that needs it | Done |
| Injected tools `workspace_status` and `workspace_restart` | Done |
| Idle end, client `DELETE`, crash detection, restart | Done |
| Session limit for each project | Done |
| Kinds in the config, projects as data in the state folder | Done |
| Workspace capability: scratch, or a git clone on a branch of its own | Done |
| `workspace_checkout`, `workspace_save`, `?branch=`, one writer per branch | Done |
| WIP commit on the end path, parked session when it fails | Done |
| Push to the remote through the relay, with the gate checks | Done. See [relay.md](relay.md). |
| Sample store and `samples_list`. The gate refuses a push that holds a sample. | Done. See section 9. |
| Portal: projects, sessions, kinds, samples, audit, live updates | Done. See section 10. |
| Units and claims: claim on touch, `list_units`, `claim_unit`, `release_unit`, the gate's path check | Done. See section 11. |
| Admission by memory, eviction of an idle session, drain | Done. See section 12. |
| Client names from the edge, and a session limit for each client | Done in 0.3.1. See section 12.1. |
| Crash recovery after a gateway restart | Done. See section 13. |
| Runner with transient systemd units | Done in 0.2. See section 15. Without it, the gateway starts each server as its own child process. |
| Sidecars: more processes for each session, with a socket each | Done in 0.2. See section 4.1. |
| Shared state: owners, change requests, stale units and notices | Done in 0.2. See section 11.1. |
| Lead role, `plan_units`, the plan file and reservations | Done in 0.2. See section 11.2. |
| Analysis cache: one build for each sample, read only for sessions | Done in 0.2. See section 9.1. |
| `unit_submit`, ready marks and the `staleness` setting | Done in 0.2. See section 11.3. |
| Read-only mounts of the units that a session does not hold | Done in 0.2, with the runner. See section 11.4. |
| Units that cover ranges of addresses, and the `range` claim kind | Done in 0.2. See section 11. |
| Records and the generic records reducer | Done in 0.2. See section 11.5. |
| Portal: change requests, record conflicts, branches and evidence | Done in 0.2. See section 10. |
| Use of memory and CPU for each server, with 24 hours in the portal | Done in 0.2. See section 10. |
| Drain for each project | Done in 0.3. See section 12. |
| Portal: several hosts, with the Hosts page | Done in 0.3. See section 10.1. |
| Portal: views of the `vnc` and `render` types | Done in 0.3. See section 10.3. |
| Portal: the Endpoints page, from the metrics store | Done in 0.3. See section 10.2. |
| Deploy keys that the relay makes, the deploy key panel and the access check | Done in 0.3. See section 10 and [relay.md](relay.md), section 5. |
| Tool lists of a kind, and more endpoints for each project | Done in 0.5. See sections 3.1 and 3.2. |
| Scopes with a key, profiles, the rule of web and data, the edge's check and the gateway's own check | Done in 0.5. See section 10.4. |

## 2. Run it

```bash
switchboard gateway -config /etc/switchboard/gateway.json
```

The gateway writes JSON log lines to standard error. SIGTERM or SIGINT ends every session, then the process.

At start, the gateway runs the server of each kind once. It also runs each endpoint's own server, see section 3.2. It reads the server's capabilities and tools, then stops it. This is the probe. When a probe fails, the gateway does not start. With a runner, the gateway starts first, and probes the kinds of the runner each time it connects. See section 16.1.

### 2.1 Check a config

```bash
switchboard gateway -config /etc/switchboard/gateway.json -check
```

With `-check`, the gateway reads and checks the config the same way as a start, then exits. It does not start. A valid config gives exit code 0 and one line on standard output. A config with problems gives exit code 1 and one line for each problem on standard error. The check finds the problem of each part of the config: the top fields, each kind, the runner, the remote runners, the relay and the portal.

The check reads only the config file. It can run where the host is not ready, such as in a Nix build. These checks of the host stay at start:

- The state folder, with the projects, the limits and the audit log
- The secret files and the token files
- The folder of each `view.web`
- The listen addresses, and the runner's socket
- The probe of each kind's server
- The certificate of `runners`, and the kinds that each remote runner offers when it connects

The NixOS module runs the check when the system builds. See [nixos.md](nixos.md), section 2.

## 3. Config file

The config is one JSON file. The NixOS module writes it, see [nixos.md](nixos.md). An unknown field is an error. The config holds kinds. A kind is one type of MCP server and the capabilities that it uses.

```json
{
  "listen": "127.0.0.1:8411",
  "stateDir": "/var/lib/switchboard",
  "allowedOrigins": ["https://portal.example"],
  "kinds": {
    "firmware": {
      "capabilities": ["workspace"],
      "workspace": "git",
      "projects": true,
      "server": {
        "command": ["/run/current-system/sw/bin/my-mcp-server", "--root", "{workspace}"],
        "env": {"PATH": "/run/current-system/sw/bin", "HOME": "{home}"}
      },
      "idleTimeout": "30m",
      "callTimeout": "1h",
      "stopGrace": "10s",
      "maxSessions": 3
    },
    "notes": {
      "capabilities": ["workspace"],
      "server": {"command": ["/run/current-system/sw/bin/notes-mcp"]}
    }
  }
}
```

| Field | Default | Meaning |
|---|---|---|
| `listen` | Required | The address of the MCP listener |
| `trustedProxies` | None | The addresses or CIDR prefixes of the edge in front of the MCP listener. From them, `X-MCP-Client` names the client. See section 12.1. |
| `maxSessionsPerClient` | None | The live sessions that one client, named by the edge, can hold in all projects. See section 12.1. |
| `sessionsPerClientBy` | `client` | `client` or `user`. With `user`, `maxSessionsPerClient` counts the sessions of a token's user, in all scopes. See section 10.4. |
| `scopes` | `optional` | `optional` or `required`. With `required`, each request needs a scope from the edge that holds its project. See section 10.4. |
| `callLog` | `full` | `full`, `no-arguments` or `off`. What the log holds of each tool call. See section 12.4. |
| `stateDir` | Required | An absolute path. It holds projects, caches and session directories. |
| `allowedOrigins` | None | Browser origins that may call the gateway. A request without an `Origin` header is always allowed. |
| `maxBody` | 4 MiB | The largest request body, in bytes |
| `git` | `git` | The git executable |
| `relay.listen` | None | The address of the relay API. Only the relay's host may reach it. |
| `relay.secretFile` | None | An absolute path. The file holds the relay's shared secret, at least 16 characters. |
| `runner.socket` | None | An absolute path. The gateway listens there, and the runner of its host dials it. With it, the runner starts each server. See section 15. |
| `runner.tokenFile` | Required with `runner` | An absolute path: a file with the runner's token. The runner has the same token. |
| `runners.listen` | None | The address that remote runners dial, such as `0.0.0.0:8403`. See section 16. |
| `runners.certFile`, `runners.keyFile` | Required, unless `insecure` | Absolute paths of the listener's TLS certificate and key, in PEM |
| `runners.insecure` | `false` | Plain TCP. Only for tests: the tokens go in clear. |
| `runners.remote.<name>.tokenFile` | Required | An absolute path. The file holds the runner's token, at least 32 characters. |
| `runners.remote.<name>.kinds` | Required | The kinds that the runner runs. A kind runs on one runner only. |
| `portal.listen` | None | The address of the portal. Only the edge may reach it. Without `portal`, there is no portal. |
| `portal.trustedProxies` | Required | The addresses or CIDR prefixes of the edge |
| `portal.host` | `local` | The name of this gateway in the portal's paths. It cannot be `api`, `static`, `hosts` or `endpoints`, because the portal uses these paths. |
| `portal.mcpBase` | None | The address that agents use for this gateway. The portal shows `<mcpBase>/<project>/mcp`. |
| `portal.publicNames` | None | The host names that browsers use for the portal at the edge, such as `["portal.example"]`. The portal also answers to the name in `mcpBase`, to `localhost` and to an IP address. See section 10. |
| `portal.signOutURL` | None | The edge's sign-out address |
| `portal.hub.address` | None | On a peer: the hub's IP address. See section 10.1. |
| `portal.hub.tokenFile` | None | On a peer: an absolute path. The file holds the hub's token, at least 16 characters. |
| `portal.peers.<host>.url` | None | On the hub: the address of a peer's portal, such as `http://192.0.2.14:8102`. The name is the peer's `portal.host`. |
| `portal.peers.<host>.tokenFile` | None | On the hub: an absolute path. The file holds the token that the peer expects. |
| `portal.peers.<host>.prefix` | `/<host>` | On the hub: the path of the peer's MCP addresses at the edge, such as `/lab`. The scope check uses it, not the peer's `mcpBase`. |
| `portal.peers.<host>.kinds.<kind>` | None | On the hub: what a kind of the peer reads and holds, with `web`, `data` and `pushes`. The rule of scopes uses it, not the peer's report. See section 10.4. |
| `portal.hostTokenDir` | `<stateDir>/host-tokens` | On the hub: an absolute path outside the Nix store. It holds a token file for each host that the Hosts page adds. See section 10.1. |
| `portal.profiles.<name>` | None | On the hub: a server outside Switchboard that a scope's key may also open. It has `description`, `paths`, `web` and `data`. See section 10.4. |
| `portal.keyHeader` | `Authorization` | On the hub: the header of the edge's check that carries the scope key. With `Authorization`, the value is `Bearer <key>`. |
| `portal.identity.issuer` | Required with `identity` | On the hub: the issuer of the OAuth access tokens, exactly as the provider writes it. With `identity`, the check takes a token in place of a key. See section 10.4. |
| `portal.identity.audience` | Required with `identity` | On the hub: the OAuth client that a token must be for |
| `portal.identity.introspectionUrl` | Required with `identity` | On the hub: the provider's token introspection endpoint (RFC 7662). It must be `https`, or `http` on a loopback address. |
| `portal.identity.scope` | `sb` | On the hub: the OAuth scope that a token must hold. A token can also hold one `sb:<name>` to ask for a scope. |
| `portal.viewWeb` | None. The NixOS module sets noVNC. | On the hub: an absolute folder with the display files for the sessions of peers. See section 10.3. |
| `portal.endpoints.metricsUrl` | None | The address of the metrics store's HTTP API. Without it, there is no Endpoints page. See section 10.2. |
| `portal.endpoints.dashboardUrl` | None | The address of an endpoint's dashboard. `{target}` in it is the endpoint's target. |
| `portal.endpoints.callsQuery` | None | PromQL that gives the calls of the last hour, with one value for each `target` label |
| `portal.endpoints.errorsQuery` | None | PromQL that gives the errors of the last hour, with one value for each `target` label |
| `samples.maxFile` | 1 GiB | The largest sample, in bytes |
| `samples.quota` | 50 GiB | The most that the samples of one project can use, in bytes. Each blob counts once. |
| `memoryBudget` | None | The memory that all sessions can reserve, in bytes. See section 12. |
| `minFreeSpace` | 1 GiB | The free space that the state folder must have for the readiness probe to pass, in bytes. See section 12.3. |
| `parkedRetention` | `168h` | How long a parked session keeps its work. Then the gateway deletes it. `0s` keeps it until the owner discards it. See section 13. |
| `units` | None | How the `units` capability finds units and checks claims. See section 11. |
| `kinds.<name>` | Required | 1 to 63 of `a-z`, `0-9` and `-` |
| `capabilities` | None | The capabilities of the kind. See section 4. |
| `workspace` | `scratch` | `scratch` or `git`. It needs the `workspace` capability. |
| `projects` | `false` | When true, projects of this kind are data. See section 5. When false, the kind is one project, at `/<kind>/mcp`. |
| `server.command` | Required | An absolute path, then the arguments. A kind on a remote runner has none: the runner's config has it. |
| `server.env` | None | The whole environment of the server. Nothing comes from the gateway's environment. |
| `tools.allow`, `tools.deny` | None | The server's tools that a client sees and can call. See section 3.1. |
| `endpoints.<name>` | None | More MCP addresses for each project, each with its own server or tools. See section 3.2. |
| `idleTimeout` | 30m | A session with no message and no running call ends after this time |
| `callTimeout` | 1h | A longer call is cancelled |
| `stopGrace` | 10s | The time for each stop step, see section 7 |
| `maxSessions` | 3 | More sessions get HTTP 503. A project can set a lower limit. |
| `evictAfterIdle` | 5m | At a limit, a new session ends the session that is idle longest, if it is idle for this time |
| `memoryReserve` | 0 | The memory that one session of the kind reserves, in bytes. It must not be more than `memoryBudget`. |
| `sidecars.<name>` | None | A process that starts before the server. It needs the `sidecars` capability. See section 4.1. |
| `sharedTmp` | `false` | The server and the sidecars of a session share one private `/tmp`. It needs sidecars and the runner. See section 4.2. |
| `shared` | None | The shared units and what needs them. It needs the `shared` capability. See section 11.1. |
| `cache` | None | How to build the analysis cache of a sample. It needs the `cache` capability. See section 9.1. |
| `view` | None | The display of the kind's servers in the portal. It needs the `view` capability. See section 10.3. |
| `data` | `false` | The kind's projects hold the owner's private data, such as samples. A scope that holds one cannot take a `web` profile. See section 10.4. |
| `web` | `false` | The kind's servers read untrusted content from the web, such as a browser. A scope that holds one cannot hold data or git, as with a `web` profile. A kind cannot have `web` with `data` or the `relay` capability. See section 10.4. |

A size, a time or a limit that is below zero is an error, and the gateway does not start. Zero gives the default.

The command, its arguments and the `env` values can hold these templates:

| Template | Value |
|---|---|
| `{session}` | The session's handle (section 12.1) |
| `{project}` | The project name |
| `{workspace}` | The work directory |
| `{home}` | The session's home directory |
| `{sidecar.<name>.socket}` | The socket path of the sidecar `<name>`. See section 4.1. |

### 3.1 Tool lists

A kind can show a client only some of its server's tools. Give one of the two lists, not both:

```json
"tools": {"allow": ["read_file", "search"]}
```

| Field | Meaning |
|---|---|
| `tools.allow` | Only these tools of the server. A tool that the server adds later is not shown. |
| `tools.deny` | All tools of the server but these |

A name is the exact name of a tool. There are no patterns. The gateway refuses an empty name, a name in the list twice, both lists, or an empty list.

| Event | What the gateway does |
|---|---|
| `tools/list` | It removes each tool that the list does not allow, from each page. The page's `nextCursor` stays. |
| The server sends `notifications/tools/list_changed` | It passes the notification on. The client's next `tools/list` gets the filtered list. |
| `tools/call` of a tool that the list does not allow | Error -32602, `unknown tool`. The call does not reach the server, and starts no server. |
| A `tools/list` result with no list of tools | Error -32603. A list that the gateway cannot filter does not reach the client. |
| The probe finds no tool of a name in the list | A warning in the log. The server may add the tool later. |

The lists apply only to the server's tools. The gateway's own tools, such as `workspace_status`, stay: the session needs them to work. A list that names one of them is an error. The list does not stop a capability that calls a server tool itself, such as a check before a submit. The config names that tool, not the client.

### 3.2 Endpoints

A kind can give each project more MCP addresses. An endpoint has a name, and its own server, its own tool list, or both. Its address is `/<project>/<name>/mcp`, next to the project's own `/<project>/mcp`.

```json
"firmware": {
  "capabilities": ["workspace", "store"],
  "server": {"command": ["/bin/fw-mcp", "--root", "{workspace}"]},
  "endpoints": {
    "cli": {
      "server": {"command": ["/bin/fw-mcp", "--root", "{workspace}", "--plain"]},
      "tools": {"allow": ["build", "flash"]}
    }
  }
}
```

| Field | Default | Meaning |
|---|---|---|
| `endpoints.<name>` | None | 1 to 32 of `a-z`, `0-9` and `-`. The names `mcp`, `sse`, `message`, `messages`, `ws`, `health`, `healthz` and `status` are kept for the gateway. |
| `server` | The kind's server | The endpoint's server. It takes the templates of section 3. |
| `tools` | All tools | The endpoint's tool list, as in section 3.1. The kind's `tools` do not apply to the endpoint. |

An endpoint needs `server`, `tools`, or both. An endpoint without them would be the same as the project's own. These endpoints are not the rows of the portal's Endpoints page, which come from the metrics store.

A session of an endpoint is a session of the project. These parts are the same as for a session at `/<project>/mcp`:

| Part | Same for the endpoint's sessions |
|---|---|
| Capabilities | The kind's capabilities and their tools |
| Shared with the other sessions of the project | Samples, the analysis cache, the git cache, units, claims, shared state, the lead role |
| Limits | `maxSessions` of the project and `maxSessionsPerClient` count them. The memory budget and eviction apply. |
| Life | Idle end, drain, crash recovery, parked sessions, the WIP commit |
| Sidecars and the runner | The kind's sidecars start for each session. The runner starts each unit with the kind's user and limits. |
| Audit and portal | `session.start` has the endpoint as its target. The portal shows the endpoint of each session. |

Each session still has its own workspace, home, branch, sidecars and sockets. To give the work of one session to another, save it on a branch. The other session can then check out the branch.

A session is known only at the address where it started. A request with its id at another address gets 404.

The gateway probes each endpoint that has its own server. An endpoint without one uses the probe of the kind's server. The server of an endpoint gets `SWITCHBOARD_ENDPOINT` with the endpoint's name. `workspace_status` shows the endpoint.

## 4. Capabilities

This table shows the capabilities that this version knows. A kind that names an unknown capability is an error.

| Capability | Needs | State |
|---|---|---|
| `workspace` | Nothing | Done |
| `relay` | `workspace` with `git` | Done. It needs the relay listener. |
| `units` | `workspace` with `git` | Done. See section 11. |
| `shared` | `units` | Done. See section 11.1. |
| `store` | Nothing | Done. See section 9. |
| `cache` | `store` | Done. See section 9.1. |
| `sidecars` | Nothing | Done. See section 4.1. |
| `records` | `units` | Done. See section 11.5. |
| `view` | Nothing. The `render` type needs `workspace` with `git`. | Done. See section 10.3. |

A `git` workspace needs `projects`, because a repository belongs to a project.

The gateway runs the hooks of a kind's capabilities in a fixed order: `workspace`, `store`, `cache`, `units`, `shared`, `records`, `relay`. The order in the config does not change it.

### 4.1 Sidecars

A sidecar is another process for each session, such as an engine that the server talks to. The server gets the sidecar's socket path from a template. Each sidecar listens on its socket.

```json
"capabilities": ["sidecars"],
"server": {"command": ["/bin/cad-mcp", "--engine", "{sidecar.engine.socket}"]},
"sidecars": {
  "engine": {"command": ["/bin/cad-engine", "--listen", "{sidecar.engine.socket}"], "startTimeout": "2m"}
}
```

| Field | Default | Meaning |
|---|---|---|
| `command` | Required | An absolute path, then the arguments. They can hold the templates of section 3. |
| `env` | None | The sidecar's own variables. It also gets the `SWITCHBOARD_` variables of the server. |
| `ready` | `socket` | `socket`: the server starts when the sidecar takes a connection on its socket. `start`: the server starts at once. |
| `startTimeout` | 60s | The longest wait for the socket |

The name of a sidecar is 1 to 32 of `a-z`, `0-9` and `-`. The server and each sidecar also get `SWITCHBOARD_SIDECAR_<NAME>` with the socket path. In `<NAME>`, a `-` becomes `_`.

| Event | What the gateway does |
|---|---|
| The server starts | It starts the sidecars first, in the order of their names, and waits for each socket |
| A sidecar fails to start | The call fails. The gateway stops the sidecars that run. The next call tries again. |
| The server stops by itself | The sidecars keep running. When the server starts again, it uses them. A sidecar that stopped starts again. |
| `workspace_restart` | It stops the server and the sidecars. The next call starts them all again. |
| The session ends | The sidecars stop after the server, before the WIP commit. They get SIGTERM, then SIGKILL after `stopGrace`. |
| The probe | The sidecars start for the probe too, and stop after it |

The sockets are in `<stateDir>/sock/<session>`. A socket path can have at most 107 bytes, so the gateway refuses a `stateDir` that is too long. The probe's sockets are in `<stateDir>/sock/probe`. At start, the gateway removes the sockets of an earlier run.

`workspace_status` shows each sidecar and whether it runs.

### 4.2 A shared private /tmp

Some programs find each other only through `/tmp`. For example, an X client finds the X server at `/tmp/.X11-unix/X<n>`. A headed browser and its Xvnc display need the same `/tmp`. With `"sharedTmp": true`, the units of one session share one `/tmp`:

- The runner makes `<stateDir>/sock/<session>/tmp` with mode `1770`, for the units' group.
- The runner binds it at `/tmp` and `/var/tmp` in the server's unit and in each sidecar's unit.
- The units of other sessions do not see it.
- The folder goes when the session ends.

Without `sharedTmp`, each unit has a `/tmp` of its own. `sharedTmp` needs the runner. Without the runner, all servers share the machine's `/tmp`, so the gateway refuses the config.

An X server also listens on TCP and on an abstract socket by default. Every user of the machine can reach those. Start Xvnc with `-nolisten tcp` and `-nolisten local`. Give its VNC port as a unix socket with `-rfbunixpath`, and `-rfbport -1`. Put that socket in the session's socket folder, with a sidecar template.

## 5. Projects

A project is user data, not setup. The gateway keeps projects in its store, `<stateDir>/state.db` (section 13). Each project gets an ID that is never used again. The portal adds, changes and removes them. A new project is live at once.

| Field | Default | Meaning |
|---|---|---|
| `name` | Required | 1 to 63 of `a-z`, `0-9` and `-`. The MCP address is `/<name>/mcp`. |
| `kind` | Required | A kind with `projects` set to true |
| `repo` | None | The remote repository. A repo on the gateway's host must be an absolute path outside `stateDir`. |
| `baseBranch` | `main` | New branches start from this branch. When it is not the remote's default branch, also set it in the relay's `baseBranches` ([relay.md](relay.md), section 3). |
| `protected` | None | More branches that no session can write. The base branch is always protected. |
| `maxSessions` | The kind's limit | It can lower the kind's limit, but not raise it |
| `memoryMax` | The kind's limit | The memory of each unit of a session, in bytes. It can lower the kind's limit. It cannot be over the cap that Nix sets. It needs the runner. For a kind on a remote runner, the cap comes when the runner connects. A session then gets the lower of the two. |

The gateway sets `added`, the time when the owner added the project. A project from before 0.5 has none.

A project cannot use the name of another project or of a kind. You cannot remove a project while it has sessions.
On the hub, a new project also gets a scope of its own, with a key. See section 10.4.
When the portal removes a project, it also removes the project's samples. Thus a new project with the same name starts empty.

### 5.1 Change a project

The owner can change a project in the portal after it was added. The name and the kind cannot change. To change them, remove the project and add it again. The checks of a new project apply to a change too.

| Field | When it can change | What happens |
|---|---|---|
| `repo` | Only when the project has no live or parked session | The gateway moves the cache aside. The relay fills a new cache from the new remote. |
| `baseBranch` | Only when the project has no live or parked session | New sessions start from the new base branch. The cache stays. |
| `protected` | At any time | The relay's gate uses the new list for the next push. |
| `maxSessions` | At any time | Admission uses the new limit for the next session. No live session ends. |
| `memoryMax` | At any time | Units that start later get the new limit. A running unit keeps its limit. |

A session works on a clone of the cache, and its end step pushes to the remote. Thus a new remote or base branch while a session runs is not safe. End each session first, and push or discard each parked session.

A live session keeps the project as it was when it started, for its own checks of branch names. The relay's gate reads the protected branches for each push. So it refuses a push to a new protected branch.

The cache can hold session branches that never reached the old remote. Thus the gateway deletes no cache. A new repo moves `cache.git` to `cache.git.replaced-<random>` in the project's folder. Delete it when you no longer need its branches. No branch of the old remote reaches the new one: the cache refuses a push from a sync of the old remote. See the relay's `X-Switchboard-Remote` header in [the relay guide](relay.md).

A project's kind can use the relay. Then each change of the project writes a `sync` command for the relay ([the relay guide](relay.md), section 4). The relay then reads the projects again and syncs the project.

## 6. Workspaces

Each session has a directory: `<stateDir>/projects/<project>/sessions/<id>`. It holds `work` and `home`. The server runs in `work`.

The gateway adds these variables to the kind's `env`:

| Variable | Value |
|---|---|
| `SWITCHBOARD_SESSION` | The session's handle. It does not open the session. |
| `SWITCHBOARD_PROJECT` | The project name |
| `SWITCHBOARD_CLIENT` | The client's name from `clientInfo` |
| `SWITCHBOARD_WORKDIR` | The work directory |
| `SWITCHBOARD_HOME` | The home directory |
| `SWITCHBOARD_SAMPLES` | The project's samples folder. Its files are read-only. |
| `SWITCHBOARD_ENDPOINT` | The session's endpoint. A session at `/<project>/mcp` does not get it. See section 3.2. |

A variable in the kind's own `env` wins over the gateway's variable of the same name.

### 6.1 Scratch

The work directory is empty at the start. The end path deletes it.

### 6.2 Git

Each project has a bare cache at `<stateDir>/projects/<project>/cache.git`. The gateway does not run `gc` in the cache. A session's `work` is a clone of the cache. It reads the cache's objects, so it is fast and small. The clone has no remote.

The clone's git directory is `<stateDir>/projects/<project>/private/<session>/git`, not `work/.git`. The work tree has no `.git`. The server sees the files of the branch, not the repository. The gateway gives git both folders on each command. So a `.git` or a git config that the server writes in `work` has no effect. The gateway refuses to run git when either folder is a symbolic link.

Without the `relay` capability, the gateway fetches the project's `repo` into the cache before each clone. It does not force a branch and does not delete one. It never pushes.

With the `relay` capability, the gateway asks the relay to sync the cache before each clone. It waits up to 20 seconds. Then it uses the cache as it is. One request of a project waits for its answer at a time. The sessions that ask meanwhile share the next request. The wait does not hold the cache's lock, so other sessions can save.

A session works on one branch. It chooses the branch before its server starts:

1. The `?branch=` parameter in the MCP address, at `initialize`.
2. The `workspace_checkout` tool, before any other tool of the server.
3. Otherwise, a new branch `agent/<client>-<id>`, from the base branch.

| Rule | Result |
|---|---|
| A branch that does not start with `agent/` | Refused. Use `readonly` to read it. |
| A protected branch | Refused. Use `readonly` to read it. |
| A branch to write with more than 193 characters | Refused. A derived name adds 7 characters, and the gate takes at most 200. |
| A branch that another live session writes | The session gets a new branch, `<branch>+<id>`, from the last save of the other session |
| `workspace_checkout` after the server started | Refused. Start a new session. |

`workspace_save` commits every change and moves the branch in the cache. The move must be a fast-forward. Each commit has the trailers `Switchboard-Session` and `Switchboard-Client`. A save makes a `branch_updated` event.

The end path makes a commit `WIP: session <handle> (<reason>)` when files changed, then saves it. With the `relay` capability, it then waits up to 5 minutes for the relay to push the last commit. When a step fails, the session is parked. A parked session keeps its directory, so no work is lost until `parkedRetention` ends. See section 13.

`workspace_status` shows the relay's last report on the branch: `pushed`, `refused` with the reason, or `waiting for the relay`.

The workspace part of `workspace_status` also gives `start`: the commit that the clone started from. It is empty for a new branch in an empty cache. The session page shows it as the base commit.

## 7. Behaviour

| Event | Result |
|---|---|
| `initialize` | A new session. No server process yet. |
| `tools/list` before the first call | The tools from the probe, and the injected tools |
| `tools/list` after the first call | The server's first page, and the injected tools. Later pages pass through. A tool list of the kind or endpoint filters each page, see section 3.1. |
| `ping` | The gateway answers |
| Client `notifications/cancelled` | The gateway cancels the call in the server and answers the waiting request with an error |
| The client closes a POST | The gateway cancels the call in the server |
| A notification or request from the server | It goes to the session's GET stream. A request with no stream gets an error at once. |
| The client does not read its GET stream | At most 8 MiB waits for the stream. Then the gateway closes it. The client can open a new one. |
| A batch of more than 100 messages | HTTP 400. Nothing runs. |
| The replies of one POST pass 16 MiB | The requests that follow do not run. They get error -32008. Send them in a new POST. |
| A request with the id of a call that still runs in the session | Error -32600 |
| `tools/call` params with a key two times, or a key such as `Name` or `ARGUMENTS` | Error -32602. The capabilities must read the same tool name and arguments as the server. |
| The server does not read its input | A write waits until the call's time ends, and at most 30 seconds. When a write starts but does not finish, the gateway kills the server. The session is then broken. |
| The session ends while its server starts | The gateway stops the server before the end path continues |
| The server exits | The session is broken. Calls get error -32002. `workspace_restart` starts a new server. |
| `DELETE`, idle timeout, shutdown | The end path: stop the server, run the end steps, delete the session directory, remove the session |

To stop a server, the gateway closes its input and waits for `stopGrace`. Then it sends SIGTERM to the process group and waits again. Then it sends SIGKILL.

## 8. Errors

| HTTP status | Cause |
|---|---|
| 400 | No `Mcp-Session-Id`, a body that is not JSON, an unsupported `Mcp-Protocol-Version`, a bad `initialize`, or a bad `?branch=`. Also a batch of more than 100 messages. Also a request from the edge with `X-MCP-Client` or `X-Switchboard-Scope` two times. |
| 403 | An `Origin` that is not in `allowedOrigins`. Also a scope that does not hold the project, whether the project exists or not. |
| 404 | An unknown project or session, or a session that another client opened. Send `initialize` again. |
| 406 | A GET without `text/event-stream` in `Accept` |
| 409 | A second GET stream for one session |
| 413 | A body over `maxBody` |
| 415 | A POST that is not `application/json` |
| 503 | The project has `maxSessions` sessions, the client has `maxSessionsPerClient` sessions, the memory budget is full, or the gateway drains. Also an `initialize` for a kind whose remote runner is away. |

| JSON-RPC code | Cause |
|---|---|
| -32001 | The session is ending |
| -32002 | The server process stopped. Call `workspace_restart`. |
| -32003 | The server did not start, or its workspace could not be made |
| -32004 | The call took longer than `callTimeout` |
| -32005 | The project has `maxSessions` sessions |
| -32006 | The sessions reserve all of `memoryBudget` |
| -32007 | The gateway or the project drains before a reset |
| -32008 | The replies of the POST passed 16 MiB, so this request did not run |
| -32009 | The client has `maxSessionsPerClient` sessions |
| -32010 | The kind's remote runner is not connected, or its probe has not finished. Try again later. Also each call of a session while its runner is away (section 16.2). |
| -32011 | The scope does not hold the project (section 10.4), or the request has no scope and needs one. The HTTP status is 403. |

## 9. Samples

The owner adds samples to a project in the portal. Only a project whose kind has the `store` capability takes samples. Agents cannot add or delete samples. The `store` capability gives a kind's sessions the `samples_list` tool and the read-only folder `SWITCHBOARD_SAMPLES`.

| Path | Holds |
|---|---|
| `<stateDir>/store/sha256/<aa>/<sha256>` | Each blob one time, read-only. Sessions do not see this folder. |
| `<stateDir>/projects/<p>/samples/<name>` | A hardlink to the blob. This is the project's view. |
| `<stateDir>/projects/<p>/samples.json` | The name, sha256, size, tags, notes and uploader of each sample |
| `<stateDir>/trash/` | A blob that no project uses, after a delete or after the owner removes a project. The owner empties this folder. |

The store and the projects must be on one filesystem, because the views are hardlinks.

| Rule | Detail |
|---|---|
| Names | 1 to 200 characters, not only spaces. No `/`, `\`, control characters (C0 and C1) or format characters, such as bidi and zero-width marks. A name does not start with a dot. |
| Same name, same content | The upload changes nothing |
| Same name, other content | Refused. Delete the old sample first. |
| Same content, other name | One blob. It does not use more quota. |
| Tags | 1 to 40 of `a-z`, `0-9`, `-` and `_` |
| Notes | At most 4000 characters |

Without the runner, a session's server runs as the gateway's user. Thus it can write the samples folder and `samples.json` of its project.
With the runner, the server sees the samples read only. The gateway does not trust these files in either case:

1. When the gateway reads `samples.json`, it drops each entry with a bad name or sha256, and logs a warning.
2. The portal does not follow a link out of the project's samples folder.
3. Verify a sample in the portal before you trust its content.

When a kind has the `store` and `relay` capabilities, the relay gets the sha256 of each sample in the policy. The gate then refuses a push that holds a file with the same content as a sample.

### 9.1 Analysis cache

A builder, such as a headless analysis, can take minutes for each sample. The `cache` capability runs it one time for each sample, profile and version. Every session of the project then reads the result.

```json
"cache": {
  "command": ["/run/current-system/sw/bin/analyse", "{sample}", "{out}"],
  "env": {"HOME": "/tmp"},
  "profile": "arm-le",
  "version": "ghidra-11.3 export-2",
  "timeout": "30m",
  "onUpload": true
}
```

| Field | Default | Meaning |
|---|---|---|
| `command` | Required | The builder's absolute path, then its arguments |
| `env` | None | The builder's whole environment |
| `profile` | `default` | The way of analysis, such as the loader. 1 to 63 of `a-z`, `0-9` and `-`. |
| `version` | Required | The builder's tool versions. A new version makes new entries. |
| `timeout` | `30m` | The gateway stops a build that takes longer |
| `maxBytes` | 4 GiB | The largest entry |
| `onUpload` | `false` | Start a build when the owner uploads a sample |

The command and the env can hold `{sample}`, the sample's path, and `{out}`, the folder to fill. They can also hold `{name}` and `{sha256}`.

| Path | Holds |
|---|---|
| `<stateDir>/projects/<p>/cache/<sha256>/<profile>-<hash>/` | One entry. The hash is from the version. |
| `<entry>/manifest.json` | The sha256 of each file, the profile, the version and the build time |
| `<stateDir>/projects/<p>/cache/.build/<id>/` | A build that runs. The gateway deletes it at the end. |

A build follows these steps:

1. The builder writes to the build's `out` folder.
2. The gateway refuses the output when it holds a link or another special file, or is too large.
3. The gateway writes `manifest.json` and renames the folder into place.

At most two builds run at a time. A second request for the same entry does not start a second build. An entry has one of four states: `none`, `building`, `ready` or `failed`. A failed build keeps its error until the next build or a gateway restart.

| Tool | Does |
|---|---|
| `cache_lookup` | Gives the state of a sample's entry, and its path when it is ready |
| `cache_build` | Starts a build when the entry is `none` or `failed` |

The portal shows the entry on the sample's page, with Analyse and Purge. The API is `GET`, `POST` and `DELETE` on `/api/v1/projects/<p>/samples/<name>/cache`. A purge waits for a build to end.

With the runner, each build runs in a unit of its own. It sees the sample read only and has no network. Sessions see the project's cache read only. Without the runner, the builder and the servers run as the gateway's user. Then a server can change an entry, so check `manifest.json` before you trust it.

## 10. Portal

The portal is the owner's web page. [portal.md](portal.md) gives its design. The gateway serves it on `portal.listen`. Put an edge with single sign-on in front of it.

| Rule | Detail |
|---|---|
| The edge | The portal answers only requests from `portal.trustedProxies`. Other requests get HTTP 403. |
| The host name | The portal answers only to its own names: `portal.publicNames`, the name in `portal.mcpBase`, `localhost` and an IP address. Another name gets HTTP 421. Thus a site that points its own name at the portal cannot act as it. The edge must pass the browser's `Host` header on. The edge's check and a request with the hub's token need no name. |
| The user | The edge sends the signed-in user in `X-Forwarded-User`. A request without it gets HTTP 401. |
| Changes from the API | A change needs the `X-Portal-Request: 1` header. Its `Origin` or `Referer` must name the portal's host. |
| Changes from a page | A form sends a token for the user. Its `Origin` or `Referer` must name the portal's host. |
| Audit | Each change goes to `<stateDir>/audit/audit.jsonl`, one JSON object on each line |

| Path | Gives |
|---|---|
| `/` | The overview, and what needs you |
| `/<host>/sessions` and `/<host>/sessions/<id>` | Sessions. You can end, restart or discard a session. |
| `/<host>/projects` and `/<host>/projects/new` | Projects. You can add, change and remove a project. See section 5.1. The list shows when each project was added, its analysis caches, and the relay's state. |
| `/<host>/kinds` | Kinds, read-only, with where each kind runs: `local` or the name of its remote runner |
| `/<host>/samples` | Samples, when a kind has the `store` capability. The list and a sample's page show its cache. A sample's page has Analyse and Purge. |
| `/<host>/audit` | The audit log. The head counts the entries that the filters keep. "Refused only" keeps the refused entries, also in the API as `?refused=1`. |
| `/<host>/drain` | Drain the host before a reset. See section 12. |
| `/<host>/projects/<name>/drain` | Drain one project. See section 12. |
| `/api/v1/...` | The same data as JSON. `/api/v1/events` is a stream of server-sent events. `/<host>/api/v1/...` is the same. |
| `/hosts` | The hub's hosts, with their sessions, memory, CPU and gateway version. Only on the hub. See section 10.1. The remote runners of each host, with their state. See section 16.4. |
| `/endpoints` | Every MCP endpoint that the probe checks, from the metrics store. Only with `portal.endpoints`. See section 10.2. |
| `/<host>/changes` | Change requests to shared units, when a kind has the `shared` capability. You can resolve an open request. |
| `/<host>/branches` | The branches of each project's cache, when a kind has a git workspace. It shows ahead and behind the base branch, the session, and a GitHub compare link. |
| `/<host>/evidence` | The evidence of a sample, when a kind has a git workspace with `records` or units for each sample. It shows the merged records, the files, and a link to the conflicts. |
| `/<host>/resources` | The memory and CPU of each project now, against its caps and the memory budget. A chart shows the last 1, 6 or 24 hours, with evictions and drains. |
| `/<host>/views`, `/<host>/views/<kind>` and `/<host>/views/<kind>/<session>` | The display or the renders of each kind with a view, and the display of each session. See section 10.3. |
| `/scopes` and `/scopes/<name>` | The scopes and their keys. Only on the hub. See section 10.4. |
| `/_scope/check` | The edge's check of a scope key. Only on the hub, only from `portal.trustedProxies`, with no signed-in user. See section 10.4. |
| `/<host>/units` | Units, their holders and the shared units that each one depends on, when a kind has the `units` capability. You can break a claim, and mark a ready unit as reviewed. With `records`, it also shows the record conflicts, and you can pick a winner. |

A project whose kind uses the relay has a deploy key panel on its page. It shows the public key that the relay made, and its fingerprint. It links to the deploy keys page on GitHub. "Check access" asks the relay to check the key. The result is OK, Read only or Refused, with the reason. The API is `GET /api/v1/projects/<p>/deploy-key` and `POST /api/v1/projects/<p>/access-check`. Each check is in the audit as `project.access_check`.

"New key" asks the relay to delete the project's deploy key and make a new one. Type the project's name to confirm. The old key stops working at once. The panel shows the new key when the relay reports it. It tells you to replace the deploy key on the git host. Until you do, the relay cannot reach the remote. When the relay makes no keys, the panel shows the reason. The API is `POST /api/v1/projects/<p>/deploy-key/rotate`. Each request is in the audit as `project.key_rotation`.

The project's page has a form to change the project (section 5.1). The API is `PATCH /api/v1/projects/<p>` with a JSON body. It changes only the fields that the body names: `repo`, `baseBranch`, `protected`, `maxSessions` and `memoryMax`. The body may hold `name` and `kind` as `GET` gives them, but they must not change. A change while sessions block it gives HTTP 409. Each change is in the audit as `project.update`, with the names of the changed fields.

The branches page reads the project's cache, not GitHub. It shows no pull request state. A branch without a session, with a last commit older than 14 days, shows "Old". The filter chips count and keep the live, the parked and the old branches, with `?filter=live`, `parked` or `old`. The portal deletes no branch. The API is `GET /api/v1/projects/<p>/branches`.

The evidence page also reads the cache, at the base branch. Its folders are the records folder and the paths of the sample units. A folder with `{sample}`, `{sha8}` or `{name}` needs a sample. A sample's page links to its evidence. The API is `GET /api/v1/projects/<p>/evidence?sample=<sha256>`. Each file has a `download` address. The download sends only a file of the list. The page shows no merged.jsonl over 8 MiB, but you can still download it.

The gateway samples the servers of the live sessions each minute. It keeps 24 hours of samples in memory, so a restart clears them. A server in a runner unit gives the memory and CPU of its cgroup, under `/sys/fs/cgroup/switchboard.slice`. A server that the gateway starts itself gives its own process only, from `/proc`. The memory of its child processes is not in it. The API is `GET /api/v1/resources?range=1h`, `6h` or `24h`. The chart draws 8 projects at most. It adds the rest into "Other". The Resources page has no link to a longer history.

### 10.1 Several hosts: the hub

Each host runs its own gateway. One gateway's portal can also show the others. That gateway is the hub, and the others are its peers. MCP traffic does not go through the hub.

| Part | Does |
|---|---|
| The hub | Any gateway that is not a peer. Its peers come from `portal.peers` or from its Hosts page. It reads each peer's `GET /api/v1/host` every 15 seconds. It passes each request under `/<peer>/` on to that peer. |
| A peer | Has `portal.hub`. It gives the hub its pages as data, under `/<peer>/`. The hub renders them. |
| The token | The hub sends a token for each peer. A request from the hub's address without the token gets HTTP 403. |
| The owner | The hub sends the owner's name from the edge. The peer checks and audits a change as if the owner made it. |

The Hosts page has one row for each host. It shows the sessions, memory, CPU, gateway version, last contact and readiness (section 12.3). A peer that does not answer shows "Unreachable", with its last known values and no actions. The hub then waits longer before it reads that peer again, up to 5 minutes. The overview lists a peer that does not answer, and a peer with parked sessions.

The overview adds up the sessions of all hosts. Its Hosts card shows each host with its kinds, sessions, memory, gateway version and state. Its Projects card lists the projects of every host, with the host, the sessions and the relay state. `GET /api/v1/host` gives these in `projects`: `live`, `parked`, `max`, `relay` and `relayKnown`. An older gateway gives none of them, and the card shows `-`.

The Sessions page at `/sessions` lists the sessions of all hosts, with the host, unit and memory of each. `GET /api/v1/host` gives them in `sessions`, without their calls and notices. An older gateway gives none. A peer sends `/sessions` to its own `/<peer>/sessions`.

A peer with an older gateway shows "Older gateway". A peer whose `portal.host` is not its name in `portal.peers` shows "Calls itself" and that name. Its pages do not work through the hub until you fix the name.

The host list at the top of each page names every host of the hub. `GET /api/v1/version` gives the host, the version and the capabilities of the gateway's kinds.

Make a token for each peer with at least 16 characters:

```bash
openssl rand -hex 32
```

Put the same token in the hub's `peerTokenFiles.<host>` and the peer's `hubTokenFile`. See [nixos.md](nixos.md).

You can also add a peer on the hub's Hosts page, with no Nix rebuild. First put its token in a file in `portal.hostTokenDir` on the hub, by hand or with your secrets tool. Then give the peer's name, its address and the name of that file. The peer still needs `portal.hub` with the same token. The hub reads a new or changed host at once.

```bash
install -m 0600 -o switchboard /dev/null /var/lib/switchboard-host-tokens/tools
openssl rand -hex 32 > /var/lib/switchboard-host-tokens/tools
```

| Rule | Detail |
|---|---|
| Where | The state store, `<stateDir>/state.db` (section 13). It has mode 0600, and the gateway's user owns it. It holds the name, the address and the token file of each host, but no token. |
| The token file | A file name in `portal.hostTokenDir`: 1 to 64 of a-z, 0-9, `-`, `_` and `.`, with no dot first. |
| The token | One token in the file, at least 16 characters, with no spaces. White space at the ends is ignored. No page, API answer, log, event or audit entry holds it. |
| The folder | The gateway's user or root must own it. The group and other users must not write to it: use mode 0700. Then only its owner can put a file or a link in it. |
| File checks | The file may be a link, also to a file outside the folder, as a secrets tool makes. The hub follows the link. The file at its end must be a regular file, and the gateway's user must own it. The group and other users must have no access: use mode 0600 or 0400. |
| Reads | The hub reads the file each time it calls the host: every 15 seconds and for each request it passes on. A new token in the file is used at once. |
| A bad file | The add or the change is refused with the reason. A file that goes bad later shows "Token file" and the reason on the Hosts page and the overview. The hub then does not call the host. |
| The name | The peer's `portal.host`. Not the name of a Nix peer, not this host's own, and not `api`, `static`, `hosts` or `endpoints`. |
| The address | `http` or `https` with a host, and no user, path or query. `portal.peers` has the same rule. |
| Change | A new address, a new token file, or both. An empty field keeps the old value. But a new address needs the token file named again, because the hub sends its token there. The token file must be good, also the old one. |
| Nix peers | They show "Managed by Nix" and have no forms. Their tokens come from `portal.peers.<host>.tokenFile`, as before. A saved host with the name of a later Nix peer is left out, with a warning in the log. |

The API is `GET` and `POST /api/v1/hosts`, then `PUT` and `DELETE /api/v1/hosts/<host>`. The body of `POST` is `{"name", "url", "tokenFile"}`, and of `PUT` is `{"url", "tokenFile"}`. `GET` gives the token file of each host that the portal added. The audit records `host.create`, `host.replace` and `host.remove`. A replace names what changed, `new url` or `new token file`.

#### Hosts from an older gateway

An earlier build kept the hosts in `hosts.json`. Version 1 of the file also held each token. At its first start, a newer gateway moves the hosts into the store, and renames the file to `hosts.json.imported`. It moves each token of version 1 to a file. The file is in `portal.hostTokenDir`, has the host's name and mode 0600. The log names each file that it made.

| Case | Result |
|---|---|
| The file is not there | The gateway makes it. |
| The file holds the same token | The gateway keeps it. A start that stopped part way can run again. |
| The file holds another token | The gateway does not start. Move the file away, or give it the token, then start again. |
| `hosts.json` has a version above 2 | The gateway does not start. It is from a newer gateway. |

### 10.2 Endpoints

The Endpoints page shows every MCP endpoint of the lab, read-only. The portal measures nothing itself. It reads the metrics store with PromQL over HTTP, at `portal.endpoints.metricsUrl`. It keeps an answer for 30 seconds.

| Column | Query |
|---|---|
| Target and State | `mcp_probe_up`. Each series with a `target` label is a row. 1 is up. Its `profile` label is the profile. |
| Tools | `mcp_probe_tools` |
| Probe | `mcp_probe_seconds` |
| Calls/h | `portal.endpoints.callsQuery`. Without it, the page has no such column. |
| Errors/h | `portal.endpoints.errorsQuery`. Without it, the page has no such column. |

The page shows the endpoints that are down first. You can filter them by profile and state. A row links to its dashboard, with `portal.endpoints.dashboardUrl`. The Gateway column names the host that runs the endpoint: a project, or a kind without projects. The hub looks at all its hosts. Such a row also links to its sessions on that host. The head counts the endpoints and the ones that are down. The overview lists each endpoint that is down. When a query fails, the page and the overview say why. The API is `GET /api/v1/endpoints`. Each row has `gateway` and `sessions` when a host runs it.

The portal cannot restart or change an endpoint. History, graphs and alerts stay in the dashboards.

### 10.3 Views

A view shows the display of a kind's servers, such as a browser that an agent drives. A `vnc` view has one of these displays:

1. One display for the kind. It runs on its own host, behind the edge. The portal embeds it in a frame.
2. One display for each session, at an address that holds the session. See "A display for each session".
3. One display for each session, from a sidecar of the session. The portal serves the page and passes the WebSocket on to the sidecar. See "A display in a sidecar".

```json
"browser": {
  "capabilities": ["view"],
  "view": { "type": "vnc", "url": "https://edge.example/novnc/vnc.html?path=browser" },
  "server": { "command": ["/run/current-system/sw/bin/browser-mcp"] }
}
```

| Field | Default | Meaning |
|---|---|---|
| `view.type` | Required | `vnc` or `render` |
| `view.url` | `vnc` needs `url` or `sidecar` | The `http` or `https` address of the display page, such as noVNC. Its path and query can hold `{session}` and `{project}`. |
| `view.sidecar` | `vnc` needs `url` or `sidecar` | The name of the kind's sidecar that serves the display's WebSocket. Do not set it with `url`. |
| `view.web` | Required with `sidecar` | The absolute path of the folder of the display's page and files, such as noVNC's |
| `view.path` | `vnc.html?autoconnect=1&resize=remote&path={display}/websockify` | The display page in `view.web`, an `.html` file. Only with `sidecar`. |
| `view.command` | Required for `render` | An absolute path, then the arguments. They can hold `{src}`, `{out}` and `{commit}`. |
| `view.env` | None | The whole environment of the render command |
| `view.version` | None | The versions of the render tools. A new version or command makes new renders. |
| `view.timeout` | 5m | A longer render fails |
| `view.maxBytes` | 256 MiB | The most that the files of one render can use |

The Views page shows a row for each kind with a view. On the hub, it lists the views of all hosts, with the host of each. A peer lists its own and links to the hub's page. A row shows the kind's sessions and state, and links to its view. A vnc view is live when it has a session. A render view makes its images on demand. The view page has the frame and a link that opens the display in a new tab. A session's page has a View link when its kind has a view.

The portal adds the origin of each view address to the `frame-src` of its Content-Security-Policy. A frame from another origin does not load. Put the display behind the same sign-on as the portal. The display's own server must let the portal's origin frame it.

#### A display for each session

When `view.url` holds `{session}` or `{project}`, each session has its own display. The portal fills in the values of the session. It escapes each value, so the value is one part of the path or the query. The templates must not be in the scheme or the host.

```json
"view": { "type": "vnc", "url": "https://edge.example/novnc/vnc.html?path=vnc/{session}" }
```

The Views page then lists the live sessions of the kind. Each one links to `/<host>/views/<kind>/<session>`. That page embeds the display of the session. A session's page links to its own display. A session that ends has no display page.

#### A display in a sidecar

With `view.sidecar`, a sidecar of each session gives the session's display. The sidecar takes a WebSocket on its socket, `{sidecar.<name>.socket}`, such as websockify does. The portal serves the display's page and files itself, from `view.web`:

```json
"capabilities": ["sidecars", "view"],
"sidecars": {
  "display": {
    "command": ["/run/current-system/sw/bin/display-sidecar", "{sidecar.display.socket}"]
  }
},
"view": { "type": "vnc", "sidecar": "display", "web": "/nix/store/...-novnc-1.7.0/share/webapps/novnc" }
```

In NixOS, set `view.web = "${pkgs.novnc}/share/webapps/novnc"`. The gateway checks at start that `view.web` is a folder, not with `-check`. Here `display-sidecar` is a script of your own. It starts Xvnc on a display of the session, then this command:

```bash
websockify --unix-listen=<socket> --unix-listen-mode=0660 --unix-target=<Xvnc socket>
```

websockify needs no `--web`, because the portal serves the files. Its socket mode is 0600 by default. Set 0660, so that the gateway can connect through the units' group.

The portal serves the folder `/<host>/views/<kind>/<session>/display/` of each session:

- `display/websockify` is the WebSocket. The portal passes it on to the socket of that session. A request to this path without `Upgrade: websocket` is not found.
- An `.html` page of `view.web` is one document: the portal puts its scripts, styles, images and sounds in it. No other file of `view.web` has an address. The portal serves only `GET` and `HEAD`.
- One file can have 1 MiB, and all files of a page 8 MiB. A page with a missing or larger file gives HTTP 500, and the log names the problem.
- The page loads nothing while it runs. Thus noVNC shows its texts in English, reads no `defaults.json` and does not remember its settings.
- The page of the session embeds `view.path` in that folder. In `view.path`, `{display}` is the portal's path of the folder, without the first slash. noVNC needs an address there, but the portal picks the WebSocket of the session itself.

The portal trusts only the bytes of the WebSocket from the sidecar. The server of a session runs as the same user as its sidecar, and both can write the socket folder. So the server can replace the sidecar's socket. A page from that socket would run as the portal's site, with the owner's sign-in. Thus the portal never shows a page or a header from the sidecar. The portal also protects the display like its own pages:

- Only the signed-in owner gets through the edge to the portal.
- The portal refuses a session that is not of the kind, or that ended. The path picks the socket of that session only.
- A WebSocket must have the `Origin` header of the portal's own site.
- The portal removes the owner's headers and cookies from the request. It removes the sidecar's cookies from the response.
- When the sidecar does not switch to the WebSocket, the portal gives "Bad Gateway" with its own text.
- The page reads the bytes of a session that can be hostile. So it runs in a sandbox with an origin of its own. It cannot reach the portal's pages, its API or the sign-in. Its Content-Security-Policy lets it run its own scripts and connect to nothing. Only the portal's pages can frame it.
- The portal's page around the display holds the WebSocket. It passes the bytes on and does not read them.

On the hub, the display of a peer's session has the same paths under `/<peer>/`. The hub serves its page and files
from its own `view.web`, never from the peer: a peer must not run its own script on the portal's site (docs/design.md,
section 12.7). The hub uses `portal.viewWeb`, else the `view.web` of its first kind that has one. The NixOS module
sets `portal.viewWeb` to the files of noVNC. Only the WebSocket goes on to the peer. Without a folder, a peer's
display page says what to set.

With the runner, the sidecar runs as the servers' user, in the group of the units. Without the runner, the sidecar runs as the gateway's user. When the sidecar does not answer, the WebSocket gets "Bad Gateway".

#### Render views

A `render` view shows images of a project's commit, such as the sheets of a board. Its kind needs a `git` workspace. The portal runs the kind's render command once for each commit and tool version. The images stay in `<stateDir>/projects/<p>/renders/`.

1. The portal writes the tree of the commit to `{src}`. It reads the project's cache and does not change it. A symbolic link in the tree becomes a plain file that holds the link's target.
2. The command writes images to `{out}`. The portal shows the SVG, PNG, JPEG and WebP files. It keeps the other files, but does not show them.
3. With the runner, the command runs in a build unit, like the analysis cache. It has no network but loopback. Without the runner, it runs as the gateway's user.

The render page lists each project of the kind. You pick a branch and one of its last 20 commits. The newest branch shows first. Render starts the render of the commit. With "Diff to the base branch", it also renders the head of the base branch. The page then shows the difference of the two images. What is the same is dark, and a change is bright.

The portal sends each image with a `sandbox` Content-Security-Policy, so a script in an SVG does not run. The API is `GET` and `POST /api/v1/projects/<p>/renders/<commit>`. Each start is in the audit as `render.start`.

### 10.4 Scopes and the edge's check

A scope gives an agent one key for a set of projects and profiles. The key opens nothing else. The hub keeps the scopes in its state store, `<stateDir>/state.db`, with mode 0600. A `scopes.json` of an older gateway moves into the store at the first start. A single gateway is its own hub.

| Part | Detail |
|---|---|
| A project's own scope | The hub makes a scope for each new project, with the project's name. When a scope has that name, it uses `<host>-<project>`. It does this also for a project of a peer that the owner adds through the hub. |
| A scope of several projects | The owner adds it on the Scopes page. It can hold projects of several hosts, such as a board's project and its firmware's project. |
| A profile | A server outside Switchboard, from `portal.profiles`. The owner ticks the profiles of a scope. The paths stay in the config, so the portal cannot widen them. |
| The key | `sbk_` and 43 characters: 32 random bytes in base64url. The hub keeps only its SHA-256. The page or the API answer that makes a key shows it once. No other page, answer, log, event or audit entry holds it. |
| A new key | "New key" makes a key and stops the old one at once on the hub. With the edge's cache, the old key stops within the cache time. |
| Last used | The hub keeps it in memory, and writes it with the next poll of the peers, every 15 seconds. |
| Remove a project | The hub takes it out of each scope. A scope made for it, with nothing else in it, goes too. A project that a peer no longer has goes at the hub's next read of the peer. |

A profile has these fields:

| Field | Meaning |
|---|---|
| `description` | What the server does, for the forms |
| `paths` | The edge's paths of the server. A path matches from its start. `*` matches any characters, `/` too. End a prefix with `/`. |
| `web` | The server's tools read untrusted content from the web |
| `data` | The server's tools reach the owner's private data |

The rule: a scope cannot mix web reading with anything that holds the owner's data or pushes to git. A project whose
kind has `web` set reads the web as a `web` profile does (0.8). Thus the rule covers a browser kind too.

| A scope with a `web` profile cannot also hold | Because |
|---|---|
| A `data` profile | An agent could send private data to the web |
| A project whose kind uses the `relay` capability | An agent could push untrusted web content to git |
| A project whose kind has `data` set | An agent could send private data to the web |

A peer runs hostile samples, so the hub does not take these facts from it. The hub's own config says what each kind of a peer reads and holds:

```json
"peers": {
  "tools": {
    "url": "http://192.0.2.14:8102",
    "tokenFile": "/run/secrets/portal-peer-tools",
    "kinds": {"browser": {"web": true}, "notes": {"data": true}, "firmware": {"pushes": true}, "calc": {}}
  }
}
```

| A kind of a peer | In the rule |
|---|---|
| In `portal.peers.<host>.kinds` | Has what the hub's config says. `{}` means none of the three. |
| Not there, such as each kind of a host from the Hosts page | Can be in a scope alone, or with projects and profiles that the rule is not about. It cannot be with web reading, private data, git, or another such kind. |

The peer still names its projects and the kind of each one.

The portal refuses such a scope and says why. A config change can break the rule for a scope that exists. Then the check opens none of the scope's profiles, but still its projects. When its projects alone break the rule, as after a kind becomes `web`, the check opens nothing of the scope. The scope's page and the overview show the problem. A profile that left the config is not opened either.

#### The edge's check

For each agent request, the edge asks the hub with a subrequest. It sends the key and the request's path.

| Request | Detail |
|---|---|
| Path | `/_scope/check` on the hub's portal listener. Only `portal.trustedProxies` may call it. It needs no signed-in user. |
| Key | In `portal.keyHeader`. A `Bearer ` in front is taken away. |
| Token | With `portal.identity`: an OAuth access token in `Authorization`, as `Bearer <token>`. A key wins over a token. |
| Path of the request | `X-Original-URI`, such as nginx's `$request_uri`. A query is ignored. |

| Answer | When |
|---|---|
| 200, with `X-Switchboard-Scope: <name>` | The scope opens the path: `<prefix>/<project>/` and below for each project, or a path of a granted profile. Thus a project's endpoints (`<prefix>/<project>/<endpoint>/mcp`, section 3.2) open with it. |
| 401 | No key, or a key that the hub does not know. The answer is the same for each path, so it does not tell whether a project exists. |
| 403 | A good key on a path that its scope does not open. A path with a `.` or `..` part, a `//` or a bad escape is refused too. So is a backslash, a NUL or a `#`. |
| 429 | More than 200 failed checks at once, then more than 20 each second. A good key is never limited. A token that was good in the last hour is not either. During a flood, a new token can get 429 before the hub asks the provider. The client then tries again. |

The prefix of the hub's own host is the path of its `portal.mcpBase`, or `/<host>` without one. The prefix of a peer comes from the hub's config: `portal.peers.<host>.prefix`, or `/<host>`. A host added on the Hosts page has `/<host>`. The hub does not use the `mcpBase` that a peer reports. A peer runs hostile samples, and could claim any path behind the edge. The hub also does not trust a peer's project names alone. Some paths are held by another host's project, or by the fixed start of a profile's path. A peer's project does not open such a path, and a path that holds one. The hub's own projects and profiles win. The check finds the scope by a map read of the key's SHA-256. It starts no session and writes no file.

The check is on the portal listener. The edge can already reach it, and the scopes are on the hub. MCP traffic still goes to each host's own gateway.

This is an nginx example. The first part goes in `http`, the second part in the `server` of the MCP site.

```nginx
map $sb_status $sb_challenge {
    default "";
    401     'Bearer scope="sb"';
}
```

```nginx
location /lab/ {
    auth_request /_scope;
    auth_request_set $sb_status $upstream_status;
    auth_request_set $sb_scope $upstream_http_x_switchboard_scope;
    auth_request_set $sb_user $upstream_http_x_switchboard_user;
    error_page 403 = @refused;
    error_page 500 = @check_failed;

    proxy_set_header X-Switchboard-Scope $sb_scope;
    proxy_set_header X-Switchboard-User $sb_user;
    proxy_set_header Authorization "";
    proxy_buffering off;
    proxy_read_timeout 1h;
    proxy_pass http://192.0.2.10:8411/;
}

location = /_scope {
    internal;
    proxy_pass http://192.0.2.10:8413/_scope/check;
    proxy_method GET;
    proxy_pass_request_body off;
    proxy_pass_request_headers off;
    proxy_set_header Authorization $http_authorization;
    proxy_set_header X-Original-URI $request_uri;
    proxy_intercept_errors on;
    error_page 401 =418 /_none;
}

location = /_none {
    internal;
    return 418;
}

location @refused {
    internal;
    default_type application/json;
    return 403 '{"error":"no scope of yours opens this path, or the token must name one scope"}';
}

location @check_failed {
    internal;
    default_type application/json;
    add_header WWW-Authenticate $sb_challenge always;
    if ($sb_status = 401) {
        return 401 '{"error":"sign in"}';
    }
    if ($sb_status = 429) {
        return 429 '{"error":"too many failed checks"}';
    }
    return 503 '{"error":"the check gave no answer"}';
}
```

Set `X-Switchboard-Scope` and `X-Switchboard-User` on each MCP location, so that an agent cannot send its own.
The check sends the user empty for a key, and nginx then sends no user at all.
Without this line, an agent with a key can name any user in the audit. It can also fill another user's session limit.
This one path serves keys and OAuth tokens. It needs no secret.

| Part of the example | Why |
|---|---|
| `proxy_set_header Authorization ""` | A key or a token can open projects of other hosts too. Without this line, each peer and each server of a profile gets it, and a peer runs hostile samples. The gateway does not need it. |
| `@check_failed` | `auth_request` knows only 2xx, 401 and 403. It turns each other answer into 500. This location gives the client the 401, 429 or 503 of the check again. A hub that is down gives 503. |
| `error_page 401 =418 /_none` | Without it, nginx copies the `WWW-Authenticate` of the hub to the client. The client then gets two when the edge sets its own. |
| `$sb_challenge` | The answer that starts a sign-in. An edge for OAuth clients adds `resource_metadata` with the address of its metadata here (RFC 9728). |
| `@refused` | nginx does not pass on the hub's own text of a 403. This location gives a short one, in place of nginx's HTML page. |
| `proxy_pass_request_headers off` | The check gets only the headers that it reads. With another `portal.keyHeader`, such as `X-Key`, send `X-Key $http_x_key` to the check too. Then clear `X-Key` on each MCP location. |
| `proxy_buffering off` | The event streams of a session reach the client at once. |

The example has no cache, so a new key or a removed scope stops the old key at once. The check reads only memory
for a key. When you add a cache, its key must hold each header that the check reads, and the path. Else a request
with no key gets the cached answer of a good key. nginx also writes that key, with the token in it, to its cache
files in clear text. Use a folder in memory that only nginx can read.

`make extauthz` runs this example with nginx, a stub identity provider and a stub upstream. It reads the example
from this page. CI runs it for each pull request.

#### An OAuth token in place of a key

The hub can check an OAuth access token itself (0.9). Then one short-lived token opens a scope, and the audit names
the user. Keys still work for clients without OAuth. The edge passes the token on in `Authorization`, as it does a key.

```json
"identity": {
  "issuer": "https://idp.example/oauth2/openid/switchboard",
  "audience": "switchboard",
  "introspectionUrl": "https://idp.example/oauth2/token/introspect"
}
```

This example is for a Kanidm client with the name `switchboard`. The hub asks the provider about each token, with token
introspection (RFC 7662). So it holds no key of the provider, and the format of the token does not matter. A provider
can sign its tokens or encrypt them.

| Part | Detail |
|---|---|
| Network | The hub must reach the introspection address. On a host with no egress, allow this one address. |
| Made-up tokens | They count as failed checks before the hub asks. So a flood gives the provider at most 200 questions at once, then 20 each second. |
| No client secret | The hub sends the token only. Kanidm answers that. A provider that asks for a client secret does not work. |
| What the hub checks | The provider says that the token is active. The issuer, the audience and the expiry are right. |
| Identity provider | Grants one OAuth scope, `sb` by default, to the group of Switchboard users. One scope map is enough: a new Switchboard scope needs no change there. |
| Scope users | The owner lists the users of each scope in the portal: `users` in the API. A user is the token's subject (`sub`). In Kanidm, this is the UUID of the account. |
| Key off | `oauthOnly` on a scope refuses its key. Only its users open it. A scope with `oauthOnly` needs at least one user. |
| A session that ends early | When the owner ends a sign-in at Kanidm, its token stops too. With the edge's cache, it stops within the cache time. |

The check reads no user from a header, so an agent cannot name one.

| Answer | When |
|---|---|
| 200, with `X-Switchboard-Scope` and `X-Switchboard-User` | The token holds `sb`, and a scope of its user opens the path. With one `sb:<name>` in the token, only that scope can open it. Of several scopes, the first by name wins. |
| 401, with `WWW-Authenticate: Bearer scope="sb"` | The token is not valid, is for another client, or does not hold `sb`. A key of an `oauthOnly` scope gets 401 too. |
| 403 | No scope of the user opens the path, or the token names more than one `sb:<name>`. |
| 403 | The token names no `sb:<name>`, and the user's scopes together mix web reading with data or git. |
| 503 | The provider gave no answer in 5 seconds, or an answer that the hub cannot read. The gateway's log has the reason. Keys still work. |

Each request has one scope only. But a token that names no scope reaches each scope of its user, one for each request.
So one agent could read the web with one request and reach your data with the next. Thus the rule of scopes also
holds for all the scopes of a user together. When they break it, the token must name one scope with `sb:<name>`.
Give the provider a scope map for each such `sb:<name>`, or give the agent a key.

An edge with agentgateway in front of the servers can ask the same check, with its HTTP `extAuthz` policy. Check that
your version has these fields:

```yaml
extAuthz:
  host: 192.0.2.10:8413
  protocol:
    http:
      path: '"/_scope/check"'
      addRequestHeaders:
        x-original-uri: request.path
      includeResponseHeaders:
      - x-switchboard-scope
      - x-switchboard-user
requestHeaderModifier:
  remove:
  - authorization
```

By default the HTTP protocol sends only `Authorization` to the check, which is what the check needs. The check sets
`X-Switchboard-Scope` and `X-Switchboard-User` on each 200, the user also when it is empty.
`includeResponseHeaders` then replaces an agent's own copies. agentgateway 1.8.1 runs `requestHeaderModifier` after
`extAuthz`. So it can remove `Authorization`, which else reaches each server with the key or the token in it. Do not
remove the two `X-Switchboard` headers with it: the scope from the check goes too, and the gateway refuses each request.
`make extauthz` runs this setup too, with agentgateway 1.8.1.

#### The gateway's own check

Each gateway checks again, in case the edge is wrong. The hub sends each gateway the scopes that hold its projects, but no key and no hash. The hub's own gateway gets them at once. A peer gets them with `PUT /api/v1/scopes/held` from the hub, after each change and at each read. The peer keeps them in its store.

| Request | Result |
|---|---|
| `X-Switchboard-Scope` from `trustedProxies`, for a scope that holds the project | The session's client is `scope:<name>`. It counts for `maxSessionsPerClient`, and the audit names the actor `scope:<name>`. |
| `X-Switchboard-User` with a scope, from `trustedProxies` | The audit names the user in `user`, beside the actor. With `sessionsPerClientBy` `user`, the user's sessions count together for `maxSessionsPerClient`. Without a scope, the gateway ignores it. |
| `X-Switchboard-Scope` from `trustedProxies`, for a scope without the project, at its address or an endpoint | HTTP 403 with code -32011 |
| No `X-Switchboard-Scope` from `trustedProxies`, with `scopes` `optional` | As without scopes |
| Any request from another address, when `trustedProxies` is set | HTTP 403 with code -32011, also with `scopes` `optional` |
| No `X-Switchboard-Scope`, with `scopes` `required` | HTTP 403 with code -32011 |
| `X-Switchboard-Scope` from another address, when `trustedProxies` is empty | Ignored, as `X-MCP-Client` is |
| A request for a session with another scope, or with none | HTTP 403 with code -32011 |

When a scope no longer holds a project, its sessions of that project end with the reason `scope changed`. A removed project leaves its scopes on its gateway at once.

The API is `GET` and `POST /api/v1/scopes`, then `GET`, `PATCH` and `DELETE /api/v1/scopes/<name>`, and `POST /api/v1/scopes/<name>/rotate`. The body of `POST` is `{"name", "members": [{"host", "project"}], "profiles": []}`. `PATCH` changes only the fields that it names. It can also set `users` and `oauthOnly`. `POST /api/v1/projects` gives the new project's scope and key in `scope`. The audit records `scope.create`, `scope.update`, `scope.rotate` and `scope.remove`.

### 10.5 Sign in from a command line

`switchboard auth` gets an OAuth token for an agent's command-line client. It works with any OpenID Connect provider,
not only Kanidm. The client then reaches the edge with the token, as in section 10.4.

| Command | What it does |
|---|---|
| `auth login -issuer <url> -client-id <id>` | Reads the provider's discovery document. It signs in with the device grant (RFC 8628) when the provider has one. Else it signs in in a browser, with PKCE and a loopback redirect. |
| `auth token` | Prints an access token that lasts at least one more minute. It refreshes the token when needed. |
| `auth header [-json]` | Prints `Authorization: Bearer <token>`, or the same header as JSON for a client's headers helper |
| `auth proxy -upstream <url>` | A local MCP proxy on `127.0.0.1:8770`. It adds a fresh token to each request. |

| Flag | Default | Meaning |
|---|---|---|
| `-scope` | `openid sb` | The scopes to ask for. Add `sb:<name>` to ask for one Switchboard scope. |
| `-profile` | `default` | The name of the sign-in. Use one profile for each provider or scope. |
| `-browser` | `false` | Sign in in a browser, also when the provider has the device grant |
| `-listen` | `127.0.0.1:8765` | The loopback address of the browser sign-in's redirect. Register `http://127.0.0.1:8765/callback` at the provider. |

The sign-in follows no redirect of the provider, and prints the provider's text with each control character as `?`.
The tokens stay in `$XDG_CONFIG_HOME/switchboard/auth/<profile>.json`, or under `~/.config`. The folder has mode 0700
and each file 0600. The provider must accept a public client: one without a secret.

Use the way that the client supports:

1. A client with its own OAuth sign-in for MCP needs none of this. It finds the provider through the edge.
2. A client that runs a command for its headers uses `switchboard auth header -json`.
3. A client that takes a static header only uses `auth proxy`, and the address `http://127.0.0.1:8770/<secret>/<project>/mcp`. The proxy prints the address with the secret when it starts.
4. A script uses `auth token`.

On a machine without a browser, the device grant is the simplest. Without it, forward the redirect's port first, such
as with `ssh -L 8765:127.0.0.1:8765 <host>`. Then open the address that `login` prints on your own machine.

The proxy listens on a loopback address only, because it adds your token to each request. It removes the client's own
`Authorization`, cookies, scope header and user header. A refresh that the provider refuses ends in 401: run `login` again.

Other users of the machine can reach a loopback address too. So can a web page, through DNS rebinding. So the path must
start with the profile's secret, and the `Host` must be a loopback name. Else it
answers 404 or 421. A path with a `.` or `..` part gets 400. Thus a client cannot reach other paths of the edge
with your token. The secret is in the profile file, which only you can read. A new `login` keeps it. Give the
address with the secret to your client only.

## 11. Units

A unit is a part of a project, such as a board or a sample. One session holds a unit at a time. The `units` capability keeps the claims in the state store (section 13). A kind sets the rules in its `units` field:

```json
"units": {
  "discover": [{"match": "boards/*/*.kicad_pcb", "id": "board:{stem}", "paths": ["{dir}/"]}],
  "samples": {"paths": ["notes/{sha8}/"]},
  "claims": [{"tool": "file_write", "arg": "path", "kind": "path"}],
  "readOnly": ["file_read"],
  "maxPerSession": 1
}
```

| Field | Default | Meaning |
|---|---|---|
| `discover` | None | Rules over the files of the base branch. Each matching file gives one unit. The templates are `{dir}`, `{name}` and `{stem}` of the file. |
| `samples` | None | One unit for each sample, with the id `sample:<name>`. The templates are `{name}` and `{sha8}`. It needs the `store` capability. |
| `claims` | None | The tools whose argument a claim must cover. A dot in `arg` reaches into an object. The argument can be a string, a number or a list of them. A list claims the unit of each value. |
| `claims[].kind` | Required | `path`: a file in the work tree. `sample`: a sample's name or path. `unit`: a unit id. `range`: an address in a unit's `ranges`. |
| `readOnly` | None | Tools that change nothing. When it is set, a tool in neither list needs a held unit. A new tool then fails closed. |
| `maxPerSession` | 1 | The most units that one session holds |
| `submit.checks` | None | Tools of the server that `unit_submit` calls. See section 11.3. |

A `paths` entry that ends in `/` covers a folder. Any other entry covers one file.

| Rule | Detail |
|---|---|
| Claim on touch | A call in `claims` claims the unit that its argument touches. A path that no unit covers is free. |
| A held unit | The call fails. The error names the holder's branch and the free units. |
| `release_unit` | It saves the work first. With the `relay` capability, it then waits up to 5 minutes for the relay's report on the saved commit. The gate reads the claims during the push. If the save or the push fails, the session keeps the unit. |
| The session ends | Its units are free. A parked session keeps them for 24 hours. |
| A gateway restart | The claims of earlier sessions are kept as parked, for 24 hours |
| The owner breaks a claim | The gateway saves and pushes the holder's work first, if the holder is live. Then the unit is free. The old holder cannot take it again, and it gets a notice. |
| Push | The gate refuses a change to a unit that the branch does not hold |

Two units can cover the same path. The gate then refuses that path to a branch that holds only one of them. Do not let units overlap.

A unit of the plan can cover spans of addresses in `ranges`, such as `"0x08004000-0x08008000"`. The end is not in the span. This gives a region of a sample, or a set of functions. A claim rule of kind `range` reads an address, in hex with `0x` or in decimal. The unit with the smallest span that holds the address owns it. So a set of functions inside a region owns its functions. An address that no unit holds is free. A value that is not an address fails the call.

### 11.1 Shared state

Some units are shared state, such as an interface file that two boards use. The `shared` capability gives them an owner and a change process. A kind names them in its `shared` field:

```json
"shared": {
  "units": ["iface:*", "libs"],
  "requires": [{"unit": "board:*", "needs": ["iface:*", "libs"]}]
}
```

| Field | Default | Meaning |
|---|---|---|
| `units` | Required | Patterns of unit ids, as Go's `path.Match`. A unit that matches is shared state. |
| `requires` | None | The units that match `unit` need the shared units that match `needs` |
| `staleness` | `submit` | What a stale unit may not do. See section 11.3. |

The session that holds a shared unit owns it. Other sessions use these tools:

| Tool | What it does |
|---|---|
| `request_change` | Asks the owner for a change, with a text and an optional patch. The owner gets a notice. |
| `list_changes` | Lists the change requests, newest first. A filter can select a status or a target. |
| `resolve_change` | The owner accepts, rejects or supersedes a request. The session that asked gets a notice. |
| `sync_shared` | Puts the latest published version of a shared unit into the workspace, in place of the old files |

A new version comes from a save:

1. The owner saves. The gateway compares the shared unit's files with the latest version, or with the base branch.
2. When they differ, this is the next version. Each unit that needs it goes stale.
3. The holder of each stale unit gets a notice.
4. The holder calls `sync_shared`, checks its work, and saves. The mark goes away.
5. The gate lets the branch push the shared unit's files with exactly the content of the latest version.

A save also removes a mark when the branch already has the latest version. `workspace_status` shows the stale marks and the open requests.

The owner can also resolve a request on the portal's Changes page. The API is `POST /api/v1/projects/<p>/changes/<id>`, with `status` and `note`. The audit log records it. The session that asked gets a notice.

A notice rides on the next result of any tool, as a text block that starts with `Switchboard notice:`. A session with a GET stream also gets it at once as `notifications/message`.

The state is in the state store (section 13). These limits apply:

| Limit | Value |
|---|---|
| Text of a request or a note | 4000 characters |
| Patch | 64 KiB |
| Open requests in a project | 500 |
| Open requests of one session | 50 |
| Resolved requests that a project keeps | The last 100. The audit log keeps the outcome of each one that the owner resolved. |
| Files of one shared unit | 2000, and 64 MiB in all |

The reducer of records is the `records` capability. See section 11.5.

### 11.2 Lead and plan

The lead is one session of a project that plans the units. The owner makes a session the lead on its page in the portal, or with `POST /api/v1/sessions/<id>/lead`. An agent cannot make itself the lead. A project has at most one lead. The lead role ends when the session ends, or with `DELETE /api/v1/sessions/<id>/lead`.

The lead may:

- Hold more units than `maxPerSession`
- Claim a reserved unit
- Resolve any change request
- Call `plan_units`

`plan_units` takes an `action`:

| Action | Effect |
|---|---|
| `create` | Adds a unit with an id, `paths` or `ranges`, and an optional `requires`. A unit with `ranges` can name its `sample`. It replaces the plan's unit with that id. |
| `remove` | Removes a unit from the plan. A unit that the kind's rules find stays. |
| `set_requires` | Sets the shared units that a unit needs |
| `assign` | Keeps a unit for a client name or a branch, at once. An empty `to` drops it. |

`create`, `remove` and `set_requires` write `.sessions/units.json` in the lead's workspace. The lead saves, and the owner merges the branch into the base branch. The units change when the base branch has the plan. Only the lead's branch may push the plan file: the gate refuses it from other branches.

```json
{"units": [
  {"id": "sheet:power", "paths": ["boards/main/power.kicad_sch"], "requires": ["iface:main-to-io"]}
]}
```

A unit can be inside another unit, such as a sheet in a board folder. The unit with the longest path then owns the path. The claim on touch, the read-only binds of the runner and the gate use this rule. Thus the holder of the sheet can change and push the sheet, but no other file of the board. A plan unit replaces a discovered unit with the same id. A plan that is not valid is left out whole, and `list_units` gives the reason in `planError`. The plan is JSON, not YAML, so the gateway needs no YAML parser. A plan has at most 1000 units and 1 MiB.

### 11.3 Submit

A worker calls `unit_submit` when a unit is done. The call follows these steps:

1. The session must hold the unit.
2. The checks of other capabilities run. With the `shared` capability, a stale unit fails.
3. The server's tools in `units.submit.checks` run. A result with `isError` fails.
4. The gateway saves the work. With the `relay` capability, it waits for the push.
5. The unit is ready for review on the branch, at the saved commit.

```json
"units": {
  "submit": {"checks": [
    {"tool": "run_drc", "arguments": {"board": "{path}"}},
    {"tool": "interface_check", "arguments": {"unit": "{unit}"}}
  ]}
}
```

The string values of `arguments` can hold `{unit}`, the unit's id, and `{path}`, its first path. The gateway calls these tools as it is, so the claim rules do not apply to them.

A failed check gives the agent each tool's text. `list_units` shows the ready branch and commit of each unit. A later save on the branch removes the mark, with a notice. The portal's units page shows the marks. The owner reviews the branch, merges it on GitHub, and clicks Reviewed. The API is `DELETE /api/v1/projects/<p>/ready/<unit>`.

The `staleness` field of `shared` sets what a stale unit may not do:

| Value | Effect |
|---|---|
| `notice` | The holder gets a notice. Nothing is refused. |
| `submit` | Also, `unit_submit` refuses the unit until the holder takes the new version. This is the default. |
| `push` | Also, the gate refuses the unit's files from the holder's branch. |

With `push`, the WIP push at the end of a session fails, so the session parks. This rule does not apply to a parked session, so its work is not lost.

### 11.4 Read-only mounts

With the runner, a server cannot write the units that its session does not hold. This is the second layer of design.md section 9.4. The first layer checks tool arguments, and the third is the gate. The second layer also covers a shell tool of the server.

1. When the server starts, the runner binds the paths of each unit that the session does not hold read only.
2. Before each call reaches the server, the gateway compares the locked paths with the session's claims.
3. The runner then runs `systemctl bind` in the live unit. It locks the paths of a released or broken unit. It opens the paths of a new claim.

A path that a held unit also covers stays open. The runner refuses a path outside the session's work folder. It does not bind a link, because systemd follows it. A path that is not there is not locked.

A save needs the server to stand still. git looks at each file, and then opens it by its name. A server could swap in a link in between, and git would read a file of the gateway's user. So the runner freezes the session's units while git reads the files, with `systemctl freeze`. The save fails when they do not freeze. No unit of the session starts in that time.

Without the runner, the server runs as the gateway's user. Only the first and third layers apply, and a save does not stop the server.

### 11.5 Records

The `records` capability turns a server's tool calls into records, such as the name of a function at an address. The generic records reducer merges the records of all sessions. It knows no tool of any server. A kind maps its tools to records in its `records` field:

```json
"records": {
  "dir": "notes/{sha8}/",
  "tools": [
    {"tool": "rename_function", "record": "name", "addr": "address", "value": "new_name", "why": "why"},
    {"tool": "set_comment", "record": "comment", "addr": "address", "value": "comment"}
  ],
  "import": {"tool": "import_names", "arguments": {"file": "{path}"}}
}
```

| Field | Default | Meaning |
|---|---|---|
| `dir` | `notes/` | The folder of the records in the work tree. Its last part can be `{sample}` or `{sha8}`: each sample then has a folder. This needs the `store` capability. |
| `tools[].tool` | Required | A tool of the server |
| `tools[].record` | Required | The record's kind, such as `name`. Use a-z, 0-9 and `-`. |
| `tools[].addr` | Required | The argument with the address, in hex with `0x` or in decimal |
| `tools[].value` | Required | The argument with the value |
| `tools[].why` | None | The argument with the reason, if the tool has one |
| `import` | None | A tool of the server that loads a merged file. See below. |

A dot in an argument's name reaches into an object. When the server answers a mapped call without an error, the gateway writes a record:

```json
{"id": "<session>/1", "addr": "0x8004010", "kind": "name", "value": "init_clock", "why": "...", "session": "<session>", "unit": "region:a", "ts": "..."}
```

Here and in the file names, `<session>` is the session's handle (section 12.1).

With a template in `dir`, the record's sample gives its folder. The unit that owns the address gives the sample: a plan unit with `ranges` can name its `sample`. When no unit owns the address, a held unit with a sample gives it. A record without a sample goes to the rejected file in the folder before the template. The agent then gets a notice.

The record goes to `<dir><session>.jsonl` when the session may write there. That is so when the session holds the unit whose `ranges` own the address. When no unit owns the address, the session must hold a unit. The lead may write anywhere. Any other record goes to `<dir>rejected-<session>.jsonl`, and the agent gets a notice. This is the commit filter of design.md section 9.2. A save commits the files with the rest of the work.

The lead merges the workers' branches into its own branch, then calls `reduce_records`. It reads each `<dir>*.jsonl` but the rejected files. It reads `merged.jsonl` too, so records of a file that a branch no longer holds stay. A record in two files counts once. The gateway also keeps each record that it writes in a journal in its store. The files only say which records a branch has. The reducer takes each record from the journal. It leaves out a line that the journal does not have, or that differs from it. It also leaves out a rejected record in any file. The agent can change its files, so this keeps a worker from taking the lead's authority. `reduce_records` tells the lead how many lines it left out. It writes `<dir>merged.jsonl` and `<dir>conflicts.md`. With a template, it merges each sample's folder on its own. These rules apply in order:

1. A session's later record for an address and kind replaces its earlier one.
2. A record of the lead with `supersedes` replaces that record, and wins its address and kind. The unit that owns the address can do the same.
3. A record from the unit that owns the address wins.
4. Records with one value give that value. Records with two or more values are all kept, and make a conflict.

`reduce_records` lists the conflicts with their record ids. The lead picks a winner with `pick`, a record id. The gateway then adds a lead record that supersedes it, and merges again. Only the lead's branch may push `merged.jsonl` and `conflicts.md`: the gate refuses them from other branches.

The gateway keeps the conflicts of the lead's last merge in the state store (section 13). `list_changes` gives them in `recordConflicts`, when the kind also has `shared`. The portal's units page shows them. The owner can pick a winner there, or with `POST /api/v1/projects/<p>/picks` and `{"id": "<record id>"}`. The audit log records it, and the lead gets a notice. The lead's next merge adds a lead record for each pick that its work tree holds. `GET /api/v1/projects/<p>/conflicts` gives the conflicts.

The reducer also runs when a unit is submitted, before the save:

| Who submits | Effect |
|---|---|
| The lead | The gateway merges, and the save commits `merged.jsonl` and `conflicts.md` |
| A worker | The gateway merges in memory and writes nothing. The agent gets a notice of conflicts with its own records. |

A conflict does not fail the submit. The lead or the owner picks the winner after the review.

With `import`, the gateway loads the merged files into each new server process. This happens before the agent's first call reaches the server. A restarted server is a new process. The gateway calls the tool once for each `merged.jsonl` in the work tree. The string values of `arguments` can hold `{path}`, the file's absolute path, and `{dir}`, its folder in the work tree. A load that fails gives the agent a notice, and the call goes on.

## 12. Admission and drain

The gateway checks these limits before a new session starts. Ending sessions do not count.

| Limit | Check |
|---|---|
| Client | The client has fewer than `maxSessionsPerClient` live sessions in all projects. See section 12.1. |
| Sessions | The project has fewer than `maxSessions` live sessions |
| Memory | The `memoryReserve` of each live session, plus the new one, is not more than `memoryBudget` |

At a limit, the gateway ends the session that is idle longest. It does this only when that session is idle for its kind's `evictAfterIdle` or more. The session ends with the reason `evicted`, and its end path pushes its WIP commit. When no session is idle for that time, the new session gets HTTP 503. The error names each live session, its client, its branch and its idle time. It also tells when to try again.

### 12.1 Clients

Each session has a client name. The gateway shows it in the portal, the audit and the log. By default the name comes from `clientInfo.name` in `initialize`. The agent chooses that name.

Set `trustedProxies` to the addresses of the edge. Then the edge can name the client with the `X-MCP-Client` header, for example from the name of the token. The gateway reads the header only from those addresses. From other addresses, it ignores the header. The edge must set the header, not add it: a request with the header two times gets HTTP 400.

A session has two names:

| Name | Detail |
|---|---|
| Handle | 16 characters. It names the session in its folders, commits, records, claims, notices, events, the audit, the log and the portal. It does not open the session. |
| Secret id | The `Mcp-Session-Id` that `initialize` gives: the handle, a dot and 128 random bits. Only the client gets it. The gateway writes it to no file, commit, log line, event or audit row. |

A request with only the handle gets HTTP 404. A session of an older gateway has its full old id as its handle. Thus its folders, records and claims still match after an upgrade.

A session answers only the client that the edge named when it opened. A request with the session's secret id from another client gets HTTP 404.

Without names from the edge, the secret id alone opens the session. So the gateway warns when the MCP listener has no `trustedProxies` and `scopes` is not `required`. The warning is in the log at start and in the output of `switchboard gateway -check`. The gateway still starts. To remove the warning, do one of these:

- Set `trustedProxies` to the edge's addresses. Let the edge set `X-MCP-Client` or `X-Switchboard-Scope` on each request.
- Set `scopes` to `required` (section 10.4).

A scope from the edge also names the client: `scope:<name>`. See section 10.4.

`maxSessionsPerClient` counts only sessions that the edge named. A name from `clientInfo` does not count. If it did, an agent could take the name of another client and fill its limit. At the limit, the gateway ends the idle session of that client that is idle longest, as above.

### 12.2 Drain

A drain stops new sessions and ends each live session with the reason `drain`. Drain the host before a host reset. Drain one project to stop its work and keep the other projects running.

| Path | Does |
|---|---|
| `POST /api/v1/drain` | Starts a drain |
| `DELETE /api/v1/drain` | Lets new sessions start again |
| `GET /api/v1/drain` | Gives the state. `safe` is true when no session is live or parked. |
| `/<host>/drain` | The same in the portal. Type the host name to start the drain. |
| `POST`, `DELETE` and `GET /api/v1/projects/<name>/drain` | The same for one project |
| `/<host>/projects/<name>/drain` | The same for one project in the portal. Type the project name to start the drain. |

A project that drains refuses new sessions with code -32007, and the error names the project. A host drain covers each project. While the host drains, you cannot resume one project on its own. The state of a project drain is in memory: a gateway restart ends it, as it ends a host drain.

### 12.3 Readiness

`GET /readyz` on the MCP listener tells whether a new session can start. It tests what a session needs, so an edge can stop sending sessions before one fails. `GET /api/v1/version` on the portal only tells that the gateway runs.

| Check | Passes when | Present |
|---|---|---|
| `state` | The gateway can write and remove a file in `stateDir` | Always |
| `space` | `stateDir` has at least `minFreeSpace` bytes free | Always |
| `runner` | The runner answers a ping on its socket | With `runner` |
| `drain` | The host does not drain. A drain of one project does not count. | Always |
| `runners` | Each remote runner in `runners.remote` is connected | With `runners` |

The answer is HTTP 200 when each check passes, else HTTP 503. The body also has `warnings`. A warning is a check that does not change the answer:

| Warning | Passes when | Present |
|---|---|---|
| `relay` | The relay called the relay API in the last 2 minutes | When a kind uses the `relay` capability |

A new session starts without the relay, so `relay` is a warning. The body is JSON:

```json
{"ready":false,"checks":[{"name":"state","ok":true},{"name":"space","ok":true},{"name":"drain","ok":false}],"warnings":[{"name":"relay","ok":true}]}
```

With `?verbose`, each failed check and warning also has a `reason`. A reason is a fixed text. It names no path, no address and no secret. The log has the full error, once when a check starts to fail.

The probe needs no token, as it tells only the names and the states. It does not change with the project or the client. It answers `GET` and `HEAD` only.

The probe is cheap and has a time limit:

- The `state`, `space` and `runner` checks run at the same time, for at most 2 seconds. A check without an answer in that time fails.
- Their results stay for 3 seconds. Many probes in that time run the checks only once.
- A check that hangs, such as on a disk that does not answer, keeps one run at most. The next probes fail it until that run returns.
- The `relay`, `drain` and `runners` checks read the gateway's memory at each probe. So a drain shows at once.

The relay long-polls the events for 25 seconds at a time. So a live relay calls much more often than every 2 minutes. When the relay stops, sessions still start and work. Their pushes wait in the end path, or the session parks. Kinds without the relay do not change. A gateway that has just started fails `relay` until the relay calls for the first time.

Each remote runner runs at least one kind. While a runner is away, a new session of its kinds cannot start. So `runners` is a check, not a warning. A runner within its reconnect grace also fails `runners`. Its sessions wait for it, but a new session of its kinds is refused until it is back. A gateway that has just started fails `runners` until each runner connects.

The hub's Hosts page shows "Not ready" and the failed checks for each host that is not ready. It shows "Warning" and the failed warnings, such as `relay`. A host that drains shows "Draining" only. `GET /api/v1/host` gives the result in `ready`, with the reasons. A gateway older than 0.5 gives no `ready`.

### 12.4 The call log

The gateway writes one line to its log for each `tools/call`, when the call ends. The journal keeps the line after the session is gone. The session's page in the portal shows only the last 50 calls of a live session.

| Field | Value |
|---|---|
| `msg` | `tool call` |
| `actor` | `scope:<name>` or `client:<name>`, as in the audit |
| `user` | The user of an OAuth token, or empty |
| `project`, `endpoint`, `session` | Where the call ran. `session` is the handle, which does not open the session. |
| `tool` | The name of the tool, also of the gateway's own tools |
| `result` | `ok`, `error` when the tool gave an error, or `failed` when the call gave a JSON-RPC error |
| `detail` | The message of a failed call |
| `seconds`, `size` | The time of the call, and the size of its result in bytes |
| `arguments` | The first 2 KiB of the arguments. A character that is not printable, such as a line break, is a space. |
| `argumentsSize` | The size of the whole arguments, in bytes. Above 2048, the line does not have all of them. |

Read the calls of today with their arguments:

```bash
journalctl -u switchboard-gateway --since today -o cat | jq 'select(.msg == "tool call")'
```

The line never holds the result of a tool. Arguments can hold file text, shell commands and secrets that an agent typed. The log keeps them as long as the journal does, and so does each place that the journal goes to. Set `callLog` to `no-arguments` to leave them out, or to `off` for no lines.

Limits of the call log:

- A call that still runs when the gateway crashes has no line.
- Only calls through the gateway have a line. A program that an agent starts in its session can do more than the calls show.
- Root on the gateway's host can write false lines. Send the journal to another host to keep the lines that are already written.

## 13. Crash recovery

The gateway keeps its state in one SQLite database, `<stateDir>/state.db`, in WAL mode. It holds the projects, the session records, the parked sessions, the kind limits and the held scopes. It also holds the deploy keys, the relay's reports and the outbox of commands for the relay. The capabilities keep their state of each project there too: the claims, the shared units and the records. On the hub, it also holds the scopes and the hosts that the portal added. The file has mode 0600: it holds the hashes of the scope keys. When a project is removed, all its state goes in one transaction. A change that touches more than one of them is one transaction. A failed change leaves the store as it was. At start, the gateway moves each JSON file of an older version into the store once. Then it renames the file to `<name>.imported`. The file `projects.json` is the exception. The gateway reads it only into an empty store. It keeps the file as a readable copy of the projects. It writes the file again after each change.

Each session has a private directory, `<stateDir>/projects/<project>/private/<session>`. The server does not use it. The gateway writes the session's record to the store when the session is prepared. The workspace capability writes `workspace.json` in the private directory, with the branch. At start, the gateway reads each session directory, and the records of the store.

| Session | Result |
|---|---|
| Parked | The session shows as parked again |
| Has a record of a known project | An orphan. The gateway runs its end path with the reason `orphaned`, so its WIP commit is pushed. |
| Has a record, but a capability cannot read its own state | Parked, with the reason `orphaned` |
| Has no record, a bad one, or its project is gone | Parked, with the reason `orphaned`. The directory stays for the owner. |
| `workspace.json` names a branch that a session may not write | Parked, with the reason `orphaned`. The branch does not move. |
| A private directory with no session directory | Deleted. It is left from a crash in the end path. |

With the runner, a session's server can still run after a crash of the gateway. The runner keeps it for its reconnect grace. So the end path first waits until the runner is back and has stopped the session's units. Only then does it save the work.

The same wait applies when the runner itself was killed or lost its connection. It does not apply after a normal stop of the runner. That runner has said that its units ended, so the gateway saves without it.

- When the runner does not come back in 10 minutes, the session parks. Its directory stays.
- When the gateway stops during the wait, the session stays an orphan. The next start runs its end path.

A parked session keeps its directory for `parkedRetention`, a week by default, from when it ended. After a restart, that time still counts from the end in the store. A session that the gateway parks at start counts from the start. The session page in the portal shows when the time ends. Then the gateway deletes the session's directories, with the work in them. The audit log gets `session.discard`, with the actor `gateway`. To keep the work, push it by hand, or set `parkedRetention` to `0s`.

The audit log has `session.start` and `session.end` for each session, with the client as the actor. The session's record names its endpoint. A recovered session keeps it. When the config no longer has the endpoint, the end path runs as for the project's own endpoint.
The actor is `client:<name>`. Thus an agent cannot pick a name that shows as an SSO user, such as `owner`.

The agent chooses its client name and its tool names, and its server chooses its error texts.
The gateway keeps and shows them, so it limits each one:

| Text | Limit |
|---|---|
| The client name from `clientInfo.name` | 64 bytes |
| The tool name of a call | 128 bytes |
| The error text of a failed call | 512 bytes |

The gateway cuts a longer text and drops bytes that are not UTF-8.
It changes each rune that is not printable to a space, such as a control, bidi or zero-width rune.

## 14. Connection limits

These limits apply to each listener: the MCP listener, the relay API, the portal and the remote runners. They are fixed in this version.

| Limit | Value | Result |
|---|---|---|
| Headers | 10 seconds | A client that does not send its headers in this time is cut off |
| Body | 30 seconds, plus 1 second for each 16 KiB read | A client that sends its body slower than this is cut off |
| Idle connection | 2 minutes | A kept-alive connection with no new request closes |
| Open connections | 512 | More clients wait until a connection closes |

The body limit applies only while the gateway reads a request body. A GET stream and a long call have no time limit. A sample upload of 1 GiB needs a rate of about 16 KiB each second or more.

## 15. Runner

The runner is a small root service. It starts each server in a transient systemd unit, as another user. The NixOS module sets it up. See [nixos.md](nixos.md), section 4.

The runner of the gateway's host is a shared runner. It is the remote runner of section 16, with `shared` set. It speaks the same protocol, but it dials the gateway's unix socket, not a TCP port. Root thus listens on no socket. Only the gateway's user and root may enter the socket's folder.

```bash
switchboard runner -config /etc/switchboard/runner.json
```

With `-check`, the runner checks the config and exits, as the gateway does (section 2.1). It does not read the token, or find the group or the users of the kinds. The runner does these at start or when it starts a unit.

```json
{
  "gateway": "unix:/run/switchboard-gateway/runner.sock",
  "shared": true,
  "tokenFile": "/run/credentials/switchboard-runner.service/token",
  "stateDir": "/var/lib/switchboard",
  "group": "switchboard-units",
  "kinds": {
    "firmware": {
      "user": "switchboard-server", "memoryMax": "2G", "tasksMax": "512",
      "server": {"command": ["/run/current-system/sw/bin/firmware-mcp", "{workspace}"], "env": {"HOME": "{home}"}}
    }
  }
}
```

The fields are those of section 16, with these changes:

| Field | Default | Meaning |
|---|---|---|
| `gateway` | Required | `unix:` and the absolute path of the gateway's `runner.socket` |
| `shared` | Required | `true` |
| `name` | `local` | Only the shared runner has this name. The gateway's `runners.remote` cannot use it. |
| `certSha256`, `caFile`, `insecure` | None | Not allowed. A unix socket has no TLS. |
| `stateDir` | Required | The gateway's `stateDir` |
| `group` | Required | The group of each server. Use a group of its own that the gateway's user is in, not the gateway's main group. |
| `kinds.<name>.user` | Required | The user of this kind's servers. It cannot be root or the gateway's user. |
| `kinds.<name>.cache`, `kinds.<name>.view` | None | The `command` and `env` of the cache's builder, and of a render view's builder. Only a shared runner has them. |

The gateway's config names the socket and the token:

```json
{"runner": {"socket": "/run/switchboard-gateway/runner.sock", "tokenFile": "/run/credentials/switchboard-gateway.service/runner-local-token"}}
```

The gateway makes the socket with mode `0600`. The runner reads the user of the socket's other end from the kernel. It refuses a gateway that runs as the user of a kind. The units of that kind could otherwise read the gateway's state.

The commands are a copy of the gateway's commands for the kind. The NixOS module writes them from the gateway's `kinds`, so you write them once. The runner starts no other program.

The gateway sends no command. Each request names the kind, the project, the session and the endpoint. The runner takes the command and its env from its own config. It refuses a request when:

- The kind or the endpoint is not in its config
- A name has characters outside its rules
- The working directory is not a real folder in the session's folder
- A locked path is not in the session's folder
- A unit with the same name is live

A shared runner runs a session in the gateway's session folder, `projects/<project>/sessions/<session>`. The gateway makes the folder. A remote runner uses a folder of its own, and refuses a working directory and locked paths.

The runner fills in each template only with a value that it checks itself:

| Template | Value that the runner allows |
|---|---|
| `{session}`, `{project}` | The session and the project of the request |
| `{workspace}`, `{home}` | A clean path in the session's folder |
| `{sidecar.<name>.socket}` | The socket of that sidecar in the session's socket folder |
| `{out}`, `{src}` | A clean path in the build's folder |
| `{sample}` | A clean path in the project's samples |
| `{name}`, `{sha256}`, `{commit}` | A valid sample name, a SHA-256 and a commit id |

Thus a gateway that is taken over cannot run another program, argument or environment as a kind's user.

The runner then runs `systemd-run --pipe`. The server's standard input and output are the gateway's connection. The unit has these properties:

| Property | Value |
|---|---|
| `User`, `Group` | The kind's user, and `group` |
| `TemporaryFileSystem` | The state directory. The server sees an empty folder. |
| `BindPaths` | The session folder, and the session's socket folder when the kind has sidecars. With `sharedTmp`, the session's `tmp` folder at `/tmp` and `/var/tmp`, in place of `PrivateTmp`. |
| `BindReadOnlyPaths` | The project's samples and cache, when the folders are there |
| `ReadOnlyPaths` | The locked paths of the session, such as the units that it does not hold |
| Hardening | `ProtectSystem=strict`, `ProtectHome`, `PrivateTmp`, `PrivateDevices`, `ProtectProc=invisible`, `PrivatePIDs`, no capabilities, and more |
| `UMask` | `0007`. The gateway is in `group`, so it reads and changes the files. The gateway's own group is another one. |
| `TimeoutStopSec` | The kind's stop grace |

To stop a server, the gateway first closes the server's input. After the grace, it asks the runner for SIGTERM, then SIGKILL. The runner sends a signal only to a unit that it started.

Each unit has a PID namespace and a `/proc` of its own (`PrivatePIDs`). So a unit cannot see or reach the processes of another unit of the same user. PID 1 of a namespace gets only the signals that it handles. So the runner starts each command under `switchboard init`, which is PID 1. It passes SIGTERM, SIGINT, SIGHUP, SIGQUIT, SIGUSR1 and SIGUSR2 on to the command, and reaps orphans.

The gateway asks the runner to make a path of a live session read only, or writable again. The runner checks that it started the unit. The path must be in the unit's work folder. The runner then runs `systemctl bind` with `--read-only` or without it. See section 11.4.

systemd resolves each path again after the runner's check. So a unit of the session could put a link in the path in the meantime, and get another folder. The runner prevents this:

- It gives the locked paths at the start as `ReadOnlyPaths`. systemd resolves them in the unit's own view. A link can then only make a folder of that view read only.
- Before a `systemctl bind`, it freezes `switchboard.slice` with `systemctl freeze`. It checks the path only when systemd says that the slice is frozen. It thaws the slice after the bind. If the slice does not freeze, the runner refuses the bind. Each bind stops all the units for a short time.
- The runner gives the session's socket folder the sticky bit. A unit can then not rename the runner's `tmp` folder in it. The runner refuses a `tmp` folder that is a link.

The gateway asks the shared runner for a build. The request names the kind, the project, the build, the builder (`cache` or `view`) and its values. A cache build runs with `systemd-run --wait`, in the unit `switchboard-build-<id>`. It is not connected to the gateway. Its output goes to the journal. The unit binds only the build's folder, sees the samples read only, and has `PrivateNetwork=yes`. The runner sends the exit code to the gateway when the unit ends. When the gateway cancels the request, the runner kills the unit.

With the runner, each sidecar runs in a unit of its own, `switchboard-sidecar-<session>-<name>`. The probe's sidecars use `switchboard-sidecar-probe-<kind>-<name>`. The probe of an endpoint with its own server adds `_<endpoint>` to the kind in these names, such as `switchboard-probe-<kind>_<endpoint>`. No kind has a `_` in its name, so two probes never share a unit. A sidecar's unit has the same user, limits, folders and hardening as the server's unit. Its input is empty. Its output goes to the gateway's log.

### 15.1 Limits below the cap

The runner's `memoryMax` and `tasksMax` are a cap. The owner can set lower limits for a kind on the Kinds page of the portal, or with this request:

```bash
curl -X PUT -H 'X-Portal-Request: 1' -d '{"memoryMax":"1G","tasksMax":"256"}' https://<edge>/api/v1/kinds/firmware/limits
```

An empty field takes the cap. The gateway keeps the limits in its store. Each spawn of a session's server or sidecar sends them to the runner. The runner refuses a spawn above the cap. A project's `memoryMax` can lower the memory of its own sessions more (section 5). The probe and the cache builds always get the cap. Only units that start after a change get it. If Nix lowers the cap below a saved limit, the cap applies.

The runner tells the gateway its caps when it connects. Before then, the gateway refuses a change of the limits. Without the runner, a kind has no unit limits, and the request gives 409.

The runner makes the socket folder `sock/<session>` with mode `1770`: the sticky bit keeps a unit from renaming the runner's entries. The runner binds it into each unit of the session. Thus the server, the sidecars and the gateway reach the sockets through the group. The folder `sock` has mode `0710` and the same group. The gateway can go through it to a socket, but cannot list the sessions.

The gateway makes a locked path read only in the server's unit and in each sidecar's unit. Thus a sidecar cannot change a unit that the session does not hold.

A sidecar reads no input, so it cannot see that the gateway stopped. The runner watches the gateway's connection in its place. When the connection closes, the runner stops the sidecar's unit.

### 15.2 One slice for all units

The runner puts each unit in `switchboard.slice`, with `systemd-run --slice`. This is true for servers, sidecars, the probe and the cache builds. A build or a probe uses the same tools as a session. Thus it counts in the same total. The slice is not in `system.slice`. The gateway, the relay and the runner stay in `system.slice`, outside the total.

The NixOS module makes the slice and sets its limits from `runner.slice` (see [nixos.md](nixos.md), section 4). The default `MemoryMax` is 80% of the machine's memory. The portal does not show or change the slice's limits. Without the module, systemd makes the slice with no limits.

| Limit | Applies to |
|---|---|
| The kind's cap, or the owner's lower limit (15.1) | Each unit |
| `runner.slice` | All the units together |

At the slice's `MemoryMax`, the kernel first takes back cache. When that is not sufficient, it kills a process in the slice. That process can be in a session that did not grow. systemd then stops the unit of that process, and `systemd-run` ends. Thus the gateway sees the same thing as when the server exits:

- A killed server makes its session broken. Calls get error -32002. `workspace_restart` starts a new server in a new unit.
- A killed sidecar stays stopped until the session's server starts again. Then it starts again too.
- A killed build gives a `failed` cache entry. The gateway runs a killed probe again.

The kernel can also kill the runner. Its units then run on without it. The next run of the runner stops them before it connects. A session that ends in the meantime waits for that before its save (section 13).

The journal has the kernel's message and the name of the unit, such as with `journalctl -k -g oom`.

## 16. Remote runners

A remote runner runs a kind's servers on another host than the gateway. The runner dials the gateway. The gateway's host opens no connection. The gateway uses a remote runner as it uses the local one: it starts and stops sessions there. The design is in [design.md](design.md), section 6.6. The NixOS module sets up both sides: see [nixos.md](nixos.md), section 4.1.

```text
host A (opens nothing)                 host B (reaches the internet)
+-------------------------------+      +----------------------------+
| gateway + portal              |<-----| remote runner              |
| local runner: firmware kinds  |  TLS | browser kinds, sidecars    |
+-------------------------------+      +----------------------------+
```

The gateway's config names each runner and its kinds. The kind itself stays in `kinds`, with its capabilities, times and view, but without `server`, `sidecars` and `sharedTmp`:

```json
{
  "kinds": {"browser": {"capabilities": ["sidecars", "view"], "view": {"type": "vnc", "sidecar": "display", "web": "/run/current-system/sw/share/novnc"}}},
  "runners": {
    "listen": "0.0.0.0:8403",
    "certFile": "/run/secrets/runners.crt",
    "keyFile": "/run/secrets/runners.key",
    "remote": {"web": {"tokenFile": "/run/secrets/runner-web", "kinds": ["browser"]}}
  }
}
```

The runner has its own config, and runs `switchboard remote-runner -config <file>`. With `-check`, it checks the config and does not start, as the other roles do:

```json
{
  "gateway": "https://gateway.example.internal:8403",
  "name": "web",
  "tokenFile": "/run/secrets/runner-web",
  "certSha256": "<64 hex digits>",
  "stateDir": "/var/lib/switchboard-runner",
  "group": "switchboard-runner",
  "kinds": {
    "browser": {
      "user": "browser",
      "memoryMax": "1500M",
      "server": {"command": ["/run/current-system/sw/bin/browser-mcp", "--display", "{sidecar.display.socket}"]},
      "sidecars": {"display": {"command": ["/run/current-system/sw/bin/websockify", "--unix-listen", "{sidecar.display.socket}"]}},
      "sharedTmp": true
    }
  }
}
```

| Field | Default | Meaning |
|---|---|---|
| `gateway` | Required | `https://host:port` of the gateway's `runners.listen`. With `insecure`, `http://host:port`. |
| `name` | Required | The runner's name in the gateway's `runners.remote` |
| `tokenFile` | Required | An absolute path. The file holds the same token as the gateway's, at least 32 characters. |
| `certSha256` | None | The SHA-256 of the gateway's certificate, in hex. The runner accepts only that certificate. |
| `caFile` | None | An absolute path. The CA certificates that sign the gateway's certificate, in PEM. Set it or `certSha256`. |
| `insecure` | `false` | Plain TCP. Only for tests. |
| `stateDir` | Required | An absolute path. It holds the sessions' folders and sockets. |
| `group` | Required | The group of each unit and of the sessions' folders |
| `reconnectGrace` | `2m` | How long the runner keeps its sessions when the connection drops |
| `systemdRun`, `systemctl` | From `PATH` | The systemd tools |
| `kinds.<name>.user` | Required | The user of the kind's units. Do not use root. |
| `kinds.<name>.memoryMax`, `kinds.<name>.tasksMax` | None | The cap of each unit of the kind |
| `kinds.<name>.server` | Required | The server's `command` and `env`, as in section 3 |
| `kinds.<name>.sidecars.<name>` | None | A sidecar's `command`, `env`, `ready` and `startTimeout`, as in section 4.1 |
| `kinds.<name>.sharedTmp` | `false` | The units of a session share one private `/tmp`, as in section 4.2 |
| `kinds.<name>.endpoints.<name>.server` | None | The server of an endpoint, with `command` and `env`. Another endpoint runs the kind's server. |

The runner fills in the templates with its own paths. `{workspace}` is `<stateDir>/sessions/<session>/work`. A sidecar's socket is in `<stateDir>/sock/<session>`.

### 16.1 Connection

The runner dials the gateway, checks its certificate, and sends its name, its token, its version and its kinds. The gateway compares the token in constant time. It refuses the runner when:

- The name is not in `runners.remote`, or the token is wrong
- The runner does not offer a kind that the gateway gives it
- A kind's `sidecars` capability, or its `view.sidecar`, does not match the runner's sidecars

The gateway writes each refusal to the audit, as `runner.connect` with the result `refused`. The runner tries again after 2 seconds.

After the check, the connection carries HTTP/2, with the gateway as the client. The gateway then probes each kind of the runner. Until the first probe ends, an `initialize` for the kind gets HTTP 503 and code -32010. A probe that fails runs again after 5 seconds. Each wait is twice the last one, up to 5 minutes.

| Stream | Carries |
|---|---|
| `POST /v1/start` | A session's server, or a probe: the request's body is the standard input, the response's body the standard output |
| `POST /v1/attach` | A session's server again, on a new connection after a drop |
| `POST /v1/signal` | TERM or KILL to a unit that the runner started |
| `POST /v1/end` | The end of a session's sidecars. At the end of the session, the runner also deletes its folders. The runner of the gateway's host opens the session's folder to the gateway instead. |
| `GET /v1/usage` | The memory and CPU of a unit, for the Resources page |
| `POST /v1/logs` | The lines of a session's sidecars. The gateway writes them to its log. |
| `POST /v1/view` | One connection to a sidecar's socket, such as a display's WebSocket. The request's body goes to the socket. The response's body is the socket's output. |

The view of a remote session works as a local one. The portal checks the `Origin` of the WebSocket as for a local view. Then it carries the WebSocket on a `/v1/view` stream. The runner connects the stream only to a sidecar of a session that runs on it.

A start names only the kind, the project, the session, the client and the owner's limits. The runner refuses a start with any other field, such as a command. Thus a gateway that is taken over cannot run another command on the runner's host. The runner's cap wins over a higher limit of the owner.

### 16.2 When the connection drops

The runner keeps its sessions for `reconnectGrace`. Their servers and sidecars go on. The runner dials the gateway again.

| Time | The gateway | The runner |
|---|---|---|
| The drop | Ends each call in flight of the runner's sessions with code -32010 | Keeps the output of each server, up to 256 lines. Then the server waits. |
| Within the grace | Answers each call of the runner's sessions with code -32010 | Dials again |
| The runner is back | Takes each server again with `POST /v1/attach`. The sessions go on. | Passes on the output that waited |
| Past the grace | Parks each session of the runner, with the reason `runner lost` | Stops each server and its sidecars, and deletes the sessions' folders |

A call in flight at the drop is lost. The client can send it again. A runner that stops, such as for an update, first stops its servers. The gateway then sees the server end, as for a local server.

### 16.3 What a remote kind can have

| Part | On a remote runner |
|---|---|
| `workspace: scratch` | A folder on the runner's host. It is deleted at the end. |
| `workspace: git` | Refused at start in this version |
| `store`, `cache`, `units`, `shared`, `records`, `relay` | Refused at start: they need the gateway's folders |
| `sidecars`, `view` | Yes. The runner's config has the sidecars. |
| `tools`, `endpoints` | Yes. The gateway's config has the tool lists. The runner's config has the server of each endpoint that has one of its own. |

An endpoint of a remote kind has no `server` in the gateway's config. The runner's config can have a server for it. Then the endpoint runs that server, and its probe has a unit of its own. Else it runs the kind's server, and must have `tools`. When the runner connects, the gateway refuses a server for an endpoint that the kind does not have. It also refuses an endpoint with no `tools` and no server on the runner. The runner refuses a start for an endpoint that its config does not have.

The audit names the runner of each session start and end, as `runner <name>` in the target. For an endpoint's session, the target is `<endpoint>, runner <name>`.

### 16.4 In the portal

The Kinds page shows where each kind runs: `local`, or `Runner <name>`. On the hub, it lists the kinds of all hosts, with the host of each. A peer lists its own and links to the hub's page. A details card shows one kind: the server command, the sidecars, the caps, the workspace, the tools and the endpoints. `GET /api/v1/host` gives the kinds in `kindDetails`, as `GET /api/v1/kinds` gives them. An older gateway gives none.

The Hosts page has a table of the remote runners of each host:

| Column | Shows |
|---|---|
| Runner, Gateway, Kinds | The runner's name, the host of its gateway, and its kinds |
| Sessions | The live sessions of the runner's kinds |
| Memory, CPU cores | What the servers of those sessions use now, from the gateway's meter |
| Version | The version that the runner sent when it connected |
| State | Connected, with the time. Refused, with the reason of the last refusal. Or Not connected. |

`GET /api/v1/host` gives the same data in `runners`, so the hub shows the runners of its peers too.
