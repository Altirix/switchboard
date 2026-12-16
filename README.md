# switchboard

[![CI](https://github.com/Altirix/session-gateway/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Altirix/session-gateway/actions/workflows/ci.yml?query=branch%3Amain)
[![CodeQL](https://github.com/Altirix/session-gateway/actions/workflows/codeql.yml/badge.svg?branch=main)](https://github.com/Altirix/session-gateway/actions/workflows/codeql.yml?query=branch%3Amain)
[![Coverage](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/Altirix/session-gateway/badges/coverage.json)](docs/developer-guide.md#5-coverage)
[![Mutation score](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/Altirix/session-gateway/badges/mutation.json)](docs/developer-guide.md#6-deep-checks)
[![Lighthouse performance](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/Altirix/session-gateway/badges/lighthouse-performance.json)](docs/developer-guide.md#11-browser-checks)
[![Lighthouse accessibility](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/Altirix/session-gateway/badges/lighthouse-accessibility.json)](docs/developer-guide.md#11-browser-checks)
[![Release](https://img.shields.io/github/v/release/Altirix/session-gateway?include_prereleases&sort=semver)](https://github.com/Altirix/session-gateway/releases)
[![Go](https://img.shields.io/github/go-mod/go-version/Altirix/session-gateway)](go.mod)
[![NixOS module](https://img.shields.io/badge/NixOS-module-5277C3?logo=nixos&logoColor=white)](docs/nixos.md)
[![License](https://img.shields.io/badge/license-PolyForm%20Noncommercial%201.0.0-blue)](LICENSE)

An MCP gateway that gives each agent session its own process, workspace and git branch. A web portal manages the
sessions, projects, samples and views.

It is for MCP servers that agents cannot safely share. Examples are a reverse engineering tool with one open project,
or a CAD tool with one open board. With Switchboard, many agents work on one project at once. Each has its own branch
and claims the parts it changes.

Status: version 0.1. The gateway runs one server process for each MCP session, each on its own git branch. The relay pushes the branches through the gate. The portal manages projects, sessions, samples, units and the drain before a reset. See [Gateway](docs/gateway.md), [Relay](docs/relay.md) and [NixOS module](docs/nixos.md).

## Documents

| Document | Question it answers |
|---|---|
| [Design](docs/design.md) | How is the gateway built? What are its capabilities, git design, claims and security? |
| [Gateway](docs/gateway.md) | How do I run the gateway today? What does it do, and what is not done yet? |
| [Relay](docs/relay.md) | How do session branches reach the remote? How do I run the relay? |
| [NixOS module](docs/nixos.md) | How do I run the gateway and the relay on NixOS? |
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

## Screenshots

The portal with the demo data of `ci/cmd/portaldemo`. Run `make screenshots` to make them again.

| Overview | Overview, dark |
|---|---|
| ![Overview](docs/screenshots/overview.png) | ![Overview in dark mode](docs/screenshots/overview-dark.png) |
| **Session** | **Project** |
| ![Session details](docs/screenshots/session.png) | ![Project details](docs/screenshots/project.png) |

<img src="docs/screenshots/phone.png" alt="Overview on a phone" width="240" align="right">

More pages are in [docs/screenshots](docs/screenshots): sessions, projects, new project, kinds, samples, units, drain and audit. The picture at the right is the overview on a phone, 360 pixels wide.

<br clear="right">

## Layout

| Path | Content |
|---|---|
| `cmd/switchboard` | The one binary, with the `gateway` and `relay` sub-commands. Later: `runner`. |
| `internal/` | The product code: `gateway`, `child` (the stdio bridge), `jsonrpc`, `gate`, `relay`, `portal`, `store`, `units`, and the capabilities in `cap/`. `testmcp` is a fake server for tests. |
| `ci/` | The check programs that CI runs |
| `tools/` | The pinned versions of the check tools |
| `nix/` | The Nix package, the NixOS module and its VM test |
| `docs/` | Design records and the developer guide |
| `design/` | Design map for the portal |

## Licence

Switchboard uses the [PolyForm Noncommercial License 1.0.0](LICENSE). You can use, change and share it for any noncommercial purpose. Commercial use needs a separate licence from the owner.
