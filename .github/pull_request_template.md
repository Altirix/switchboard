## What changed

## How it was checked

- [ ] `make check` passes locally.
- [ ] A change to `go.mod` or `go.sum` has a new `vendorHash` in `nix/package.nix`.

## Design

- [ ] This change touches no screen, or every screen it touches has a board on the design canvas (`design/screens.json`).
- [ ] A screen or state with no board was added to the canvas and agreed before it was built, not guessed.
