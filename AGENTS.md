# AGENTS.md

Fork-only notes for `konkentrate/torsher` (upstream: `torsher-app/torsher`).
Upstream keeps its own conventions; this file only describes what the fork adds
on top of them.

## Remotes and intent

- `origin` — upstream `torsher-app/torsher`. Never push here.
- `fork` — `konkentrate/torsher`, the fork. `main` tracks `fork/main`.
- Upstream sync is `git merge origin/main` on `main`, nothing else.
- Images are published as `ghcr.io/konkentrate/torsher`; deployments track the
  `beta` tag because `-kon` versions never move `latest` (see below).

## Product version

The single source of truth is `apps/server/package.json` → `version`. The
release tag is `v{version}`, and CI fails when a tag and the package version
disagree.

Fork scheme: **`2.0.0-kon.<n>`**, starting with `2.0.0-kon.1`.

- The `2.x` prefix intentionally sorts above every previously published `1.x`
  upstream and legacy fork version.
- `<n>` is a fork-wide counter that increments on every release and never
  resets when upstream changes.
- Fork versions no longer mirror upstream's major/minor/patch; the product
  version is a monotonic fork line so container and Android updates sort above
  the historical releases.

### Releasing

```bash
pnpm release:kon --dry-run   # show base, next version, files to change
pnpm release:kon             # commit, annotate tag, push
```

`scripts/release-kon.sh` increments the highest `v2.0.0-kon.<n>` tag, then
calls bumpy with `--type custom`. **Never run a plain `pnpm release`**: the
`conventional` bump type (`bumpy release`) computes the next version from the
commit log and silently drops the `-kon` suffix.

Pushing the tag starts `.github/workflows/release.yml`, which publishes the
image, the Android APK and the GitHub release.

### Legacy tags

All existing `v1.*` fork tags, including the earlier `v1.11.0-kon.1` through
`v1.11.0-kon.3` line, remain published — never delete or re-tag a released
version. The new `v2.0.0-kon.N` line sorts above every one of them under
SemVer:

- containers: harmless, `:beta` plus `io.containers.autoupdate=registry` pulls
  whatever the tag points at;
- Android: handled by `versionCodeOf` below;
- the update panel: `-kon` versions parse as prereleases, so the panel's
  `stable` channel never offers them (deployments use `beta`).


## Torrent engine

The fork ships libtorrent-rasterbar as the only torrent engine. The old
anacrolix engine source is gone; `engine/` builds the single `torsher-engine`
binary (Go + CGO, libtorrent-rasterbar 2.0.16) and the production Dockerfile
copies only that binary to `/usr/local/bin/torsher-engine`. There is no engine
selector or persisted `engine` setting; old saved values are ignored.
`ENGINE_PATH` still overrides the engine binary, while
`ENGINE_RASTERBAR_PATH` no longer exists. The `--network-guard` helper mode used
by the `torsher-network-guard` container is part of the same binary.

For local development, `Containerfile` provides Node 24.21, Go 1.24, ffmpeg and
the libtorrent toolchain; run checks in a throwaway rootless Podman container
with `--userns=keep-id --group-add keep-groups` so permission tests and the
mounted workspace behave as the `agent` user.

## Android version code

`apps/tv-shell-android/app/build.gradle.kts` folds the fork counter into
`versionCode` (`major*10_000_000 + minor*100_000 + patch*1_000 + kon`) because
the fork counter distinguishes releases, and Android installs an update only
with a higher code. Keep that formula in step with the monotonic
`2.0.0-kon.<n>` scheme.

## CI rules for `-kon` versions

`.github/workflows/release.yml` computes a `fork` output: `-kon` and `-kon.*`
are stable (`prerelease=false`, signed APK), non-fork pre-releases are
`prerelease=true`. Fork builds skip the webOS job (`ares-package` accepts only
`N.N.N`) and the site deploy.

## Known upstream-side quirks

- `apps/server/src/services/updates/` defaults `TORSHER_SOURCE_URL` to
  `https://github.com/torsher-app/torsher`, so the panel polls upstream unless
  the container sets `TORSHER_SOURCE_URL=https://github.com/konkentrate/torsher`.
- `latestRelease()` treats any prerelease component as a prerelease, so `-kon`
  versions only ever surface on the `beta` channel.
