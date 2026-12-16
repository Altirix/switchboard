#!/usr/bin/env bash
# Commits the badge files in a folder to the badges branch and pushes it (docs/developer-guide.md, section 10).
# Run by .github/workflows/badges.yml. Creates the branch, with no history, the first time. Other badge files on the
# branch stay. A CI run and a release run can publish at the same time, so a rejected push starts again.
# Usage: ci/publish-badges.sh <dir of badge files>
# Needs GH_TOKEN (contents: write) and GITHUB_REPOSITORY.
set -euo pipefail

src=$(cd "$1" && pwd)
branch=$(jq -r .branch "$(dirname "$0")/badges.json")
if ! compgen -G "$src/*.json" > /dev/null; then
  echo "No badge files in $src." >&2
  exit 0
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
git -C "$work" init -q
git -C "$work" remote add origin "https://x-access-token:${GH_TOKEN}@github.com/${GITHUB_REPOSITORY}.git"
git -C "$work" config user.name 'github-actions[bot]'
git -C "$work" config user.email '41898282+github-actions[bot]@users.noreply.github.com'

for attempt in 1 2 3 4; do
  if git -C "$work" fetch -q --depth 1 origin "$branch" 2> /dev/null; then
    git -C "$work" checkout -q -B "$branch" FETCH_HEAD
  else
    git -C "$work" checkout -q --orphan "$branch"
  fi
  cp "$src"/*.json "$work"/
  git -C "$work" add -- '*.json'
  if git -C "$work" diff --cached --quiet; then
    echo 'The badges have not changed.'
    exit 0
  fi
  git -C "$work" commit -q -m "Badges from ${GITHUB_WORKFLOW:-a run} at ${GITHUB_SHA:-HEAD}"
  if git -C "$work" push -q origin "HEAD:$branch"; then
    echo "Published to the $branch branch."
    exit 0
  fi
  echo "Push $attempt was rejected; trying again." >&2
  sleep $((attempt * 5))
done
echo "Could not push the $branch branch." >&2
exit 1
