# Design map

The portal's look comes from the design canvas "Session gateway portal mockup". This folder ties the portal to it.
The method is the same as in Balance's `design/` folder.

| File | What it holds |
|---|---|
| `screens.json` | Every route of the portal ([docs/portal.md](../docs/portal.md), section 5), paired with its boards, or listed under `gaps` with the board it needs. |
| `boards/` | A picture of each board, exported from the canvas. Empty until the boards are approved. |

## Rules

1. Build what the board shows, screen by screen.
2. A screen or state with no board is a gap. Draw its board first and get the owner's approval. Do not guess.
3. Notes and legends sit outside the boards, as notes on the canvas. A board shows only what the page shows.
4. Card titles sit above their cards, not inside them.

## Checks (planned)

| Check | Fails when |
|---|---|
| Every route has a board or a listed gap | A route is in neither list, a listed route is gone, or a board has no picture. |
| The page shows what its board shows | An element of a board is missing, or an element with a `drift` note now shows. |
| Colour tokens and contrast | A token has no dark value, or text is below 4.5:1 in a theme. |
| Accessibility | axe-core reports a serious or critical finding. |

## Export a board

Export each board at its frame size: desktop 1440 wide, phone 390 by 844. Save it as `boards/<Board title>.png`.
