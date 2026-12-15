# Checks in a cloud session

Notes for running `make` targets inside a Claude cloud session. Not linked from the human docs.

- `make fast` and `make check` work. The first `go tool` run builds the pinned tools: about 30 seconds.
- Go 1.24 is installed. `go.mod` names `toolchain go1.27.5`, so Go downloads it from the module proxy.
- `make vuln` fails here: the session's network refuses `vuln.go.dev`. CI runs it on GitHub's runners.
- `nix flake lock` cannot fetch `github:nixos/nixpkgs` (HTTP 403 for repositories not attached). To move nixpkgs,
  copy the locked node from another repository's lock. Its source must already be in the store.
- `nix build .#switchboard --rebuild` works and checks that the build is reproducible.
- `/nonexistent` exists in this container. Tests must not use it as a missing path: use a path under `t.TempDir()`.
- gremlins mutates the syntax tree, not the text. Its printed diff can read as a different expression. Before calling
  a mutant equivalent, rebuild the mutant from the tree: `a && b && c` mutates to `(a || b) && c`.
