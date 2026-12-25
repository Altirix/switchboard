# Edge

This document tells you how to put MCP servers outside Switchboard behind one address. They then share one log and one set of limits. The projects of Switchboard do not need it: the reverse proxy sends them to the gateway.

## 1. What it does

`switchboard edge` runs behind the reverse proxy that makes the access check ([gateway.md](gateway.md), section 10.4). It joins several MCP servers to one endpoint for each path. Such a path fits a profile of a scope.

| Part | What the edge does |
|---|---|
| Access | Nothing. The reverse proxy asked the hub before the request arrives here. Only the reverse proxy may connect. |
| Tools | It lists the tools of all servers of a path. It hides the denied ones and refuses a call to them. |
| Limits | It limits the requests of each client on each path, and the time of a call |
| Log | It writes one line for each tool call |
| Metrics | It counts the calls, the refusals and the time, for Prometheus |

The edge holds no key, no secret and no state. A restart loses nothing but the counters and the rate limits.

## 2. Run it

```bash
switchboard edge -config /etc/switchboard/edge.json
```

With `-check`, the edge checks the config and exits, as the other roles do ([gateway.md](gateway.md), section 2.1). On NixOS, use the module ([nixos.md](nixos.md), section 8).

```json
{
  "listeners": {
    "mcp": {"address": "systemd"},
    "probe": {"address": "systemd", "client": "probe"}
  },
  "metrics": "127.0.0.1:15020",
  "servers": {
    "time": {"url": "http://192.0.2.20:8090/mcp"},
    "search": {"url": "http://192.0.2.30:8091/mcp", "deny": ["read_url"]}
  },
  "paths": {
    "/research/mcp": {"servers": ["search", "time"], "timeout": "2m", "requestsPerMinute": 120}
  }
}
```

| Field | Default | Meaning |
|---|---|---|
| `listeners.<name>.address` | Required | `systemd`, or a loopback address and a port. With `systemd`, a socket unit with `FileDescriptorName=<name>` opens the socket. |
| `listeners.<name>.client` | None | The name of each caller of this listener. Without it, the header `X-MCP-Client` names the caller, and a request without the header gets 403. |
| `metrics` | None | The loopback address and port of `GET /metrics` |
| `servers.<name>.url` | Required | The server's MCP endpoint, with Streamable HTTP. The name has a to z, 0 to 9 and `-`. |
| `servers.<name>.deny` | None | Tools that no client sees or calls |
| `paths.<path>.servers` | Required | The servers of the path, in the order of the tools |
| `paths.<path>.timeout` | 2m | The most time that a tool call may take |
| `paths.<path>.requestsPerMinute` | 0 | The requests of each client in a minute. 0 means no limit. |
| `allowedOrigins` | None | The browser origins that may call the edge. A request without an `Origin` header is allowed. |
| `callLog` | `full` | What the log holds of each call: `full`, `no-arguments` or `off`. See section 6. |

Each process that can connect to a listener can name any client. So use a unix socket that only the reverse proxy can open. A loopback port is for tests: each user of the host can connect to it.

## 3. The reverse proxy

The proxy sets the client's name from the answer of the check. This example goes with the one in [gateway.md](gateway.md), section 10.4. It is the location of a path that the edge serves:

```text
location = /research/mcp {
    # The check, as in the location of the projects.
    proxy_set_header X-Switchboard-Scope $sb_scope;
    proxy_set_header X-Switchboard-User $sb_user;
    proxy_set_header X-MCP-Client $mcp_client;
    proxy_set_header Authorization "";
    proxy_read_timeout 1h;
    proxy_pass http://unix:/run/switchboard-edge/mcp.sock;
}
```

`$mcp_client` is a name that you make from the scope and the user, such as with a `map`. The edge writes the scope and the user to its log only.

## 4. What a client sees

| Request | Answer |
|---|---|
| `initialize` of version 2025-11-25 or 2025-06-18 | The edge answers itself. It gives no session id. `instructions` has the text of each server of the path. |
| `server/discover` of version 2026-07-28 | The same facts, with no handshake |
| `tools/list` | The tools of all servers of the path. With more than one server, the name of a tool is `<server>_<tool>`. |
| `tools/call` | The answer of the server, unchanged. For version 2026-07-28, the edge adds the fields that this version needs. |
| `ping` | An empty result, in the 2025 versions |
| A notification | HTTP 202. It has no effect. |
| Another method | "Method not found". The edge serves tools only: no prompts, no resources and no messages of a server to the client. |
| A batch | HTTP 400 |
| `GET` and `DELETE` | HTTP 405 |

A denied tool and an unknown one get the same error. A client over its limit gets the JSON-RPC error -32000, which says when to try again.

When a client closes its connection during a call, the edge stops the call and tells the server. A notification `notifications/cancelled` does not stop a call. The progress messages of a server do not reach the client.

## 5. The servers

The edge opens one session with each server, and all clients share it. Do not put a server here that keeps something for one client in its session. Give such a server a kind in the gateway: each session then has its own process.

| Case | Result |
|---|---|
| The first request for a server | The edge opens the session. It waits at most 15 seconds. |
| The server restarted | It answers 404 or 400 to the old session. The edge opens a new one and sends the request once more. |
| The server is down | `tools/list` and `initialize` leave it out, and the log names it. A call to it gets an error. When no server of the path answers, `tools/list` gives an error. |
| The answer is larger than 64 MiB | The call gets an error |

No header of the client reaches a server. The edge follows no redirect of a server, and uses no proxy from its environment.

## 6. The call log

Each `tools/call` writes one line with the message `tool call`, also when the edge refuses it:

| Field | Meaning |
|---|---|
| `client`, `scope`, `user` | The caller, as the reverse proxy names it |
| `path`, `server`, `tool` | What the caller called. `tool` is the name that the server knows. |
| `result` | `ok`, `error` (the tool says so), `failed` (a protocol error or no answer), `refused` or `cancelled` |
| `detail` | The reason of `failed` |
| `seconds`, `size` | The time of the call, and the bytes of the result |
| `arguments`, `argumentsSize` | The first 6 KiB of the arguments, and their full size |
| `output` | The first 16 KiB of the result |

The limits keep a line below the 48 KiB of a line in the journal. With `no-arguments`, a line has no `arguments`, `argumentsSize` and `output`. Results can hold private data, so think about who reads the log.

The gateway has a call log too ([gateway.md](gateway.md), section 12.4). Its lines have a project and a session, and no output.

## 7. Metrics

| Metric | Labels |
|---|---|
| `switchboard_edge_calls_total` | `path`, `server`, `tool`, `client`, `result` |
| `switchboard_edge_call_seconds` (histogram) | `path` |
| `switchboard_edge_refusals_total` | `path`, `client`, `reason`: `rate-limit` or `tool` |
| `switchboard_edge_server_up` | `server`. 1 when the server answered the last time. |

A tool that its server does not list counts as `_OTHER`. So a client cannot make a new time series with each name.

The edge does not ask a server on its own. For an alert, let a probe call `tools/list` on a listener with its own `client`.
