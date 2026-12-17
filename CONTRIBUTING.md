# Contributing

This page lists what a change needs before review.

## Before you start

- Read [docs/design.md](docs/design.md). It holds the decisions that the code follows.
- For a large change, open an issue first, so that we can agree on the approach.

## Branches and pull requests

Every change goes to `main` through a pull request. Make a branch, push it, and open a pull request with the template. When CI passes, merge it with "Squash and merge". The pull request title becomes the commit title on `main`.

## Checks

Run `make fast` while you work. Run `make check` before you open a pull request. CI runs the same targets.

The [developer guide](docs/developer-guide.md) explains each check, the release, and what to do when a check fails.

## Rules that the checks enforce

| Rule | Where it is explained |
|---|---|
| Pure packages do no I/O, and use no clock or randomness | [Developer guide](docs/developer-guide.md), section 4 |
| Coverage does not fall, and 80% of changed code lines run in a test | [Developer guide](docs/developer-guide.md), section 5 |
| No test is skipped, and no test sleeps | [Developer guide](docs/developer-guide.md), section 4 |
| Tests check behaviour through a public entry, one behaviour each | [Testing rulebook](docs/testing.md) |
| Docs: short sentences, no em dashes, links that work | [Developer guide](docs/developer-guide.md), section 7 |
| Every screen has a design board, or is listed as a gap | [Design map](design/README.md) |
