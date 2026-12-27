#!/usr/bin/env bash
# Release the fork on its monotonic 2.0.0-kon.<n> version line.
#
# The 2.x prefix sorts above all previously published 1.x upstream and legacy
# fork tags. The fork counter never resets when upstream changes.
#
#   pnpm release:kon --dry-run   # show the plan, change nothing
#   pnpm release:kon             # commit, annotate tag, push
#
# Extra arguments are passed through to bumpy.
set -euo pipefail

cd "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

base=2.0.0
last=$(git tag -l "v${base}-kon.*" \
  | sed -nE "s|^v${base//./\\.}-kon\\.([0-9]+)\\$|\\1|p" \
  | sort -n | tail -1)
version="${base}-kon.$(( ${last:-0} + 1 ))"

bumpy=./node_modules/.bin/bumpy
if [ ! -x "$bumpy" ]; then
  echo "bumpy is not installed: run pnpm install first" >&2
  exit 1
fi

echo "Fork version line: $base-kon.N"
echo "Fork release:     $version"

exec "$bumpy" release '@torsher/server' --type custom --custom "$version" "$@"
