#!/usr/bin/env bash
# Runs every fuzz target of the module for FUZZTIME each (docs/developer-guide.md, section 6).
# A failing input is saved under the package's testdata/fuzz folder: commit it, so that it stays a test.
set -euo pipefail
fuzztime="${FUZZTIME:-5m}"
go="${GO:-go}"
found=0
for pkg in $("$go" list ./...); do
  for target in $("$go" test -list '^Fuzz' "$pkg" | grep '^Fuzz' || true); do
    found=1
    echo "== $pkg $target ($fuzztime)"
    "$go" test -run='^$' -fuzz="^${target}\$" -fuzztime="$fuzztime" "$pkg"
  done
done
if [ "$found" = 0 ]; then
  echo "no fuzz targets found" >&2
  exit 1
fi
