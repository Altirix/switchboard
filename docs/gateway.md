# Gateway

This document tells you how to run the gateway and what it does today. The design is in [design.md](design.md), sections 3, 5 and 6.

## 1. Status

Phase 1 is not complete. This table shows each part of phase 1 and its state.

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
| Units, admission by memory, drain | Not started |
| Crash recovery after a gateway restart | Not started |
| Runner with transient systemd units | Not started. The gateway starts each server as its own child process. |

## 2. Run it

```bash
switchboard gateway -config /etc/switchboard/gateway.json
```

The gateway writes JSON log lines to standard error. SIGTERM or SIGINT ends every session, then the process.

At start, the gateway runs the server of each kind once. It reads the server's capabilities and tools, then stops it. This is the probe. When a probe fails, the gateway does not start.

## 3. Config file

The config is one JSON file. The NixOS module will write it. An unknown field is an error. The config holds kinds. A kind is one type of MCP server and the capabilities that it uses.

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
| `stateDir` | Required | An absolute path. It holds projects, caches and session directories. |
| `allowedOrigins` | None | Browser origins that may call the gateway. A request without an `Origin` header is always allowed. |
| `maxBody` | 4 MiB | The largest request body, in bytes |
| `git` | `git` | The git executable |
| `relay.listen` | None | The address of the relay API. Only the relay's host may reach it. |
| `relay.secretFile` | None | An absolute path. The file holds the relay's shared secret, at least 16 characters. |
| `portal.listen` | None | The address of the portal. Only the edge may reach it. Without `portal`, there is no portal. |
| `portal.trustedProxies` | Required | The addresses or CIDR prefixes of the edge |
| `portal.host` | `local` | The name of this gateway in the portal's paths |
| `portal.mcpBase` | None | The address that agents use for this gateway. The portal shows `<mcpBase>/<project>/mcp`. |
| `portal.signOutURL` | None | The edge's sign-out address |
| `samples.maxFile` | 1 GiB | The largest sample, in bytes |
| `samples.quota` | 50 GiB | The most that the samples of one project can use, in bytes. Each blob counts once. |
| `kinds.<name>` | Required | 1 to 63 of `a-z`, `0-9` and `-` |
| `capabilities` | None | The capabilities of the kind. See section 4. |
| `workspace` | `scratch` | `scratch` or `git`. It needs the `workspace` capability. |
| `projects` | `false` | When true, projects of this kind are data. See section 5. When false, the kind is one project, at `/<kind>/mcp`. |
| `server.command` | Required | An absolute path, then the arguments |
| `server.env` | None | The whole environment of the server. Nothing comes from the gateway's environment. |
| `idleTimeout` | 30m | A session with no message and no running call ends after this time |
| `callTimeout` | 1h | A longer call is cancelled |
| `stopGrace` | 10s | The time for each stop step, see section 7 |
| `maxSessions` | 3 | More sessions get HTTP 503. A project can set a lower limit. |

The command, its arguments and the `env` values can hold these templates:

| Template | Value |
|---|---|
| `{session}` | The session id |
| `{project}` | The project name |
| `{workspace}` | The work directory |
| `{home}` | The session's home directory |

## 4. Capabilities

This table shows the capabilities that this version knows. A kind that names an unknown capability is an error.

| Capability | Needs | State |
|---|---|---|
| `workspace` | Nothing | Done |
| `relay` | `workspace` with `git` | Done. It needs the relay listener. |
| `units` | `workspace` with `git` | Not started |
| `store` | Nothing | Done. See section 9. |

A `git` workspace needs `projects`, because a repository belongs to a project.

The gateway runs the hooks of a kind's capabilities in a fixed order: `workspace`, `store`, `units`, `relay`. The order in the config does not change it.

## 5. Projects

A project is user data, not setup. The gateway keeps projects in `<stateDir>/projects.json`. The portal will add and remove them. A new project is live at once.

| Field | Default | Meaning |
|---|---|---|
| `name` | Required | 1 to 63 of `a-z`, `0-9` and `-`. The MCP address is `/<name>/mcp`. |
| `kind` | Required | A kind with `projects` set to true |
| `repo` | None | The remote repository |
| `baseBranch` | `main` | New branches start from this branch |
| `protected` | None | More branches that no session can write. The base branch is always protected. |
| `maxSessions` | The kind's limit | It can lower the kind's limit, but not raise it |

A project cannot use the name of another project or of a kind. You cannot remove a project while it has sessions.

## 6. Workspaces

Each session has a directory: `<stateDir>/projects/<project>/sessions/<id>`. It holds `work` and `home`. The server runs in `work`.

The gateway adds these variables to the kind's `env`:

| Variable | Value |
|---|---|
| `SWITCHBOARD_SESSION` | The session id |
| `SWITCHBOARD_PROJECT` | The project name |
| `SWITCHBOARD_CLIENT` | The client's name from `clientInfo` |
| `SWITCHBOARD_WORKDIR` | The work directory |
| `SWITCHBOARD_HOME` | The home directory |
| `SWITCHBOARD_SAMPLES` | The project's samples folder. Its files are read-only. |

### 6.1 Scratch

The work directory is empty at the start. The end path deletes it.

### 6.2 Git

Each project has a bare cache at `<stateDir>/projects/<project>/cache.git`. The gateway does not run `gc` in the cache. A session's `work` is a clone of the cache. It reads the cache's objects, so it is fast and small. The clone has no remote.

Without the `relay` capability, the gateway fetches the project's `repo` into the cache before each clone. It does not force a branch and does not delete one. It never pushes.

With the `relay` capability, the gateway asks the relay to sync the cache before each clone. It waits up to 20 seconds. Then it uses the cache as it is.

A session works on one branch. It chooses the branch before its server starts:

1. The `?branch=` parameter in the MCP address, at `initialize`.
2. The `workspace_checkout` tool, before any other tool of the server.
3. Otherwise, a new branch `agent/<client>-<id>`, from the base branch.

| Rule | Result |
|---|---|
| A branch that does not start with `agent/` | Refused. Use `readonly` to read it. |
| A protected branch | Refused. Use `readonly` to read it. |
| A branch that another live session writes | The session gets a new branch, `<branch>+<id>`, from the last save of the other session |
| `workspace_checkout` after the server started | Refused. Start a new session. |

`workspace_save` commits every change and moves the branch in the cache. The move must be a fast-forward. Each commit has the trailers `Switchboard-Session` and `Switchboard-Client`. A save makes a `branch_updated` event.

The end path makes a commit `WIP: session <id> (<reason>)` when files changed, then saves it. With the `relay` capability, it then waits up to 5 minutes for the relay to push the last commit. When a step fails, the session is parked. A parked session keeps its directory, so no work is lost.

`workspace_status` shows the relay's last report on the branch: `pushed`, `refused` with the reason, or `waiting for the relay`.

## 7. Behaviour

| Event | Result |
|---|---|
| `initialize` | A new session. No server process yet. |
| `tools/list` before the first call | The tools from the probe, and the injected tools |
| `tools/list` after the first call | The server's first page, and the injected tools. Later pages pass through. |
| `ping` | The gateway answers |
| Client `notifications/cancelled` | The gateway cancels the call in the server and answers the waiting request with an error |
| The client closes a POST | The gateway cancels the call in the server |
| A notification or request from the server | It goes to the session's GET stream. A request with no stream gets an error at once. |
| The server exits | The session is broken. Calls get error -32002. `workspace_restart` starts a new server. |
| `DELETE`, idle timeout, shutdown | The end path: stop the server, run the end steps, delete the session directory, remove the session |

To stop a server, the gateway closes its input and waits for `stopGrace`. Then it sends SIGTERM to the process group and waits again. Then it sends SIGKILL.

## 8. Errors

| HTTP status | Cause |
|---|---|
| 400 | No `Mcp-Session-Id`, a body that is not JSON, an unsupported `Mcp-Protocol-Version`, a bad `initialize`, or a bad `?branch=` |
| 403 | An `Origin` that is not in `allowedOrigins` |
| 404 | An unknown project or session. Send `initialize` again. |
| 406 | A GET without `text/event-stream` in `Accept` |
| 409 | A second GET stream for one session |
| 413 | A body over `maxBody` |
| 415 | A POST that is not `application/json` |
| 503 | The project has `maxSessions` sessions |

| JSON-RPC code | Cause |
|---|---|
| -32001 | The session is ending |
| -32002 | The server process stopped. Call `workspace_restart`. |
| -32003 | The server did not start, or its workspace could not be made |
| -32004 | The call took longer than `callTimeout` |
| -32005 | The project has `maxSessions` sessions |

## 9. Samples

The owner adds samples to a project in the portal. Agents cannot add or delete samples. The `store` capability gives a kind's sessions the `samples_list` tool and the read-only folder `SWITCHBOARD_SAMPLES`.

| Path | Holds |
|---|---|
| `<stateDir>/store/sha256/<aa>/<sha256>` | Each blob one time, read-only. Sessions do not see this folder. |
| `<stateDir>/projects/<p>/samples/<name>` | A hardlink to the blob. This is the project's view. |
| `<stateDir>/projects/<p>/samples.json` | The name, sha256, size, tags, notes and uploader of each sample |
| `<stateDir>/trash/` | A blob that no project uses. The owner empties this folder. |

The store and the projects must be on one filesystem, because the views are hardlinks.

| Rule | Detail |
|---|---|
| Names | 1 to 200 characters. No `/`, `\`, or control characters. A name does not start with a dot. |
| Same name, same content | The upload changes nothing |
| Same name, other content | Refused. Delete the old sample first. |
| Same content, other name | One blob. It does not use more quota. |
| Tags | 1 to 40 of `a-z`, `0-9`, `-` and `_` |
| Notes | At most 4000 characters |

When a kind has the `store` and `relay` capabilities, the relay gets the sha256 of each sample in the policy. The gate then refuses a push that holds a file with the same content as a sample.

## 10. Portal

The portal is the owner's web page. [portal.md](portal.md) gives its design. The gateway serves it on `portal.listen`. Put an edge with single sign-on in front of it.

| Rule | Detail |
|---|---|
| The edge | The portal answers only requests from `portal.trustedProxies`. Other requests get HTTP 403. |
| The user | The edge sends the signed-in user in `X-Forwarded-User`. A request without it gets HTTP 401. |
| Changes from the API | A change needs the `X-Portal-Request: 1` header. Its `Origin` or `Referer` must name the portal's host. |
| Changes from a page | A form sends a token for the user. Its `Origin` or `Referer` must name the portal's host. |
| Audit | Each change goes to `<stateDir>/audit/audit.jsonl`, one JSON object on each line |

| Path | Gives |
|---|---|
| `/` | The overview, and what needs you |
| `/<host>/sessions` and `/<host>/sessions/<id>` | Sessions. You can end, restart or discard a session. |
| `/<host>/projects` and `/<host>/projects/new` | Projects. You can add and remove a project. |
| `/<host>/kinds` | Kinds, read-only |
| `/<host>/samples` | Samples, when a kind has the `store` capability |
| `/<host>/audit` | The audit log |
| `/api/v1/...` | The same data as JSON. `/api/v1/events` is a stream of server-sent events. |

These screens of portal.md are not in this version: hosts, endpoints, views, units, changes, branches, evidence and resources. The deploy key panel and the access check are also not in this version.
