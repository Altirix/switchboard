# Session gateway portal: page design

This document designs the session gateway's manager page (the portal). It follows the design record
[design.md](design.md): section 12 gives the portal's functions and API, section 3 the capabilities.
This document says what each screen shows, how the owner uses it, and how we check that the build matches.

The format follows Balance's design docs: decisions, features with acceptance criteria, personas, a screen map,
flows, wireframes with numbered elements, UX rules, and a design map that e2e tests check.

IDs: decisions PD01 to PD20, features PF01 to PF14, open questions PO1 to PO10.

## 1. Glossary

| Term | Meaning |
|---|---|
| Owner | The one person who runs the lab. The only user of the portal. Signs in through the edge's SSO. |
| VM | One gateway instance (for example the REA VM or the KiCad VM). The portal shows one at a time. |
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
| Drain | Stop new sessions on a VM and end live ones with a WIP push, before a reset. |

## 2. Decisions

| ID | Decision | Why |
|---|---|---|
| PD01 | Desktop first, usable on a phone. Tables become cards below 720 px. | The owner manages sessions at a desk. A browser challenge can come while away from it. |
| PD02 | Server-rendered HTML (Go `html/template`). Small plain JavaScript for live updates, dialogs and filters. No framework, no build step. | One Go binary. Works without JavaScript, only less live. |
| PD03 | Live updates by server-sent events (`GET /api/v1/events`). A changed row updates in place. No page reload. | The tables change every few seconds. |
| PD04 | One VM at a time. A VM switcher in the header. The path carries the VM: `/rea/...`, `/kicad/...`. | Each VM is its own gateway. Links stay stable. |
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
| PD17 | Card titles sit above their cards, as small uppercase headings. The card holds only content. | Owner feedback on the first boards. |
| PD18 | Notes, legends and explanations sit outside the boards, as canvas notes. A board shows only what the page shows. | Owner feedback. Boards stay true pictures of the page. |
| PD19 | No sign-in, password or token screens. The edge's SSO signs the owner in. The owner menu shows the SSO name and a "Sign out" link to the edge's sign-out address. | The portal is only reachable behind SSO (design.md 12.3). |
| PD20 | Setup is Nix, user data is the portal's (design.md 14a). Projects belong to the gateway alone, never to Nix. Kinds and VM settings belong to Nix and show read-only, tagged "Managed by Nix", with the option path. | One source of truth per setting. The portal never writes Nix. |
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
| PF14 | Kinds: what can run behind the gateway, read-only | `transport` | Should |

A page shows only when a project on the VM has its capability (design.md section 3, rule 5).

### Acceptance criteria

| ID | Criteria |
|---|---|
| PF01 | The overview lists every item that waits for the owner: parked sessions, open change requests, conflicts, endpoints down, sessions near a cap, a browser that shows a challenge (PO3). Each item links to where it is fixed. With nothing waiting it says "Nothing needs you." |
| PF02 | A new session shows in the table within 2 s without a reload. "End with WIP push" ends it and the table shows `ending`, then the row leaves, and the branch shows the WIP commit. |
| PF03 | The last 50 tool calls show with name, time, duration and result size. Arguments are hidden until "Show arguments". |
| PF04 | Drain needs the VM name typed. After drain no new session starts on that VM, and every live session ends with a push or shows as parked. |
| PF05 | An endpoint whose probe fails shows "Down" with the time since. The list comes from the metrics, so a new endpoint shows without a portal change. |
| PF06 | The browser view loads in the page and takes keyboard and mouse. On a phone it scales to the width. A KiCad session shows its board render at the last commit. |
| PF07 | Breaking a claim first pushes the holder's work (WIP) and then frees the unit. The holder's next call gets a notice. |
| PF08 | Resolving a change request updates the interface file on its owner's branch and marks dependents stale. |
| PF09 | Each `agent/*` branch shows ahead and behind counts and a compare link, or the PR state if one exists. |
| PF10 | Upload of a 1 GiB sample works through the edge. The sample shows its sha256. Delete needs the name typed and moves to trash. |
| PF11 | Memory and CPU per project and for the slice, with 24 h of history. |
| PF13 | "New project" with a kind, name and repo URL shows a public deploy key. After the key is added on GitHub, "Check access" passes and an agent can connect to `/<vm>/<project>/mcp` with no deploy. "Export" downloads every project as JSON, and "Import" of that file on an empty gateway recreates them. |
| PF14 | Every kind declared in Nix shows with its capabilities, caps, address and live session count. A kind added in Nix shows after the deploy with no portal change. The page has no edit actions. |
| PF12 | Every owner action shows in the audit with who, what, target and result. Filter by project, actor and action. |

## 4. Personas and situations

| Situation | Device | Main needs | Pages |
|---|---|---|---|
| Planning a KiCad job | Desktop | Split the project into board units, start agents, see who holds what | Units, Sessions, Branches |
| Watching an REA run | Desktop | See progress, conflicts, resource use, end stuck sessions | Overview, Sessions, Changes, Resources |
| A browser challenge | Phone or desktop | Open the right browser view fast, find the agent's window, solve it | Overview, Views |
| Before a VM reset | Desktop | Drain, check that all work is pushed | Projects, Branches |
| Something is down | Phone or desktop | See which endpoint, since when, and go to its dashboard | Overview, Endpoints |
| New samples | Desktop | Upload, tag, start the cache build | Samples |

## 5. Screen map

```mermaid
flowchart TD
  O["Overview"] --> S["Sessions"]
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
| Header | Product name, VM switcher, live indicator, owner menu | Same, with a menu button |
| Navigation | Left rail: Overview, Sessions, Projects, Kinds, Units, Changes, Branches, Samples, Views, Endpoints, Resources, Audit | Drawer from the menu button |
| Content | Tables with a filter bar | Cards, one per row, same fields |
| Dialogs | Centred, 480 px | Full screen sheet |

### Routes

All paths start with the VM: `/<vm>`. The API path is the same under `/api/v1/<vm>`.

| Route | Screen |
|---|---|
| `/<vm>/` | Overview |
| `/<vm>/sessions` | Sessions |
| `/<vm>/sessions/<id>` | Session details |
| `/<vm>/projects` | Projects |
| `/<vm>/projects/<p>` | Project details (caps, capabilities, health) |
| `/<vm>/projects/new` | New project |
| `/<vm>/kinds` | Kinds |
| `/<vm>/units?project=<p>` | Units |
| `/<vm>/changes` | Changes and conflicts |
| `/<vm>/branches?project=<p>` | Branches |
| `/<vm>/samples?project=<p>` | Samples |
| `/<vm>/samples/<sha256>` | Sample details |
| `/<vm>/evidence?project=<p>&sample=<sha256>` | Evidence |
| `/<vm>/views` and `/<vm>/views/<name>` | Views |
| `/endpoints` | Endpoints (all VMs, not per VM) |
| `/<vm>/resources` | Resources |
| `/<vm>/audit` | Audit |

## 6. Screens

The wireframes are first sketches. The boards (section 8) win where they differ.

### a. Overview (PF01)

```
┌ Session gateway ──────────────── [REA VM ▾]  ● live ─── owner ▾ ┐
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
| 4 | VM summary | Sessions against the VM cap, slice memory and CPU. |
| 5 | Project rows | Session count against the cap, units held, health of cache and relay. A row opens the project. |
| 6 | Recent activity | The last 5 audit events. "More" opens Audit. |

Order of the needs-you list: endpoint down, parked session, browser challenge, conflict, change request, near cap.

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
| 1 | Filter bar | Text filter and selects. Values go into the URL (PD14). |
| 2 | Table | Sorted by state (parked first), then last activity. Idle counts down to the idle timeout. A lead has a "Lead" tag. |
| 3 | Row menu | Actions in safe order (PD07). "End without push" is last, separated, and opens a confirm dialog. |

States and their marks:

| State | Mark | Meaning |
|---|---|---|
| `starting` | ○ Starting | Process and workspace are being made. |
| `active` | ● Active | A call in the last 60 s. |
| `idle` | ◐ Idle | No call for 60 s. Shows time left before idle end. |
| `ending` | ◌ Ending | WIP push and cleanup run. |
| `parked` | ⚠ Parked | The push failed. Work is kept. Needs the owner. |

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
| 1 | Session head | Project, client, unit, role, start. The same actions as the row menu. |
| 2 | Tool calls | Name, time, duration, result size, result. Arguments only after the toggle (PD12). |
| 3 | Commits | Last 10 commits of the branch, with a compare link. |
| 4 | Workspace | Changed file count, base commit, workspace kind. |
| 5 | Notices | Messages queued for the agent's next call (claim broken, stale interface). |
| 6 | View | The session's view if its project has one. |

### d. Projects (PF04, PF13)

```
  Projects                ① [New project] [Export] [Import…] [Drain VM…]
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
| 1 | Page actions | New project (screen m). Export and Import of the project list (JSON). Drain VM (dialog, flow 7d). |
| 2 | Project rows | Name, kind, added date or Archived, sessions against cap, cache state, relay state, last fetch from GitHub. Archived rows show days of retention left. |
| 3 | Row menu | Start (allow new sessions), Stop (refuse new sessions, keep live ones), Details, Archive (dialog, name typed). |
| 4 | Drain dialog | Lists the live sessions that will end with a push. Needs the VM name typed. Shows progress per session, then "All pushed" or the parked ones. |

Project details (`/<vm>/projects/<p>`): kind and its capabilities, repo URL, base branch, caps (editable up to the
kind's limits), the deploy key's fingerprint and "Check access", the MCP address with a copy button,
samples quota, and the last 10 audit events of the project.

### e. Endpoints (PF05)

```
┌ Endpoints (all VMs)                                 [Dashboard ↗] ┐
│ ① [Filter /] Profile [all ▾] State [all ▾]                         │
│ ② Target               State   Tools  Probe  Calls/h  Errors  Profile│
│   fetch                ✔ Up    1      0.2s   42       0       web   │
│   playwright-chromium  ✔ Up    22     0.9s   130      3       web  [View]│
│   kicad-palmremote     ✔ Up    48     0.4s   8        0       hw   [Sessions]│
│   jlcpcb               ✖ Down  -      -      0        -       hw   17 min│
│ ③ Data from the metrics store, 18:05:00. Probe every 5 min.        │
└────────────────────────────────────────────────────────────────────┘
```

| # | Element | Purpose |
|---|---|---|
| 1 | Filter bar | By profile and state. |
| 2 | Table | Down first. Each row links to its dashboard, and to its view or sessions where they exist. |
| 3 | Source line | Where and when the data was read. Shows "Metrics store not reachable" in its place when the query fails. |

The page is hidden when `endpoints.metricsUrl` is not set.

### f. Views (PF06)

| # | Element | Purpose |
|---|---|---|
| 1 | View list | One card per view: name, kind (`vnc` or `render`), sessions using it. |
| 2 | Display page (`vnc`) | The noVNC view embedded, full width. A side list of the agents' windows by page title, from the sessions' last browser calls (PO3). "Open in new tab" for a full screen. |
| 3 | Render page (`render`) | Board and sheet images at the last commit. A toggle "Diff to main" overlays changes. A commit picker for history. |

On a phone the display scales to the width. A "Keyboard" button opens the phone keyboard for the view.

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

### i. Branches (PF09)

Table: branch, project, session (if live), last commit and time, ahead and behind `main`, PR state or a compare link.
A branch without a live session and older than the retention (PO4) shows "Old". The portal deletes no branch.

```
  Branches · ig5236                                  Filter [Old ▾]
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
| 4 | Evidence | Per sample: merged view, per-session files, conflicts link, download. |

### k. Resources (PF11)

Per project and for the slice: memory and CPU now, against caps, with a 24 h line chart. Eviction events are marked on
the chart. The chart follows the lab's chart rules (one colour per series, a legend, values on hover).

| # | Element | Purpose |
|---|---|---|
| 1 | Slice bar | Memory reserved, used and free in the slice, with the eviction line. |
| 2 | Project rows | Memory and CPU now, against the project cap, and sessions. |
| 3 | Chart | 24 h, one line per project. Eviction and drain events as marks. Range picker: 1 h, 6 h, 24 h. |
| 4 | Link | "Longer history" opens the monitoring dashboard. |

### l. Audit (PF12)

Table: time, actor, project, session, action, target, result. Filters for each column. Newest first. "Load more" pages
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
| 1 | Kind | The kinds on this VM that have `projects = true`. One kind: preselected. |
| 2 | Name | Checked as typed: free, lower case, letters, digits and `-`. It becomes the address path. |
| 3 | Repository | An SSH URL. Checked for form only until "Check access". |
| 4 | Caps | Defaults from the kind. Can be lower than the kind's limits, never higher. |
| 5 | Deploy key | The public key from the relay, with copy, and a link built from the repo URL. "With write access" is stated, because GitHub's default is read-only. |
| 6 | Check access | Runs `git ls-remote` and a dry-run push of a test ref through the relay. States: Waiting, Read only (key added without write), OK, Refused (with the reason). |
| 7 | MCP address | Shown when the check passes. The project is live from then. |

A project left at "Waiting" for 7 days is removed, with its key, and the audit says so.

### n. Kinds (PF14)

```
  Kinds · REA VM                                   Managed by Nix
  ┌──────────────────────────────────────────────────────────────────┐
  │ Kind          Capabilities                 Address           Live │
  │ rea           workspace relay units        /rea/<project>/mcp  5  │
  │               shared store cache                                  │
  │ ghidra-shell  workspace                    /rea/ghidra-shell   0  │
  └──────────────────────────────────────────────────────────────────┘
  To add a kind: services.session-gateway.kinds.<name> (design.md 14c)
```

Read-only (PD20). Each row shows its preset (design.md 14d), for example `reverseEngineering`. Each row opens a details panel: the claim and record maps, the server command, sidecars, caps, workspace kind, the profile the
edge gives it, and the last start error if the kind's process failed to start.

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

### d. Drain before a VM reset (PF04)

```mermaid
flowchart TD
  A["Projects: Drain"] --> B["Dialog lists live sessions"]
  B --> C["Owner types the VM name"]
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
| `boards/` | One picture per board, light and dark, desktop (1440 by 900) and phone (390 by 902). |

| Check | Where it runs | Fails when |
|---|---|---|
| Every route has a board or a listed gap | Go test | A route is in neither list, a listed route is gone, or a board has no picture. |
| The page shows what its board shows | VM test with Playwright | An element of a board is missing, or an element with a `drift` note now shows. |
| Colour tokens and contrast | Go test over the CSS | A token has no dark value, or text is below 4.5:1 in a theme. |
| Accessibility | VM test with axe-core | Any serious or critical finding. |

Today every route is a gap. Per PD16, the boards are drawn first, from the wireframes of section 6, and the owner
agrees before any template is written.

States each board set needs: normal, empty, loading (live indicator reconnecting), error (API or metrics down), and
narrow (phone).

## 9. Visual tokens

From the first boards. The CSS defines these as custom properties. `style-check` fails on a colour outside them.

| Token | Light | Dark | Use |
|---|---|---|---|
| `--bg` | #F6F7F9 | #0F1216 | Page |
| `--surface` | #FFFFFF | #171B21 | Cards, header |
| `--border` | #E3E6EB | #2A3039 | Card and table borders |
| `--rule` | #EEF0F3 | #20252D | Row separators |
| `--text` | #14171C | #E8EBEF | Body text |
| `--muted` | #5B6472 | #9AA3B0 | Labels, card titles, times |
| `--accent` | #2457D6 | #7EA2FF | Links, primary buttons, active nav |
| `--accent-soft` | #E7EDFB | #1E2A47 | Active nav background, info badges |
| `--ok` | #1F7A4D | #5CC491 | Up, active, OK |
| `--warn` | #B54708 | #F2A45C | Parked, stale, failed push |
| `--danger` | #B42318 | #FF8A80 | Down, refused, destructive buttons |
| `--conflict` | #5B2A9E | #C3A2F5 | Conflicts |
| `--danger-soft` | #FDE7E5 | #3A1E1D | Badge background for danger |
| `--warn-soft` | #FDEBD8 | #3A2A17 | Badge background for warnings, parked rows |
| `--conflict-soft` | #EFE7FB | #2C2142 | Badge background for conflicts |
| `--control` | #CBD1D9 | #3B4350 | Input and button borders (non-text, no contrast minimum) |
| `--accent-hover` | #1A3FA0 | #A9C1FF | Link hover |
| `--on-accent` | #FFFFFF | #0F1216 | Text on primary and destructive buttons (white fails on the light dark-theme accent) |
| `--ok-soft` | #E3F3EA | #16301F | Added lines in diffs, OK badge background |

| Scale | Value |
|---|---|
| Type | Inter. 24 page title, 16 section text, 14 body, 13 secondary, 12 table heads and badges. Card titles 13, uppercase, 0.04em tracking. JetBrains Mono for branches, hashes, times in lists. |
| Space | 4 px steps. Page padding 24 to 32, card padding 16 to 20, row height 40 to 48. |
| Radius | Cards 10, buttons and inputs 6, badges full. |
| Targets | Buttons at least 36 px high on desktop, 44 px on a phone. |

The dark values were checked on the dark boards (Overview, Sessions, Changes, New project): every text pair is at least
4.5:1, the lowest 5.2:1. Diff text: removed #FF8A80 on #3A1E1D 6.7:1, added #8FDDB4 on #16301F 8.9:1. The other screens get no dark board each. They use the same tokens, and the token and contrast
checks of section 8 cover them (PO9).

## 10. UX rules

### Live indicator

| State | Mark | Meaning |
|---|---|---|
| Live | ● live | The event stream is connected. |
| Reconnecting | ◌ reconnecting | Lost. Retries with backoff. Tables keep the last data, dimmed after 10 s. |
| Off | ○ not live | No JavaScript, or stopped. A "Refresh" link shows. |

### Empty states

| Screen | Text |
|---|---|
| Overview, needs-you | "Nothing needs you." |
| Sessions | "No sessions. Agents start one when they connect to a project's MCP address." with the addresses. |
| Units | "No units yet. Plan units, or agents claim on first touch." |
| Changes | "No open change requests or conflicts." |
| Samples | "No samples. Upload one to start." |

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
| PO1 | Draw the boards as a design canvas (like Balance) or as HTML mockups in the repo? | Decided: a canvas, "Session gateway portal mockup". |
| PO2 | Do the Endpoints page and the browser views live on the portal site, replacing the browsers site, or is the browsers site kept as a fallback? | Replace it, keep its address as a redirect. |
| PO3 | How does the portal know a browser shows a challenge? Options: the agent calls an injected `request_owner` tool, or the portal watches the page title. | `request_owner` tool, which also names the window. Needs the gateway in the playwright path, or a small tool on the edge. |
| PO4 | Retention after which an `agent/*` branch shows as "Old"? | 14 days. |
| PO5 | Push notifications to the phone for needs-you items, or only the monitoring alerts? | Monitoring alerts only, at first. |
| PO6 | Should the owner be able to send a message to a session (a notice) from Session details? | Yes, queued as a notice for its next call. |
| PO7 | One portal for both VMs at one address with the VM switcher, or one per VM? | One (design.md question 16). |
| PO8 | Show tool arguments at all, given the agentgateway logs already hold them? | Yes, behind the toggle, for the last 50 calls only. |
| PO9 | Are the dark tokens of section 9 right? | Checked on four dark boards. Other screens are covered by the token checks, not boards. |
| PO10 | Should "New project" also offer to create the repo, if the relay has a GitHub token (design.md question 23)? | Only when that token is turned on. The form then gets a "Create the repository" box. |
