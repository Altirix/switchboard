# Design map

The portal's look comes from the design canvas "Switchboard portal redesign". This folder ties the portal to it.
The method is the same as in Balance's `design/` folder.

| File | What it holds |
|---|---|
| `screens.json` | Every route of the portal ([docs/portal.md](../docs/portal.md), section 5) with its boards, and what its desktop board shows (`elements`). A route with no board is under `gaps`, with the board it needs. |
| `boards/` | A picture of each approved board, exported from the canvas at its own size. The file name rule is in [Refresh a board picture](#refresh-a-board-picture). |
| `review.config.json` | The settings of `make design-review`. They are the base commit, the themes, more board folders and the output folders. They also set the look of a sheet and the rules of the pixel comparison. |

## Rules

1. Build what the board shows, screen by screen.
2. A screen or state with no board is a gap. Draw its board first and get the owner's approval. Do not guess.
3. Notes and legends sit outside the boards, as notes on the canvas. A board shows only what the page shows.
4. Card titles sit above their cards, not inside them.
5. One accent colour marks what can be acted on and where you are. Status colours mark state only (portal.md PD22).
6. Boards are built from shared parts, fed by data (PD24). A page adds its own layout only where no part fits. The
   parts and their styles are in one theme file, as in the portal.
7. A state (empty, many, error, host down, dark, phone) is a prop of its page board (PD25). Its board on the canvas
   only sets that prop. Fix the page board, and every state follows.
8. All colours come from one theme file with light and dark values (portal.md section 9).

## What the checks do

| Check | Where it runs | Fails when |
|---|---|---|
| Every route has a board or a listed gap | `make design` (`ci/cmd/designmap`), in the `static` job | A route is in neither list, a listed route is gone, or a board has no picture. An element is not well formed. |
| Colour tokens and contrast | `make design` (`ci/cmd/contrast`), in the `static` job | A token has no dark value, or text is below 4.5:1 in a theme. It reads the CSS, so it also covers a row under the pointer and a page that lost its connection. |
| The page shows what its board shows | `make e2e`, spec `ci/e2e/tests/design-match.spec.ts` | An element of a board is missing on the page, or an element with a `drift` note now shows. A screen with a dark board is checked in light and in dark. |
| Page and board side by side | The `e2e` job on pull requests | Never. It uploads one picture per screen as the `design-compare` artifact, for review. |
| Accessibility | `make e2e`, spec `ci/e2e/tests/pages.spec.ts` | axe finds a WCAG 2.2 AA problem on a page, in light or in dark. |

## Elements and drift

Each screen lists `elements`: what its desktop board shows. The spec finds an element by `role` and `name`, or by
`text`. A heading also has a `level`. A name or a text written as `/source/flags` is a regular expression of
JavaScript. For example, `/^Needs you/i` finds a section head that starts with "Needs you", in any case.

The demo portal (`ci/cmd/portaldemo`) has other data than the boards. So an element is something the page shows
whatever the data: a heading, a section head, a column head, a button, a form label, a nav item. Do not list the data
of a board, such as the names of its hosts.

An element with a `drift` note is one the page does not match yet. The note says how the page differs, in one or two
sentences. The spec reports it as a "design drift" note in the Playwright report. When the page catches up, the spec
fails until you remove the note. So the list of differences stays true.

The spec gets to each screen by a path, or by the first link of a list page. A screen that the demo cannot show is in
`notInDemo`, with the reason. A new screen with elements needs one of the two, or the spec fails.

## A screen with no board

A new route, or a new state of a screen that the canvas does not show, needs its board first. Add the board to the
canvas, and get the owner's approval. Export its picture to `boards/`, and pair it in `screens.json`. Until then the
route stays under `gaps`, with the board it needs.

## Refresh a board picture

Export each board at its frame size: desktop 1440 wide, phone 390 wide. Save it as `boards/<name>.png`. The name is
the board's title in lower case, with spaces as `-` and no `:` or `,`. For example, "Sessions, 140 sessions" is
`sessions-140-sessions.png`.

## Fast checks while you work

CI stays the final gate. While you work, these are quicker:

| Command | Takes | What it gives |
|---|---|---|
| `make design` | A few seconds, no browser | The map check and the colour check of the first table. |
| `cd ci/e2e && npx playwright test --project design` | About 10 seconds | The element check of each screen, without the other browser checks. |
| `make design-review` | About 30 seconds, or a minute more the first time on a new base | One review sheet per screen in `design-review/`. |

## Review sheets

`make design-review` runs the design spec on this checkout and on the base commit, and writes one sheet per screen. The
base commit is `origin/main` by default, and it runs in a temporary git worktree. A sheet has a Light row and a Dark
row. Each row has **Before** (the base), **After** (this checkout) and **Board** panels. Areas where Before and After
differ are outlined in pink and numbered on both pictures. The Before pictures are kept per base commit in
`design-review-cache/`. So only the first run after `main` moves takes them.

Give the arguments in `ARGS`:

```bash
make design-review ARGS="-screens hosts,sessions"      # some screens (ids from screens.json)
make design-review ARGS="-themes dark -reuse-after"    # draw again from the last After pictures
make design-review ARGS="-notes notes.json"            # "Changed:" lines and boxes by hand
make design-review ARGS="-no-before"                   # page and board only
make design-review ARGS="-base HEAD~1"                 # another base commit
```

The base commit needs the design spec with `DESIGN_SHOTS_DIR`. With an older base, the Before panels say that the
screen is missing. Until this check is on `main`, use `-base HEAD` or `-no-before`.

A notes file gives each screen its "Changed:" line. It can also add boxes by hand, as `[x, y, width, height]` in the
picture's pixels. Use them for areas that the pixel comparison cannot find, such as page against board:

```json
{ "hosts": { "changed": "The hub moved into a card", "light": { "Board": [[230, 520, 1100, 250]] } } }
```

Without notes, the line says how many areas were outlined.

The pictures come from `portaldemo -fixed`. It fixes what would change from one run to the next:

- the clock, at 15 January 2026 10:00 UTC;
- the session ids, from a counter;
- the ports of the demo peer and the screen, next to the port of the portal;
- the state folder name, from the port;
- the memory and CPU of each session.

So two runs with no change give no outlined area. An outline shows a real change.

Any other sheet, such as A and B options or a board against a board, comes from a sheet file. Paths in it are relative
to the file. A panel with `diffWith` is compared pixel by pixel with the panel of that label:

```bash
make design-review ARGS="compose sheet.json"
```

```json
{
  "title": "Hosts: A or B",
  "out": "hosts-ab.png",
  "rows": [
    {
      "title": "Light",
      "changed": "B moves the hub into a card",
      "panels": [
        { "label": "Option A", "image": "hosts-a.png", "diffWith": "Option B" },
        { "label": "Option B", "image": "hosts-b.png", "diffWith": "Option A" }
      ]
    }
  ]
}
```

The Go code of the comparison and the sheets is in `ci/designreview`, and its command in `ci/cmd/designreview`.
The Go code compares the pictures, and numbers the areas. It then writes the sheets as JSON. The sheet page
`ci/e2e/sheet.ts` draws them in Chromium and saves each one as a picture. The text of a sheet uses Pragmasevka.
The font files are the portal's own, in `internal/portal/static/fonts`. A sheet
never uses a font of the system. Playwright only
takes the pictures. The spec takes them with `DESIGN_SHOTS_DIR` (bare screenshots) and
`DESIGN_THEMES=light,dark`. The portal follows the system setting (`prefers-color-scheme`) and has no theme switch. So
the spec sets the colour scheme of the page. `DESIGN_BOARD_DIRS` adds folders to look for board pictures in. On pull
requests CI still uploads `design-compare`, in light only.
