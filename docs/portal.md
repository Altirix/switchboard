# Switchboard portal: page design

This document designs the manager page of Switchboard (the portal). It follows the design record
[design.md](design.md): section 12 gives the portal's functions and API, section 3 the capabilities.
This document says what each screen shows, how the owner uses it, and how we check that the build matches.

The format follows Balance's design docs: decisions, features with acceptance criteria, personas, a screen map,
flows, wireframes with numbered elements, UX rules, and a design map that e2e tests check.

IDs: decisions PD01 to PD25, features PF01 to PF16, open questions PO1 to PO12.

## 1. Glossary

| Term | Meaning |
|---|---|
| Owner | The one person who runs the lab. The only user of the portal. Signs in through the edge's SSO. |
| Host | One machine (a VM) that runs one gateway and its runner, for example `rea`, `kicad` or `tools`. |
| Hub | The gateway that serves the portal for all hosts. It reads the other gateways (its peers) over their API (design.md 12.7). |
| Kind | A server type behind the gateway, declared in Nix: its command and capabilities (design.md 14c). |
| Project | One repo and its settings in one gateway, of one kind. Added and archived only in the portal (design.md 14b). |
| Session | One MCP client's process, workspace and branch. |
| State | A session's state: `starting`, `active`, `idle`, `ending`, `parked`. |
| Unit | A claimable part of a project: a board, a sheet, a sample, a region. |
| Claim | A session's lease on a unit. |
| Lead | A session that may plan units and resolve conflicts. Set only in the portal. |
| Change request | A request to change shared state that another unit owns (KiCad interfaces, REA regions). |
| Endpoint | Any MCP endpoint at the edge, whether the gateway runs it or not. |
| View | A live display (`vnc`) or images per commit (`render`). |
| Drain | Stop new sessions on a host and end live ones with a WIP push, before a reset. |
| Scope | A set of projects and profiles that one key opens (design.md 12.3). The hub keeps scopes. |
| Profile | A privileged server outside Switchboard, from Nix, that a scope may open. |

## 2. Decisions

| ID | Decision | Why |
|---|---|---|
| PD01 | Desktop first, usable on a phone. Tables become cards below 720 px. | The owner manages sessions at a desk. A browser challenge can come while away from it. |
| PD02 | Server-rendered HTML (Go `html/template`). Small plain JavaScript for live updates, dialogs and filters. No framework, no build step. | One Go binary. Works without JavaScript, only less live. |
| PD03 | Live updates by server-sent events (`GET /api/v1/events`). A changed row updates in place. No page reload. | The tables change every few seconds. |
| PD04 | Lab pages (Overview, Hosts, Endpoints, and Sessions for all hosts) show every host. Other pages show one host. A host switcher in the nav rail has each host. The path carries the host: `/rea/...`, `/kicad/...`. | Each host is its own gateway, but the owner asks "what needs me" once, not per host. Links stay stable. |
| PD05 | Every page is also a JSON resource under `/api/v1/`. The UI uses only that API. | Scripts and agents of the owner can do what the UI does. |
| PD06 | Destructive actions need a confirm dialog that names the target. Drain and delete need the name typed. | Most actions lose work or samples. |
| PD07 | The safe action is the default and the first button: "End with WIP push", never "End without push". | Avoid lost work by a wrong click. |
| PD08 | State is never shown by colour alone. Each state has a word and an icon. | Accessibility and grey-scale screens. |
| PD09 | Light and dark themes from colour tokens. Follows the system setting. Text contrast at least 4.5:1 in both. | Same rule as Balance's `style:check`. |
| PD10 | The portal measures nothing itself. Endpoint health comes from the metrics store. History lives in the dashboards. | One source of truth (design.md 12.5). |
| PD11 | No control of servers the gateway does not run. | No keys or remote shell from the portal (12.5). |
| PD12 | Tool arguments are not shown by default. A "Show arguments" toggle per session, logged in the audit. | Arguments can hold sample data and large text. |
| PD13 | Times are relative in tables ("4 min ago") with the absolute time on hover and in details. 24-hour clock, local time zone. | Quick to scan, exact when needed. |
| PD14 | Every list has filters in the URL query (`?project=&state=`). | Links to a filtered view can be shared and bookmarked. |
| PD15 | Keyboard: every action has a focusable button. `/` focuses the filter. `g s`, `g u`, `g e` go to Sessions, Units, Endpoints. | Fast for the owner. |
| PD17 | Card titles sit above their cards, as headings in sentence case. The card holds only content. | Owner feedback on the first boards. |
| PD18 | Notes, legends and explanations sit outside the boards, as canvas notes. A board shows only what the page shows. | Owner feedback. Boards stay true pictures of the page. |
| PD19 | No sign-in, password or token screens. The edge's SSO signs the owner in. The owner menu shows the SSO name and a "Sign out" link to the edge's sign-out address. | The portal is only reachable behind SSO (design.md 12.3). |
| PD20 | Setup is Nix, user data is the portal's (design.md 14a). Projects belong to the gateway alone, never to Nix. Hosts added on the Hosts page are user data too. So are the limits of a kind's units below the cap of Nix. The tokens of those hosts are not user data: each one is a file in the hub's token folder, and the page names the file. Kinds, the hosts of `portal.peers` and other settings belong to Nix. They show read-only, tagged "Managed by Nix", with the option path. | One source of truth per setting. The portal never writes Nix. A token stays with the secrets tool, not in the portal's data. |
| PD21 | One portal for all hosts, served by the hub. A host that does not answer keeps its last known values, in muted text with "last known" and an "Unreachable" badge. Its actions are off, with the reason on hover. | A down host must not hide what was on it, and must not look live. |
| PD22 | One accent colour (slate) marks what the owner can act on and where they are: links, primary buttons, the current nav item, focus, and meters. Status colours (ok, warn, danger, conflict) mark state only, in badges and status text, never on links or buttons, except the destructive button of a confirm dialog and the button of a danger zone. The accent is close to the text colour. So a link in the content also has a thin line under it. | Owner feedback: the first boards used colour without a rule. The owner chose slate on 2026-12-22. |
| PD23 | Large content has limits, and the page says so: diffs, file lists and tables page or fold past a limit (section 10, "Size limits"). The page shows the totals first and offers the full data as a download or a link. | A change request of 300 files must not freeze the page or hide what is in it. |
| PD24 | Pages are built from a small set of shared parts (nav rail, page head, table, figures, feed, banner, empty state, key and value list, diff, buttons) fed by data. A page adds its own layout only where no part fits: the browser view, the render view and the Resources chart. | The same parts give the same behaviour everywhere, and the Go templates map one to one. |
| PD25 | Each page state (normal, empty, many rows, error, host down, dark, phone) is a state of one board, not a copy. | A fix to a page fixes all its states. |
| PD26 | Text is never squeezed into a thin column, at desktop or phone size. A short value wraps to two lines at most. Longer text keeps three words a line or more. A time, a state and a value with its unit stay on one line. No page scrolls sideways. The e2e check `layout.spec.ts` checks each page. | A squeezed cell is hard to read and looks broken. |
| PD27 | Four parts are "equipment": the nav rail, the board of the Overview, the panel of a new key and the frame of a display. They are dark in both themes. All other content is on a light or dark page that follows the system setting. | The frame stays the same, and what you read stands out from it. |
| PD28 | A Material look. Corners are 4 px. Surfaces lift by a shadow, not by an outline. A field is a filled box on a line. A choice of one from a few is a row of tabs. Only the marks that stand for sockets are round. | The owner asked for squarer cards and selectors. |
| PD29 | A page does not explain itself. It has no text on what the page, a part or a term is: that is in these docs. A text stays when it states a changing fact, a loss, what a field takes, or the next step. | The owner knows the system. Text that never changes hides what does. |
| PD16 | Boards first: no screen is built until its board is drawn and the owner agrees (as in Balance's UI rules). | No guessing of layout. |

## 3. Features

| ID | Feature | Capability | Priority |
|---|---|---|---|
| PF01 | Overview: what needs the owner now | `transport` | Must |
| PF02 | Sessions: list, filter, end, restart, make lead | `transport` | Must |
| PF03 | Session details: tool calls, commits, notices, view | `transport` | Must |
| PF04 | Projects: caps, health, start, stop, drain | `transport` | Must |
| PF05 | Endpoints: all MCP endpoints, read-only | none (metrics) | Must |
| PF06 | Views: browser displays, KiCad renders | `view` | Must |
| PF07 | Units and claims | `units` | Should |
| PF08 | Changes and conflicts | `shared` | Should |
| PF09 | Branches | `relay` | Should |
| PF10 | Samples and evidence | `store`, `cache` | Must for REA |
| PF11 | Resources | `transport` | Should |
| PF12 | Audit | `transport` | Must |
| PF13 | New project and archive (design.md 14b) | `transport`, `relay` | Must |
| PF14 | Kinds: what can run behind the gateway, and where. The limits of its units below the cap of Nix. | `transport` | Should |
| PF15 | Hosts: every gateway, its state, version and load. Add, change and remove hosts. The remote runners of each gateway, with their state, version and load. | none (hub) | Must |
| PF16 | Scopes: a key for a set of projects and profiles. Add, change, new key and remove. | none (hub) | Must |

A page shows only when a project on the host has its capability (design.md section 3, rule 5).

### Acceptance criteria

| ID | Criteria |
|---|---|
| PF01 | The overview lists every item that waits for the owner: parked sessions, open change requests, conflicts, endpoints down, sessions near a cap, a browser that shows a challenge (PO3). Each item links to where it is fixed. With nothing waiting it says "Nothing needs you." |
| PF02 | A new session shows in the table within 2 s without a reload. "End with WIP push" ends it and the table shows `ending`, then the row leaves, and the branch shows the WIP commit. |
| PF03 | The last 50 tool calls show with name, time, duration and result size. Arguments are hidden until "Show arguments". |
| PF04 | Drain needs the host or project name typed. After drain no new session starts on that host or project, and every live session ends with a push or shows as parked. |
| PF05 | An endpoint whose probe fails shows "Down" with the time since. The list comes from the metrics, so a new endpoint shows without a portal change. |
| PF06 | The browser view loads in the page and takes keyboard and mouse. On a phone it scales to the width. A KiCad session shows its board render at the last commit. |
| PF07 | Breaking a claim first pushes the holder's work (WIP) and then frees the unit. The holder's next call gets a notice. |
| PF08 | Resolving a change request updates the interface file on its owner's branch and marks dependents stale. A change request over the inline limit (300 files or 20,000 changed lines) shows its totals, a paged file list and download and compare links, and Accept stays off until "I reviewed all N files" is checked. |
| PF09 | Each `agent/*` branch shows ahead and behind counts and a compare link, or the PR state if one exists. |
| PF10 | Upload of a 1 GiB sample works through the edge. The sample shows its sha256. Delete needs the name typed and moves to trash. |
| PF11 | Memory and CPU per project and for the slice, with 24 h of history. |
| PF13 | "New project" with a kind, name and repo URL shows a public deploy key. After the key is added on GitHub, "Check access" passes and an agent can connect to `/<host>/<project>/mcp` with no deploy. "Export" downloads every project as JSON, and "Import" of that file on an empty gateway recreates them. |
| PF14 | Every kind declared in Nix shows with its capabilities, caps, address and live session count. A kind added in Nix shows after the deploy with no portal change. With the runner, each kind has a form for the memory and tasks of its units. They stay at or below the cap of Nix. The next unit of the kind gets them. The page has no other edit actions. |
| PF15 | Every host shows with its address, kinds, sessions, memory, CPU, gateway version, last contact and state. A host that stops answering shows "Unreachable" within 30 s, and its rows elsewhere show last known values. A peer with an older gateway shows "Older gateway", and pages it cannot serve are hidden for it. A host added on the page is read at once, with no restart. A removed host leaves every page. A host of `portal.peers` shows "Managed by Nix" and has no forms. A host added on the page names a token file in the hub's token folder. A missing or bad token file shows "Token file" with the reason, and the hub does not call that host. No page, API, log or audit entry shows a token. |
| PF16 | A new project shows the key of its own scope once. A scope with a web profile and a project that pushes or holds data is refused, with the reason. A new key stops the old one at once on the hub. A scope that a config change breaks shows "Profiles closed" here and on the overview. No page, API, log or audit entry shows a key. |
| PF12 | Every owner action shows in the audit with who, what, target and result. Filter by project, actor and action. |

## 4. Personas and situations

| Situation | Device | Main needs | Pages |
|---|---|---|---|
| Planning a KiCad job | Desktop | Split the project into board units, start agents, see who holds what | Units, Sessions, Branches |
| Watching an REA run | Desktop | See progress, conflicts, resource use, end stuck sessions | Overview, Sessions, Changes, Resources |
| A browser challenge | Phone or desktop | Open the right browser view fast, find the agent's window, solve it | Overview, Views |
| Before a VM reset | Desktop | Drain, check that all work is pushed | Hosts, Projects, Branches |
| A host goes quiet | Phone or desktop | See which host, since when, what was on it | Overview, Hosts |
| A huge change request | Desktop | See its size and risk first, review it in pages or on GitHub | Changes |
| Something is down | Phone or desktop | See which endpoint, since when, and go to its dashboard | Overview, Endpoints |
| New samples | Desktop | Upload, tag, start the cache build | Samples |

## 5. Screen map

```mermaid
flowchart TD
  O["Overview"] --> H["Hosts"]
  O --> S["Sessions"]
  O --> E["Endpoints"]
  O --> C["Changes"]
  O --> V["Views"]
  S --> SD["Session details"]
  SD --> V
  SD --> B["Branches"]
  SD --> U["Units"]
  P["Projects"] --> S
  P --> U
  P --> DR["Drain dialog"]
  P --> NP["New project"]
  P --> K["Kinds"]
  U --> C
  E -->|"dashboard link"| D(["Monitoring dashboard"])
  E --> V
  SM["Samples"] --> SMD["Sample details"]
  SMD --> EV["Evidence"]
  R["Resources"]
  A["Audit"]
```

### Layout

| Part | Desktop (at least 720 px) | Phone |
|---|---|---|
| Nav rail | A dark column at the left. The product name is at the top. The lab pages come next: Overview, Hosts, Scopes, Endpoints. Under the host switcher are the host pages, in three groups. The first has Sessions, Projects, Units, Changes and Branches. The second has Evidence, Samples and Views. The third has Kinds, Resources and Audit. The live indicator and the owner menu are at the foot | A bar at the top: menu button, product name, live indicator, owner menu. The menu button opens the pages and the host switcher. |
| Content | Tables with a filter bar. The page of one thing has a second column, 320 px wide, with its facts and its recent events | The same tables as cards. The facts go under the content |
| Dialogs | Centred, 480 px | Full screen sheet |

### Routes

Lab pages have no host in the path. Host pages start with the host: `/<host>`. The API path is the same under
`/api/v1/`. The hub answers host paths of its peers by calling the peer's API (design.md 12.7).

| Route | Screen |
|---|---|
| `/` | Overview (all hosts) |
| `/hosts` | Hosts, with the forms to add, change and remove a host |
| `/scopes` | Scopes, with the form to add a scope. Only on the hub. |
| `/scopes/<name>` | Scope details, with its key, its form, its sign-in users, "New key" and "Remove" |
| `/sessions` | Sessions on all hosts |
| `/<host>/sessions` | Sessions on one host |
| `/<host>/sessions/<id>` | Session details |
| `/<host>/projects` | Projects |
| `/<host>/projects/<p>` | Project details (caps, capabilities, health) |
| `/<host>/projects/new` | New project |
| `/<host>/kinds` | Kinds |
| `/<host>/units?project=<p>` | Units |
| `/<host>/changes` | Changes and conflicts |
| `/<host>/branches?project=<p>` | Branches |
| `/<host>/samples?project=<p>` | Samples |
| `/<host>/samples/<sha256>` | Sample details |
| `/<host>/evidence?project=<p>&sample=<sha256>` | Evidence |
| `/<host>/views`, `/<host>/views/<name>` and `/<host>/views/<name>/<session>` | Views |
| `/endpoints` | Endpoints (all hosts) |
| `/<host>/resources` | Resources |
| `/<host>/audit` | Audit |

## 6. Screens

The wireframes are first sketches. The boards (section 8) win where they differ. Pictures of the pages as they are now are in [screenshots](screenshots). `make screenshots` makes them again from the demo data.

### a. Overview (PF01)

```
┌ Switchboard ─────────────────── [All hosts ▾]  ● live ─── owner ▾ ┐
│ Overview  │  Needs you                                    (3)   │
│ Sessions  │  ① ⚠ sm2262: session parked, push failed   [Open]   │
│ Projects  │  ② ⇄ ig5236: 2 conflicts in fw.bin         [Open]   │
│ Units     │  ③ ✖ jlcpcb endpoint down 17 min    [Dashboard ↗]   │
│ Changes   │                                                     │
│ Branches  │  ④ Sessions 5 / 12   Memory 41% ████░░░░  CPU 18%  │
│ Samples   │                                                     │
│ Views     │  ⑤ Projects          Sessions   Units held  Health  │
│ Endpoints │     ig5236           2 / 3      2 of 9      ✔ OK    │
│ Resources │     sm2262           1 / 3      1 of 4      ⚠ relay │
│ Audit     │     mptools          0 / 3      0 of 2      ✔ OK    │
│           │  ⑥ Recent: 18:02 codex claimed boot.bin (ig5236)    │
└───────────┴─────────────────────────────────────────────────────┘
```

| # | Element | Purpose |
|---|---|---|
| 1 to 3 | Needs-you items | One line per waiting item, most urgent first, with the action that fixes it. |
| 4 | Board | One bay per host, with a jack for each session that the host can hold. A jack shows the state of its session and opens it. An empty jack is a free place. A bay shows 24 jacks at most, and says how many more there are. The last bay has a jack for each endpoint, down first. |
| 4a | Facts of a bay | Live sessions against the limit, kinds, memory, gateway version, state. Memory is a share of the gateway's memory budget, or a size without one. A host that does not answer shows "Unreachable" and its jacks are paler, with the last known values (PD21). |
| 5 | Project rows | The projects of all hosts: host, session count against the cap, and the relay state. A row opens the project on its host. |
| 6 | Recent activity | The last 5 audit events. "More" opens Audit. |

Order of the needs-you list: host down, endpoint down, parked session, browser challenge, conflict, change request, near cap.

### b. Sessions (PF02)

```
┌ Sessions ─────────────────────────────────────────────────────────────┐
│ ① [Filter /] Project [all ▾] State [all ▾] Client [all ▾]  5 sessions │
│ ② Project  Client   Branch               Unit      State     Idle Mem │
│   ig5236   cloud    agent/cloud-3f9a     fw.bin    ● active  0:02 1.1G│ ③ [⋯]
│   ig5236   codex    agent/codex-81c2     boot.bin  ● active  4:10 0.9G│   [⋯]
│   sm2262   cloud    agent/rea/ftl-map    sm2262    ◐ idle   24:51 1.0G│   [⋯]
│   mptools  workstn  agent/workstn-77d0   (none)    ⚠ parked  push failed│ [⋯]
└───────────────────────────────────────────────────────────────────────┘
③ [⋯] End with WIP push · Restart · Make lead · Details · End without push…
```

| # | Element | Purpose |
|---|---|---|
| 1 | Filter bar | A tab for all hosts and one for each host, and the State select. "All hosts" opens `/sessions`, and the tab of a host opens `/<host>/sessions`. A project filter from a link shows as a tab that clears it. Values go into the URL (PD14). |
| 2 | Tables | One table for each host with sessions, under its name and count. The columns are state, branch, project, client, unit, idle and memory. Each host's sessions are sorted by state (parked first), then last activity. The unit column names the units that the session holds, or "(none)". The sessions of a peer are as the hub last read them. A peer that does not answer shows them as "last known". The row menu of a peer's session has only Details: its actions are on the peer's own page. Idle counts down to the idle timeout. A lead has a "Lead" tag. A session of a named endpoint shows the endpoint after the project, such as "fw / cli". |
| 3 | Row menu | Actions in safe order (PD07). "End without push" is last, separated, and opens a confirm dialog. |

States and their marks:

| State | Mark | Meaning |
|---|---|---|
| `starting` | ○ Starting | Process and workspace are being made. |
| `active` | ● Active | A call in the last 60 s. |
| `idle` | ◐ Idle | No call for 60 s. Shows time left before idle end. |
| `ending` | ◌ Ending | WIP push and cleanup run. |
| `parked` | ⚠ Parked | The push failed. Work is kept until `parkedRetention` ends, a week by default. Then the gateway deletes it. Needs the owner. |

### c. Session details (PF03)

```
┌ ← Sessions   agent/cloud-3f9a                       ● Active    ┐
│ ① ig5236 · client cloud · unit fw.bin · lead no · started 17:40 │
│   [End with WIP push] [Restart] [Make lead] [⋯]                 │
│ ② Tool calls (last 50)                    [Show arguments]      │
│   18:04:10  decompile_function       2.1 s   48 KB  ok          │
│   18:03:55  set_addresses_names      0.1 s    1 KB  ok          │
│   18:03:40  claim_unit               0.0 s    -     refused     │
│ ③ Commits             ④ Workspace                ⑤ Notices (1)  │
│   a1b2c3 WIP 18:00      3 changed files            Unit fw.bin  │
│   9f8e7d notes 17:52    clone of cache @ 4d5e6f    owner changed│
│ ⑥ View (KiCad: board render at last commit; browser: display)   │
└─────────────────────────────────────────────────────────────────┘
```

| # | Element | Purpose |
|---|---|---|
| 1 | Session head | Project, endpoint, client, unit, role, start. The same actions as the row menu. The endpoint shows only for a session of a named endpoint. |
| 2 | Tool calls | Name, time, duration, result size, result. Arguments only after the "Show arguments" chip (PD12). The gateway keeps the first 2 KiB of the arguments of each call. The API does not give them. The audit logs each request to show them, as `session.arguments`. |
| 3 | Commits | Last 10 commits of the session's clone, newest first, with a compare link when the repository is on GitHub. A session without a git clone shows "No clone to read". |
| 4 | Workspace | Files changed since the last commit, the commit that the clone started from, and the kind. |
| 5 | Notices | Messages queued for the agent's next call (claim broken, stale interface), with a count. The next tool call takes them. |
| 6 | View | The session's view if its project has one. |

### d. Projects (PF04, PF13)

```
  Projects                ① [New project] [Export] [Import…] [Drain host…]
  ┌──────────────────────────────────────────────────────────────────────┐
  │ ② Project   Kind  Added      Sessions  Cache      Relay     Fetched   │
  │   ig5236    rea   12 Nov     2 of 3    ✔ 3 built  ✔ OK      18:03   [⋯]│
  │   sm2262    rea   2 Dec      1 of 3    ✔ 1 built  ✔ OK      18:01   [⋯]│
  │   mptools   rea   9 Dec      1 of 3    ◌ building ⚠ 1 failed 17:55  [⋯]│
  │   old-fw    rea   Archived   -         kept 12 d  -         -         │
  └──────────────────────────────────────────────────────────────────────┘
  ③ [⋯] Start · Stop · Details · Archive…
```

| # | Element | Purpose |
|---|---|---|
| 1 | Page actions | New project (screen m). Export and Import of the project list (JSON). Drain host (dialog, flow 7d). |
| 2 | Project rows | Name, kind, added date or Archived, sessions against cap, cache state, relay state, last fetch from GitHub. Archived rows show days of retention left. A draining project, or one with parked sessions, says so under its sessions. The cache column counts the built samples. It shows building or failed first. The relay column shows Waiting until the relay's first report since the gateway started. |
| 3 | Row menu | Start (allow new sessions), Stop (refuse new sessions, keep live ones), Details, Archive (dialog, name typed). |
| 4 | Drain dialog | Lists the live sessions that will end with a push. Needs the host name typed. Shows progress per session, then "All pushed" or the parked ones. |

Project details (`/<host>/projects/<p>`): kind and its capabilities, repo URL, base branch, caps (editable up to the
kind's limits), the deploy key's fingerprint and "Check access", the MCP address with a copy button,
the address of each endpoint of the kind with a copy button, the samples quota card (use, a meter and the file count), and the last 10 audit events of the project.

The details page has a form to change the repo URL, the base branch, the protected branches and the caps. The
name and the kind cannot change. A new repo or base branch needs a project with no live or parked session. A refused
change shows the page again with the typed values and the reason. "New key" (name typed) asks the relay for a new
deploy key. The relay deletes the old key. The panel then shows the new key and says to replace it on the git host.

### e. Endpoints (PF05)

```
┌ Endpoints (all hosts)                               [Dashboard ↗] ┐
│ ① [Filter /] Profile [all ▾] State [all ▾]                         │
│ ② Target               State   Tools  Probe  Calls/h  Errors  Profile│
│   fetch                ✔ Up    1      0.2s   42       0       web   │
│   playwright-chromium  ✔ Up    22     0.9s   130      3       web  [View]│
│   kicad-palmremote     ✔ Up    48     0.4s   8        0       hw   [Sessions]│
│   jlcpcb               ✖ Down  -      -      0        -       hw   17 min│
│ ③ Read at 18:05:00                                                 │
└────────────────────────────────────────────────────────────────────┘
```

| # | Element | Purpose |
|---|---|---|
| 1 | Filter bar | By profile and state. |
| 2 | Table | Under "Endpoints" with the count and the number down. Down first. The Gateway column names the host that runs the endpoint, or `-`. Each row links to its dashboard, and to its view or sessions where they exist. |
| 3 | Source line | Where and when the data was read. Shows "Metrics store not reachable" in its place when the query fails. |

The page is hidden when `endpoints.metricsUrl` is not set.

### f. Views (PF06)

| # | Element | Purpose |
|---|---|---|
| 1 | View list | "Views on all hosts": one row per view of each host: kind, host, type (`vnc` or `render`), sessions using it, displays and state. A vnc view is live when it has a session. A render view makes its images on demand. A view with a display per session also lists a link to each live session's display. |
| 2 | Display page (`vnc`) | The noVNC view embedded, full width. A side list of the agents' windows by page title, from the sessions' last browser calls (PO3). "Open in new tab" for a full screen. |
| 2a | Kind page with a display per session | A table of the live sessions. Each row has "Open display". |
| 2b | Session display page (`/<host>/views/<kind>/<session>`) | The display of one session, full width, with a link to the session and "Open in new tab". The session's page links here. |
| 3 | Render page (`render`) | Board and sheet images at the last commit. A toggle "Diff to main" overlays changes. A commit picker for history. "Open session" goes to the live session that writes the branch. "Changed since main" lists the files that the commit changed since it left the base branch, up to 50. |

On a phone the display scales to the width. A "Keyboard" button gives the keys to the display, which opens the phone keyboard for the view.

### g. Units (PF07)

```
┌ Units · palmremote                         [Plan units…] [Reserve…] ┐
│ Unit          Kind    Holder              State     Depends on       │
│ board-main    board   cloud (3f9a)        held      iface-conn-j1    │
│ board-remote  board   -                   free      iface-conn-j1    │
│ iface-conn-j1 shared  board-main (owner)  ⚠ stale 1  -               │
│ lib-symbols   shared  lead                held      -                │
└──────────────────────────────────────────────────────────────────────┘
```

| # | Element | Purpose |
|---|---|---|
| 1 | Unit rows | Kind, holder, state (`free`, `held`, `reserved`, `stale`), dependencies. |
| 2 | Row actions | Break claim (WIP push first, PF07), Reserve for a client, Assign. |
| 3 | Plan units | Create or edit units. Writes `.sessions/units.yaml` on a plan branch and links the compare. |

### h. Changes and conflicts (PF08)

| # | Element | Purpose |
|---|---|---|
| 1 | Change requests | From, to (owner unit), file, a diff of the proposed change, age. Accept, Reject with reason. |
| 2 | REA conflicts | Sample, region, both records side by side, which session wrote each. Keep left, keep right, edit. |
| 3 | Stale list | Units stale after an accepted change, until they sync. |

```
  Changes · palmremote                                      2 open
  ┌──────────────────────────────────────────────────────────────────┐
  │ ① iface-conn-j1  from board-remote (codex 81c2)            4 min  │
  │   "Swap pins 3 and 4 so the cable is straight"                     │
  │   ┌ J1.kicad_sym ─────────────────────────────────────────────┐   │
  │   │ - (pin 3 "SDA")            + (pin 3 "SCL")                 │   │
  │   │ - (pin 4 "SCL")            + (pin 4 "SDA")                 │   │
  │   └────────────────────────────────────────────────────────────┘   │
  │   Affects: board-main, board-remote          [Reject…] [Accept]   │
  └──────────────────────────────────────────────────────────────────┘
```

Accept writes the change on the owner unit's branch and marks the units under "Affects" stale. Reject asks for a
reason, which the requester gets as a notice. The safe default is neither: no button is pre-focused.

A large change request (over 300 files or 20,000 changed lines, PD23):

```
  Changes · palmremote
  ① ⚠ Too large to show inline: 312 files, 27,522 changed lines.   [Download patch] [Compare on GitHub]
  ② Files 312 │ Lines +18,420 −9,102 │ Binary 14 │ Generated 22 │ Outside claim 3
  ③ File                         Change        Type       Claim
    boards/remote/remote.kicad_pcb  +3,214 −880  text       ✔ in claim
    lib/J1.kicad_sym                +12 −4       text       ✖ outside claim
    ...                                         Showing 1 to 50 of 312  [Previous] [Next]
  ④ ┌ boards/remote/remote.kicad_pcb  +3,214 −880 ──────── [Show anyway] ┐
    │ Large diff, 3,214 lines. Show anyway or download the patch.        │
    └────────────────────────────────────────────────────────────────────┘
  ⑤ ☐ I reviewed all 312 files                         [Reject…] [Accept]
```

| # | Element | Purpose |
|---|---|---|
| 1 | Size banner | Says why the diff is not inline, with the limit. Download the patch, or compare on GitHub. |
| 2 | Totals | Files, lines added and removed, binary and generated files, files outside the requester's claim (danger). |
| 3 | File list | 50 per page, paths clipped from the left with the full path on hover. Sorted: outside claim first, then by size. |
| 4 | Diff per file | Open for the first 20 files of up to 400 lines each. Larger or later files are folded with a reason. Binary and generated files are always folded. |
| 5 | Review gate | Accept is off until the box is checked. The audit records the check with the counts. |

The push gate still applies: blobs over 1 MiB and known sample hashes are refused on push (design.md 8.3), and the
page lists them.

### i. Branches (PF09)

Table: branch, project, session (if live), last commit and time, ahead and behind `main`, PR state or a compare link.
A branch without a live session and older than the retention (PO4) shows "Old". The portal deletes no branch.

```
  Branches · ig5236                 Filter (All 5) (Live 2) (Parked 1) (Old 1)
  ┌──────────────────────────────────────────────────────────────────┐
  │ Branch               Session      Last commit        ↑ ↓   PR    │
  │ agent/cloud-3f9a     ● 3f9a       a1b2c3 · 2 min     4 0   Compare↗│
  │ agent/codex-81c2     ● 81c2       9f8e7d · 5 min     2 1   #12 open│
  │ agent/workstn-77d0   ⚠ parked     77d0aa · 9 min     1 0   -       │
  │ agent/cloud-0a11     -            c0ffee · 16 d      6 9   Old     │
  └──────────────────────────────────────────────────────────────────┘
```

### j. Samples and evidence (PF10)

```
┌ Samples · ig5236                                   ① [Upload…]     ┐
│ ② Name        sha256       Size    Tags          Cache    Sessions  │
│   fw.bin      3f9a…c21e    4.0 MB  firmware      ✔ built  2         │
│   boot.bin    81c2…09ab    256 KB  bootloader    ◌ building         │
│   dump.bin    77d0…aa10    1.0 GB  no-download   - none   0         │
└─────────────────────────────────────────────────────────────────────┘
```

| # | Element | Purpose |
|---|---|---|
| 1 | Upload | A file picker and drop zone. Shows progress. Hashes on the server, shows sha256 when done. A duplicate hash links to the existing sample. |
| 2 | Table | Name, short hash (full on hover and copy), size, tags, cache state, sessions using it. |
| 3 | Sample details | Tags and notes, cache build, download (hidden with `no-download`), delete (name typed, to trash), evidence link. |
| 4 | Evidence | Per sample: merged view, per-session files, conflicts link, download. "Download JSON" gives the view as the API gives it. The Filter box keeps the records whose address or value holds the text, and the files whose path holds it. Case does not matter. The Kind select keeps the records of one kind. The merged head says how many records show. |

### k. Resources (PF11)

Per project and for the slice: memory and CPU now, against caps, with a 24 h line chart. Eviction events are marked on
the chart. The chart follows the lab's chart rules (one colour per series, a legend, values on hover).

| # | Element | Purpose |
|---|---|---|
| 1 | Slice bar | Memory reserved, used and free in the slice, with the eviction line. The Evictions tile counts the evictions of the last 24 h. It gives the time of the last one. |
| 2 | Project rows | Memory and CPU now, against the project cap, and sessions. |
| 3 | Chart | "Memory used" or "CPU used", one line per project. Eviction and drain events as marks. The range picker (1 h, 6 h, 24 h) is in the chart head. |
| 4 | Link | "Longer history" opens the monitoring dashboard. |

### l. Audit (PF12)

Table: time, actor, project, session, action, target, result. Filters for each column, and "Refused only". The Events head counts the entries that the filters keep. Newest first. "Load more" pages
by 100. Export as JSON lines.

| Column | Example |
|---|---|
| Time | 18:04:10 |
| Actor | owner, or a client name (cloud, codex) |
| Project | ig5236 |
| Session | 3f9a (link) |
| Action | `claim`, `push`, `upload`, `drain`, `project.create` |
| Target | fw.bin |
| Result | ok, refused (reason) |

### m. New project (PF13)

```
  ← Projects   New project
  ┌──────────────────────────────────────────────────────────────┐
  │ ① Kind        (●) rea   ( ) kicad                             │
  │ ② Name        [ firmware-x          ]  lower case, a-z 0-9 -  │
  │ ③ Repository  [ git@github.com:owner/firmware-x.git ]         │
  │   Base branch [ main ]                                        │
  │ ④ Caps        Sessions [3]  Memory per session [1G]           │
  │                                        [Cancel] [Create]      │
  └──────────────────────────────────────────────────────────────┘
  after Create:
  ┌──────────────────────────────────────────────────────────────┐
  │ ⑤ Add this deploy key to the repository, with write access.  │
  │   ssh-ed25519 AAAAC3Nz…Qx firmware-x      [Copy]              │
  │   [Open the repository's deploy keys page ↗]                  │
  │ ⑥ [Check access]   ◌ Waiting for the key                       │
  │ ⑦ MCP address  https://<edge>/rea/firmware-x/mcp  [Copy]       │
  └──────────────────────────────────────────────────────────────┘
```

| # | Element | Purpose |
|---|---|---|
| 1 | Kind | The kinds on all hosts that have `projects = true`. One kind: preselected. |
| 2 | Name | Checked as typed: free, lower case, letters, digits and `-`. It becomes the address path. |
| 3 | Repository | An SSH URL. Checked for form only until "Check access". |
| 4 | Caps | Defaults from the kind. Can be lower than the kind's limits, never higher. Memory per session is off when the host starts sessions without the runner. A hint says the kind's limits. |
| 5 | Deploy key | The public key from the relay, with copy, and a link built from the repo URL. It says "with write access". When the key cannot be read, or the relay does not call, the section stays and says so. |
| 6 | Check access | Runs `git ls-remote` and a dry-run push of a test ref through the relay. States: Waiting, Read only (key added without write), OK, Refused (with the reason). |
| 7 | MCP address | Shown when the check passes. The project is live from then. |

A project left at "Waiting" for 7 days is removed, with its key, and the audit says so.

### n. Kinds (PF14)

```
  Kinds · rea                                      Managed by Nix
  ┌──────────────────────────────────────────────────────────────────┐
  │ Kind          Capabilities                 Address           Live │
  │ rea           workspace relay units        /rea/<project>/mcp  5  │
  │               shared store cache                                  │
  │ ghidra-shell  workspace                    /rea/ghidra-shell   0  │
  └──────────────────────────────────────────────────────────────────┘
```

The page lists the kinds of all hosts under "Kinds on all hosts". A row has the host, capabilities, runner, projects, address and live sessions. A peer's own page lists its kinds and links to the hub's. The kinds are read-only (PD20). With the runner, a "Unit limits" section under the table has a form for each kind: memory and tasks. Each form shows the cap from Nix and the limits that apply now. An empty field takes the cap. A value above the cap is refused, and the banner says why. The board shows each kind's preset (design.md 14d), for example `reverseEngineering`. The gateway does not know the preset yet, so the page has no Preset column. Each kind's name opens the "Details" card: host, server command, sidecars, caps, workspace, tools and endpoints. The card shows the first kind when none is picked.

### o. Hosts (PF15)

```
  Hosts
  Hosts come from portal.peers in the Nix config, or from this page.
  ① Host                     Kinds              Sessions  Memory  CPU  Gateway  State
    rea    192.0.2.14:8102   rea, ghidra-shell  5 of 12   41%     18%  0.3.0    ● Up              [Drain…]
           Managed by Nix                                                       seen 2 s ago
    kicad                    kicad              2 of 6    22%     9%   0.3.0    ● Up              [Drain…]
                                                                                This portal
    tools  192.0.2.16:8102   playwright-*       2 of 8    30%     12%  0.2.9    ⚠ Older gateway   [Drain…]
                                                                                seen 3 s ago
    lab5   192.0.2.17:8102   -                  -         -       -    -        ⚠ Token file
                                                                                token file lab5: there is no such file
                                                                                never seen
  ② Added in the portal
    tools   Address [ http://192.0.2.16:8102 ]  Token file [ tools ]  [Save tools]
            Remove: type tools [      ]  [Remove tools…]
  ③ Add a host
    Name [      ]  Address [      ]  Token file [      ]  [Add host]
```

| # | Element | Purpose |
|---|---|---|
| 1 | Host rows | Under the head "Gateways" with their count. One per peer and the hub itself. A host that does not answer shows "Unreachable N min", its values as last known, and Drain off. An older gateway shows a warning with what is hidden for it. A host of `portal.peers` has the "Managed by Nix" tag (PD20). A host whose token file is missing or bad shows "Token file" and the reason, and Drain off. |
| 2 | Added in the portal | One card for each host that the owner added. Change its address or the name of its token file. Remove needs the host's name typed. |
| 3 | Add a host | Name, address and token file of a peer. The name is the peer's `portal.host`. The token file is a file name in the hub's token folder, which the hint shows. The page never asks for a token. |

A gateway that is not a peer is a hub, also with no peers yet. So its Hosts page can add the first peer. A peer has no Hosts page of its own.

### p. Scopes (PF16)

```
  Scopes
  ① Scope     Projects                   Profiles   Key made   Last used   State
    board     local/board, rea/fw        docs       2 d        4 min       ✔ OK
    research  rea/fw                     web        9 d        Never       ⚠ Profiles closed
  ② Add a scope
    Name [        ]
    Projects  [x] local/board  [ ] rea/fw
    Profiles  [ ] web  web   [x] docs
    [Add scope]
  after Add, or after a new project:
  ③ Copy the key now. The hub keeps only its hash.
    sbk_…                                   [Copy]
    The agent sends Authorization: Bearer <key>.
    MCP address  https://<edge>/lab/board/mcp
```

| # | Element | Purpose |
|---|---|---|
| 1 | Scope rows | One per scope. "Profiles closed" when the check opens fewer profiles than the scope names, with the reason on its page. |
| 2 | Add a scope | Name, projects of every host and profiles. The banner names the reason of a refusal, such as the rule of web and data. |
| 3 | The key | Shown once, in the answer to the form. No link or redirect holds it. |

The scope's page has the key's dates, the same form to change it, its recent audit, "New key" and "Remove". Both need the name typed. A new project's form shows the key of its own scope in place of the project's page.

## 7. Flows

### a. A browser challenge from the phone (PF01, PF06)

```mermaid
flowchart LR
  A["Agent hands over the view link"] --> B["Owner opens the portal"]
  B --> C["Overview: challenge item"]
  C -->|"Open"| D["Display page, agent's window in the side list"]
  D -->|"Tap the window"| E["Window comes to the front"]
  E --> F["Owner solves it"]
  F --> G["Agent carries on"]
```

| Measure | Target |
|---|---|
| Taps from the overview to the right window | 2 |
| Works at 390 px wide | Yes, display scaled, keyboard button |

### b. End a stuck session (PF02)

```mermaid
flowchart TD
  A["Sessions: row menu"] --> B["End with WIP push"]
  B --> C{"Push ok?"}
  C -->|"Yes"| D["Row shows Ending, then leaves. Branch has the WIP commit."]
  C -->|"No"| E["Row shows Parked. Overview lists it."]
  E --> F["Details: Retry push, or End without push (confirm)"]
```

### c. Split a KiCad project between agents (PF07)

```mermaid
flowchart TD
  A["Units: Plan units"] --> B["Gateway proposes one unit per board, and shared interface units"]
  B --> C["Owner edits: owners of interfaces, reservations per client"]
  C --> D["Save: plan branch and compare link"]
  D --> E["Owner merges the plan"]
  E --> F["Agents claim free units on first touch"]
```

### d. Drain before a host reset (PF04)

```mermaid
flowchart TD
  A["Hosts or Projects: Drain"] --> B["Dialog lists live sessions"]
  B --> C["Owner types the host name"]
  C --> D["New sessions refused, live ones end with push"]
  D --> E{"All pushed?"}
  E -->|"Yes"| F["Says: Safe to reset"]
  E -->|"No"| G["Lists parked sessions with Retry"]
```

### e. Upload a sample and build the cache (PF10)

```mermaid
flowchart LR
  A["Samples: Upload"] --> B["Progress"] --> C["sha256 shown"]
  C --> D{"Hash known?"}
  D -->|"Yes"| E["Link to existing sample"]
  D -->|"No"| F["Tags and notes"] --> G["Build cache"] --> H["Cache: built"]
```

### f. Add a project without a deploy (PF13)

```mermaid
flowchart LR
  A["Projects: New project"] --> B["Kind, name, repo URL, base branch"]
  B --> C["Relay makes a deploy key"]
  C --> D["Portal shows the public key and a link to GitHub"]
  D --> E["Owner adds it on GitHub"]
  E --> F["Check access"]
  F -->|"ok"| G["Project live at /vm/project/mcp"]
  F -->|"refused"| D
```

| Measure | Target |
|---|---|
| Steps outside the portal | 1 (paste the key on GitHub) |
| Deploys needed | 0 |

## 8. Design map and checks

The same method as Balance (its `design/README.md`), in `design/` at the root of this repo:

| File | What it holds |
|---|---|
| `screens.json` | Every route of section 5, with its boards and states, or listed under `gaps` with the board it needs. Each screen lists `elements` by `role` and `name`, or `text`. |
| `boards/` | One picture per board, at the board's own size: desktop boards are 1440 wide, phone boards 390 wide. Dark is a board of its own. |
| `review.config.json` | The settings of the review sheets of `make design-review`. |

| Check | Where it runs | Fails when |
|---|---|---|
| Every route has a board or a listed gap | `make design` | A route is in neither list, a listed route is gone, or a board has no picture. |
| The page shows what its board shows | `make e2e`, Playwright on the demo portal | An element of a board is missing, or an element with a `drift` note now shows. |
| Colour tokens and contrast | `make design` (`ci/cmd/contrast`), over the CSS | A token has no dark value, or text is below 4.5:1 in a theme. |
| Accessibility | `make e2e`, axe-core on the demo portal | axe finds a WCAG 2.2 AA problem. |

On a pull request, CI also uploads each screen next to its board, as the `design-compare` artifact.

Per PD16, the boards were drawn first, from the wireframes of section 6. The owner approved this look on 2026-12-22.
Templates follow the boards. A change to a page starts with a change to its board, and the owner approves it again.

States each board set needs: normal, empty, loading (live indicator reconnecting), error (API or metrics down), and
narrow (phone). With several hosts also: host down (PD21). Lists that can grow also need "many" (paged, long names).

### Shared parts

The boards are built from these parts (PD24). A page passes them data and adds no colours of its own.

| Part | Takes | Notes |
|---|---|---|
| Nav rail | Current page, host, live state, owner | Each page is a socket, and the current one is lit. Pages that a host cannot serve are left out. |
| Board | Hosts with their sessions, endpoints | Only on the Overview (PD27). |
| Page head | Title, back link, badge, tag, actions | One `h1`. "Managed by Nix" is a tag, not a button. |
| Data table | Title, columns with widths, rows of cells, footer with pager, empty text | A cell is text, a link, a badge, or a button, with an optional second line. Long text is clipped with the full text on hover. Rows can be `dim` (last known) or `warn`. |
| Figures | Label, value, meter, note | One row between two lines, with no card. Meters use the accent. |
| Feed | Time and text | The recent audit entries and the commits, with no card. |
| Banner | Tone, title, text, actions, details | One line of what happened and what to do. The details fold holds the raw error. |
| Empty state | Title, text, codes to copy, actions | Codes are the MCP addresses where they help. |
| Key and value list | Title, items | For details pages. Beside the content it has no card. |
| Diff | File, counts, lines, or a fold reason | Removed and added lines carry a screen reader word, not only a colour. |
| Buttons | Label, kind (default, primary, danger, quiet), link or action, disabled | At most one primary per group. |
| Form | Fields, buttons | The buttons sit on the left, under the last field. |
| Danger zone | Title, text, the name to type, button | One row in a card: the text on the left, the field and the danger button on the right. On a phone it wraps. |

States are props of one board (PD25): a dark board or a state board on the canvas only shows the page board with a
prop set. The canvas therefore has no copies to keep in step.

## 9. Visual tokens

From the boards. The CSS defines these as custom properties in one file (`theme.css` on the canvas), light on
`:root` and dark on `.t-dark` and `.equip`. `make design` fails on a text colour outside them.

One accent (PD22): slate marks action and place. Green, amber, red and magenta mark state only. Conflict moved from
violet to magenta so that it is not read as the accent.

| Token | Light | Dark | Use |
|---|---|---|---|
| `--bg` | #F4F4F2 | #131411 | Page |
| `--surface` | #FFFFFF | #1F211C | Cards, menus |
| `--border` | #DFDFDA | #30322B | Lines between parts and in table heads |
| `--rule` | #ECECE8 | #2A2C26 | Row separators |
| `--text` | #171814 | #ECEDE7 | Body text |
| `--muted` | #5C5E56 | #A3A599 | Labels, card titles, times |
| `--accent` | #475569 | #CBD5E1 | Links, primary buttons, current nav item, focus ring, meters |
| `--accent-soft` | #E8ECF1 | #2B313A | Soft background of the accent |
| `--ok` | #1F7A4D | #5CC491 | Up, active, OK |
| `--warn` | #A84308 | #F2A45C | Parked, stale, failed push |
| `--danger` | #B42318 | #FF8A80 | Down, refused, destructive buttons |
| `--conflict` | #A11A8E | #F29AE0 | Conflicts |
| `--danger-soft` | #FDE7E5 | #3A1E1D | Badge background for danger |
| `--warn-soft` | #FDEBD8 | #3A2A17 | Badge background for warnings |
| `--conflict-soft` | #FBE8F7 | #3A1C35 | Badge background for conflicts |
| `--control` | #C4C5BD | #44473D | Tag borders and the ring of a free jack |
| `--accent-hover` | #334155 | #E2E8F0 | Link hover |
| `--on-accent` | #FFFFFF | #131411 | Text on primary and destructive buttons (white fails on the light dark-theme accent) |
| `--ok-soft` | #E1F2E8 | #16301F | Added lines in diffs, OK badge background |
| `--neutral-soft` | #EBEBE7 | #2A2C26 | Badge background for neutral states (challenge, archived, text type) |
| `--diff-add` | #14532D | #8FDDB4 | Text of added diff lines |
| `--diff-del` | #8A1C12 | #FF8A80 | Text of removed diff lines |
| `--hover` | #F8F8F6 | #25271F | The row under the pointer |
| `--field` | #EAEAE6 | #2A2C26 | The fill of a field |
| `--field-line` | #7D7F76 | #8B8E82 | The line under a field, and the border of a button |
| `--equip` | #171813 | #0B0C09 | Nav rail, board, new key and display frame (PD27) |
| `--equip-line` | #2E3029 | #262822 | Lines on them |
| `--lift-1`, `--lift-2` | Two shadows | Two darker shadows | Cards, then the rail, the board and menus |

| Scale | Value |
|---|---|
| Type | Pragmasevka for all text, in weight 400 and 700. 24 page title, 20 figures, 15 card titles, 13 body, 12 secondary, table heads and badges. |
| Space | 4 px steps. Page padding 32 to 40, card padding 18 to 22, row height 38 to 48. |
| Radius | Cards, buttons and fields 4, badges and tags 2. A field is square at its lower corners. |
| Targets | Buttons at least 36 px high on desktop, 44 px on a phone. |

### Fonts

The portal serves its font itself. A gateway host often has no internet access. A font of the system would change
the look on each device.

| Font | Use | Files |
|---|---|---|
| Pragmasevka, weights 400 and 700 | All text, buttons and form fields | `static/fonts/pragmasevka-regular.woff2`, `static/fonts/pragmasevka-bold.woff2` |

1. The font uses the SIL Open Font License 1.1. The licence text, the source and the subset are in
   `internal/portal/static/fonts/README.md`.
2. Each file is a subset: Latin, Greek and Cyrillic, with the symbols that the pages use.
3. `fonts.css` has the `@font-face` rules, with `font-display: block`. Text waits for the font, up to 3 s, so a font
   of the system does not show first. The layout preloads both files.
4. The CSS names no font of the system, and only the two weights that the font has.
5. The pages draw ✔, ✖, ⚠, ⏸, ◐ and ☰ as icons of `static/icons.svg`, with the word beside them. An icon stays clear at a
   small size.
6. A static file has an entity tag. The browser keeps a font and asks again only to check that it did not change.
7. `ci/e2e/tests/fonts.spec.ts` asks Chromium which font drew each glyph of each page. Any other font fails it.

Contrast of the accent in light mode: 7.6:1 on a card, 6.9:1 on the page. In dark mode: 10.9:1 on a card, 12.5:1 on
the page. The lowest text pair of the tokens is 4.5:1. The line under a field is at least 3:1 on the
field and on the card. Each screen has a light and a dark board.

`make design` reads both style sheets and checks each text on what is behind it, also under the pointer. An opacity on
text takes contrast away, so a page part turns pale with `--muted` and not with an opacity. What the sheets cannot say
is in the `Portal` settings of `ci/contrast/contrast.go`. An example is a rule that colours something with no text.

## 10. UX rules

### Live indicator

| State | Mark | Meaning |
|---|---|---|
| Live | ● live | The event stream is connected. |
| Reconnecting | ◌ reconnecting | Lost. Retries with backoff. The page keeps the last data, in the muted colour after 10 s. |
| Off | ○ not live | No JavaScript, or stopped. A "Refresh" link shows. |

### Empty states

| Screen | Text |
|---|---|
| Overview, needs-you | "Nothing needs you." |
| Sessions | "No sessions. Agents start one when they connect to a project's MCP address." with the addresses. |
| Units | "No units yet. Plan units, or agents claim on first touch." |
| Changes | "No open change requests or conflicts." |
| Samples | "No samples. Upload one to start." |

### Size limits and edge cases

| Case | Rule |
|---|---|
| Long names (branches, paths, sample files) | Clip at the cell width with an ellipsis; the full text is in the title and in details. Paths clip from the left so the file name shows. Never wrap a hash. |
| Many rows | 50 rows a page, with "Showing 1 to 50 of 140" and Previous and Next. Filters and the page number are in the URL (PD14). |
| Large numbers | Group digits (18,420). Sizes in KiB, MiB, GiB with one decimal. Counts over 9,999 in a badge show as "10k+". |
| Large diffs | Inline only up to 300 files and 20,000 changed lines. Per file: open up to 400 lines, for the first 20 files. Past a limit: totals, a paged file list, Download patch, Compare on GitHub (screen h). |
| Many change requests | Grouped by target unit, oldest first, 20 a page. A "needs you" item counts them, not one item per request. |
| A host that does not answer | Last known values, muted, with "last known"; an "Unreachable N min" badge; its actions off with the reason (PD21). Lab totals say "2 of 3 up". |
| A host with an older gateway | "Older gateway" warning on Hosts. Pages and actions it cannot serve are hidden for that host, not shown broken. |
| Empty data on a lab page | Say which hosts were asked: "No sessions on rea, kicad or tools." |

### Errors

One line, what failed and what to do: "Push failed: GitHub refused the branch (protected). The work is kept. Retry or
end without push." No codes alone. The full error is in a "Details" fold.

### Accessibility

1. Landmarks: header, nav, main. One `h1` per page.
2. Tables are real tables with headers. Row menus are buttons with an accessible name ("Actions for agent/cloud-3f9a").
3. Live updates use `aria-live="polite"` for the needs-you count only, not for every row.
4. Focus stays on the row after an action. Dialogs trap focus and return it.
5. `prefers-reduced-motion`: no row flash on update.

## 11. Open questions

| ID | Question | Recommendation |
|---|---|---|
| PO1 | Draw the boards as a design canvas (like Balance) or as HTML mockups in the repo? | Decided: a canvas, "Switchboard portal mockup". |
| PO2 | Do the Endpoints page and the browser views live on the portal site, replacing the browsers site, or is the browsers site kept as a fallback? | Replace it, keep its address as a redirect. |
| PO3 | How does the portal know a browser shows a challenge? Options: the agent calls an injected `request_owner` tool, or the portal watches the page title. | `request_owner` tool, which also names the window. Needs the gateway in the playwright path, or a small tool on the edge. |
| PO4 | Retention after which an `agent/*` branch shows as "Old"? | 14 days. |
| PO5 | Push notifications to the phone for needs-you items, or only the monitoring alerts? | Monitoring alerts only, at first. |
| PO6 | Should the owner be able to send a message to a session (a notice) from Session details? | Yes, queued as a notice for its next call. |
| PO7 | One portal for all hosts at one address, or one per host? | One, served by the hub, which reads its peers' API (design.md 12.7). |
| PO8 | Show tool arguments at all, given the gateway's call log already holds them? | Yes, behind the toggle, for the last 50 calls only. |
| PO9 | Are the dark tokens of section 9 right? | Checked on four dark boards. Other screens are covered by the token checks, not boards. |
| PO11 | Which host runs the hub? | kicad: it may reach the other hosts, and rea has no egress. A host with untrusted pages (tools) should not hold the peer tokens. |
| PO12 | Are the size limits right (300 files or 20,000 lines inline, 400 lines per file, 20 open files, 50 rows a page)? | Start with these. They are module options, so they can change without a code change. |
| PO10 | Should "New project" also offer to create the repo, if the relay has a GitHub token (design.md question 23)? | Only when that token is turned on. The form then gets a "Create the repository" box. |
