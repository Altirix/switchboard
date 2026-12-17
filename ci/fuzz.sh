#!/usr/bin/env bash
# Runs the fuzz targets of the module for FUZZTIME each (docs/developer-guide.md, section 6).
# A failing input is saved under the package's testdata/fuzz folder: commit it, so that it stays a test.
#
#   ci/fuzz.sh                  every target, one after the other
#   ci/fuzz.sh list             the targets as a JSON list of "package target", for a workflow matrix
#   FUZZ_TARGET="pkg target" ci/fuzz.sh    one target
#   FUZZ_PKGS="./a ./b" ci/fuzz.sh          the targets of these packages only
set -euo pipefail
fuzztime="${FUZZTIME:-5m}"
go="${GO:-go}"
read -r -a pkgs <<<"${FUZZ_PKGS:-./...}"

targets() {
  for pkg in $("$go" list "${pkgs[@]}"); do
    for target in $("$go" test -list '^Fuzz' "$pkg" | grep '^Fuzz' || true); do
      echo "$pkg $target"
    done
  done
}

fuzz() {
  echo "== $1 $2 ($fuzztime)"
  "$go" test -run='^$' -fuzz="^${2}\$" -fuzztime="$fuzztime" "$1"
}

if [ "${1:-}" = list ]; then
  targets | jq -Rnc '[inputs]'
  exit 0
fi
if [ -n "${FUZZ_TARGET:-}" ]; then
  read -r pkg target <<<"$FUZZ_TARGET"
  fuzz "$pkg" "$target"
  exit 0
fi
found=0
while read -r pkg target; do
  found=1
  fuzz "$pkg" "$target"
done < <(targets)
if [ "$found" = 0 ]; then
  echo "no fuzz targets found" >&2
  exit 1
fi
