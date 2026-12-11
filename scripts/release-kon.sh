#!/usr/bin/env bash
# Release the fork as <upstream version>-kon.<n>.
#
# The base is the upstream release this branch is actually synced to (the tag
# at the merge base with upstream), never a hand-typed number: after
# `git merge upstream/main` the next release is automatically
# `<new upstream>-kon.1`. Anything after the base is a fork build counter.
#
#   pnpm release:kon --dry-run   # show the plan, change nothing
#   pnpm release:kon             # commit, tag, push
#
# Extra arguments are passed through to bumpy.
set -euo pipefail

cd "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

upstream=${UPSTREAM_REMOTE:-origin}
branch=${UPSTREAM_BRANCH:-main}

git fetch --quiet "$upstream"
merge_base=$(git merge-base HEAD "$upstream/$branch")

# Upstream version we are synced to — not the tip of upstream/main, which may
# hold commits this branch has not merged yet
if ! base=$(git describe --tags --abbrev=0 "$merge_base" 2>/dev/null); then
  echo "No upstream tag reachable from $upstream/$branch: nothing to anchor the version to" >&2
  exit 1
fi
base=${base#v}

last=$(git tag -l "v${base}-kon.*" \
  | sed -nE "s|^v${base//./\\.}-kon\.([0-9]+)\$|\1|p" \
  | sort -n | tail -1)
version="${base}-kon.$(( ${last:-0} + 1 ))"

bumpy=./node_modules/.bin/bumpy
if [ ! -x "$bumpy" ]; then
  echo "bumpy is not installed: run pnpm install first" >&2
  exit 1
fi

echo "Upstream base: $base ($upstream/$branch at $(git rev-parse --short "$merge_base"))"
echo "Fork release:  $version"

exec "$bumpy" release '@torsher/server' --type custom --custom "$version" "$@"
