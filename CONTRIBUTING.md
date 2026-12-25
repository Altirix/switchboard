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
| The count of lint suppressions only goes down | [Developer guide](docs/developer-guide.md), section 14 |
| Each kind of outside input has one validator, used at each boundary | [Developer guide](docs/developer-guide.md), section 14 |
| Every read of outside input has a bound, and every child process gets an explicit environment | [Developer guide](docs/developer-guide.md), section 14 |
| A secret is never an identifier, and nothing that leaves the host holds one | [Developer guide](docs/developer-guide.md), section 14 |
| A bug is fixed at its shared cause, and a change that replaces code deletes the old path | [Developer guide](docs/developer-guide.md), section 14 |
| A transaction does no slow work, and each fault of a review gets a rule or a test | [Developer guide](docs/developer-guide.md), section 14 |
| Parallel work owns disjoint packages, and shared contracts change only by agreement | [Developer guide](docs/developer-guide.md), section 14 |
