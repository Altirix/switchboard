#!/usr/bin/env bash
# Prints the Go packages with a Go file that changed since a base, as ./dir paths on one line
# (docs/developer-guide.md, section 6). A package that was removed is left out. Prints nothing when none changed.
#
#   ci/changed-packages.sh origin/main
#   ci/changed-packages.sh origin/main internal cmd    only the packages under these folders
set -euo pipefail
base="${1:?usage: ci/changed-packages.sh <base> [folder...]}"
shift
pathspecs=()
for folder in "${@:-.}"; do pathspecs+=("$folder/*.go"); done
git diff --name-only "$base" -- "${pathspecs[@]}" |
  while read -r file; do dirname "$file"; done |
  sort -u |
  while read -r dir; do
    if compgen -G "$dir/*.go" >/dev/null; then printf './%s\n' "$dir"; fi
  done |
  paste -sd ' ' -
