# switchboard

An MCP gateway that gives each agent session its own process, workspace and git branch. A web portal manages the
sessions, projects, samples and views.

It is for MCP servers that agents cannot safely share. Examples are a reverse engineering tool with one open project,
or a CAD tool with one open board. With Switchboard, many agents work on one project at once. Each has its own branch
and claims the parts it changes.

Status: early. The checks and CI are in place. The first code is the push gate rules (`internal/gate`).

## Documents

| Document | Question it answers |
|---|---|
| [Design](docs/design.md) | How is the gateway built? What are its capabilities, git design, claims and security? |
| [Portal](docs/portal.md) | What does each portal screen show, and how does the owner use it? |
| [Design map](design/README.md) | Which board on the design canvas belongs to which screen, and how is that checked? |
| [Developer guide](docs/developer-guide.md) | How do I build, test and release it? Which checks run, and when? |
| [Contributing](CONTRIBUTING.md) | What does a change need before review? |

## In short

| Part | What it does |
|---|---|
| Transport | One MCP address. A session per client, one server process per session, idle end, caps. |
| Kinds | A server behind the gateway is a kind: a few lines of Nix that name its command and the capabilities it needs. |
| Capabilities | `workspace`, `sidecars`, `relay`, `units`, `shared`, `store`, `cache`, `view`. A kind turns on only what it needs. |
| Projects | Data in the gateway. Added from the portal, no deploy. |
| Git relay | Pushes session branches through a gate. Deploy keys stay on the key-holding host. |
| Portal | Server-rendered web UI behind the edge's single sign-on. |

## Layout

| Path | Content |
|---|---|
| `cmd/switchboard` | The one binary. Later: `gateway`, `runner` and `relay` sub-commands. |
| `internal/` | The product code. Later: capabilities (`internal/cap/<name>`) and adapters with code. |
| `ci/` | The check programs that CI runs |
| `tools/` | The pinned versions of the check tools |
| `nix/` | The Nix package. Later: the NixOS module and its VM tests. |
| `docs/` | Design records and the developer guide |
| `design/` | Design map for the portal |
