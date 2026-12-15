# Design map

The portal's look comes from the design canvas "Switchboard portal mockup". This folder ties the portal to it.
The method is the same as in Balance's `design/` folder.

| File | What it holds |
|---|---|
| `screens.json` | Every route of the portal ([docs/portal.md](../docs/portal.md), section 5) with its boards. A route with no board is under `gaps`, with the board it needs. |
| `boards/` | A picture of each approved board, exported from the canvas at its own size. The file name is the board's title in lower case, with spaces as `-` and no `:` or `,`. For example, "Sessions, 140 sessions" is `sessions-140-sessions.png`. |

## Rules

1. Build what the board shows, screen by screen.
2. A screen or state with no board is a gap. Draw its board first and get the owner's approval. Do not guess.
3. Notes and legends sit outside the boards, as notes on the canvas. A board shows only what the page shows.
4. Card titles sit above their cards, not inside them.
5. One accent colour marks what can be acted on and where you are. Status colours mark state only (portal.md PD22).
6. Boards are built from the shared parts in the "Shared parts" row of the canvas, fed by data (PD24). A page adds its
   own layout only where no part fits. The parts map one to one to Go templates.
7. A state (empty, many, error, host down, dark, phone) is a prop of its page board (PD25). Its board on the canvas
   only sets that prop. Fix the page board, and every state follows.
8. All colours come from one theme file with light and dark values (portal.md section 9).

## Checks (planned)

| Check | Fails when |
|---|---|
| Every route has a board or a listed gap | A route is in neither list, a listed route is gone, or a board has no picture. |
| The page shows what its board shows | An element of a board is missing, or an element with a `drift` note now shows. |
| Colour tokens and contrast | A token has no dark value, or text is below 4.5:1 in a theme. |
| Accessibility | axe-core reports a serious or critical finding. |

## Export a board

Export each board at its frame size: desktop 1440 wide, phone 390 by 844. Save it as `boards/<Board title>.png`.
