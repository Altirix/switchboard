<!-- The title becomes the squash commit title. Write it as a short statement of the change. -->

## What changed

<!-- One or two sentences, then a list of the parts. -->

## Why

<!-- The problem, and the section of docs/design.md or the phase of section 16 that this change does. -->

## How it was checked

- [ ] `make check` passes locally. CI runs it again, and adds the changed-line coverage. For a large change, `make mutation-changed bench-compare nix` also pass.
- [ ] New behaviour has a test that fails without the change.
- [ ] Tests follow `docs/testing.md`: behaviour through a public entry, one behaviour each, no pinned look or layout values.
- [ ] Edge cases have tests: empty input, too large, concurrent, failure part way, and a hostile client or server.
- [ ] A new parser or decoder of outside input has a fuzz target.
- [ ] A new pure package is in the `pure` rule of `.golangci.yml`.
- [ ] A change to `go.mod` or `go.sum` has a new `vendorHash` in `nix/package.nix`.

<!-- Write anything checked by hand here, with the commands. -->

## Docs

- [ ] User-visible behaviour, config or errors are in `docs/`. The "not done yet" tables are current.
- [ ] No homelab values, host names or links to outside chats are in the change.

## Design

- [ ] This change touches no screen, or every screen it touches has a board on the design canvas (`design/screens.json`).
- [ ] A screen or state with no board was added to the canvas and agreed before it was built, not guessed.
- [ ] I looked at the design-compare pictures from CI for the screens this changes.

## Security

<!-- What a client, a server process or a sample can do with this change that it could not do before. "Nothing" is a good answer. -->
