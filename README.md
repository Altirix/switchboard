# session-gateway

An MCP gateway that gives each agent session its own process, workspace and git branch, with a web portal to manage
sessions, projects, samples and views.

It is for MCP servers that are not safe to share between agents, such as a reverse engineering tool with one open
project or a CAD tool with one open board. Many agents can then work on one project at once, each on its own branch,
with claims on the parts they change.

Status: design. There is no code yet.

## Documents

| Document | Question it answers |
|---|---|
| [Design](docs/design.md) | How is the gateway built? What are its capabilities, git design, claims and security? |
| [Portal](docs/portal.md) | What does each portal screen show, and how does the owner use it? |
| [Design map](design/README.md) | Which board on the design canvas belongs to which screen, and how is that checked? |

## In short

| Part | What it does |
|---|---|
| Transport | One MCP address. A session per client, one server process per session, idle end, caps. |
| Kinds | A server behind the gateway is a kind: a few lines of Nix that name its command and the capabilities it needs. |
| Capabilities | `workspace`, `sidecars`, `relay`, `units`, `shared`, `store`, `cache`, `view`. A kind turns on only what it needs. |
| Projects | Data in the gateway. Added from the portal, no deploy. |
| Git relay | Pushes session branches through a gate. Deploy keys stay on the key-holding host. |
| Portal | Server-rendered web UI behind the edge's single sign-on. |

## Layout (planned)

| Path | Content |
|---|---|
| `cmd/session-gateway` | The one binary: `gateway`, `runner` and `relay` sub-commands |
| `internal/` | Core, capabilities (`internal/cap/<name>`), adapters with code |
| `nix/` | Package, NixOS module, checks |
| `docs/` | Design records |
| `design/` | Design map for the portal |
