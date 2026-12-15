# Gateway

This document tells you how to run the gateway and what it does today. The design is in [design.md](design.md), sections 5 and 6.

## 1. Status

Phase 1 is not complete. This table shows each part of phase 1 and its state.

| Part | State |
|---|---|
| MCP transport: Streamable HTTP to the client, stdio to the server | Done |
| One server process for each session, started on the first call that needs it | Done |
| Injected tools `workspace_status` and `workspace_restart` | Done |
| Idle end, client `DELETE`, crash detection, restart | Done |
| Session limit for each project | Done |
| Session clone, branch, WIP commit and push | Not started. The work directory is empty, and the end path deletes it. |
| `workspace_checkout`, `workspace_save`, `samples_list` | Not started |
| Sample store, portal, relay, units, admission by memory, drain | Not started |
| Crash recovery after a gateway restart | Not started |
| Runner with transient systemd units | Not started. The gateway starts each server as its own child process. |

## 2. Run it

```bash
switchboard gateway -config /etc/switchboard/gateway.json
```

The gateway writes JSON log lines to standard error. SIGTERM or SIGINT ends every session, then the process.

At start, the gateway runs each project's server once. It reads the server's capabilities and tools, then stops it. This is the probe. When a probe fails, the gateway does not start.

## 3. Config file

The config is one JSON file. The NixOS module will write it. An unknown field is an error.

```json
{
  "listen": "127.0.0.1:8411",
  "stateDir": "/var/lib/switchboard",
  "allowedOrigins": ["https://portal.example"],
  "projects": [
    {
      "name": "firmware",
      "command": ["/run/current-system/sw/bin/my-mcp-server", "--stdio"],
      "env": {"PATH": "/run/current-system/sw/bin", "HOME": "/var/lib/switchboard/home"},
      "idleTimeout": "30m",
      "callTimeout": "1h",
      "stopGrace": "10s",
      "maxSessions": 3
    }
  ]
}
```

| Field | Default | Meaning |
|---|---|---|
| `listen` | Required | The address of the MCP listener |
| `stateDir` | Required | An absolute path. It holds the session directories. |
| `allowedOrigins` | None | Browser origins that may call the gateway. A request without an `Origin` header is always allowed. |
| `maxBody` | 4 MiB | The largest request body, in bytes |
| `projects[].name` | Required | 1 to 63 of `a-z`, `0-9` and `-`. The MCP address is `/<name>/mcp`. |
| `projects[].command` | Required | An absolute path, then the arguments |
| `projects[].env` | None | The whole environment of the server. Nothing comes from the gateway's environment. |
| `projects[].idleTimeout` | 30m | A session with no message and no running call ends after this time |
| `projects[].callTimeout` | 1h | A longer call is cancelled |
| `projects[].stopGrace` | 10s | The time for each stop step, see section 5 |
| `projects[].maxSessions` | 3 | More sessions get HTTP 503 |

## 4. What the server sees

Each session's server runs in its own work directory: `<stateDir>/sessions/<id>/work`. The gateway adds these variables to the project's `env`.

| Variable | Value |
|---|---|
| `SWITCHBOARD_SESSION` | The session id |
| `SWITCHBOARD_PROJECT` | The project name |
| `SWITCHBOARD_CLIENT` | The client's name from `clientInfo` |
| `SWITCHBOARD_WORKDIR` | The work directory |

The gateway answers `initialize` itself. On the first call that needs the server, it starts the server. Then it replays the client's `initialize` and sends `notifications/initialized`. The server sees one client, and ids that the gateway chose.

## 5. Behaviour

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
| `DELETE`, idle timeout, shutdown | The end path: stop the server, delete the session directory, remove the session |

To stop a server, the gateway closes its input and waits for `stopGrace`. Then it sends SIGTERM to the process group and waits again. Then it sends SIGKILL.

## 6. Errors

| HTTP status | Cause |
|---|---|
| 400 | No `Mcp-Session-Id`, a body that is not JSON, an unsupported `Mcp-Protocol-Version`, or a bad `initialize` |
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
| -32003 | The server did not start |
| -32004 | The call took longer than `callTimeout` |
| -32005 | The project has `maxSessions` sessions |
