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

Fork scheme: **`<upstream version>-kon.<n>`**, e.g. `1.11.0-kon.3`.

- The base is the upstream release the branch is actually synced to — the tag
  at `git merge-base HEAD origin/main`, never a hand-typed number. After
  merging upstream `v1.12.0`, the fork's next release is `1.12.0-kon.1`.
- `<n>` counts fork releases on that same upstream base: `1.11.0-kon.1`,
  `1.11.0-kon.2`, … It resets to `1` when the upstream base moves.
- Fork releases never invent their own major/minor/patch. A fork-only feature
  or fix does not consume an upstream version number.

### Releasing

```bash
pnpm release:kon --dry-run   # show base, next version, files to change
pnpm release:kon             # commit, annotate tag, push
```

`scripts/release-kon.sh` derives the base and counter from git, then calls
bumpy with `--type custom`. **Never run a plain `pnpm release`**: the
`conventional` bump type (`bumpy release`) computes the next version from the
commit log and silently drops the `-kon` suffix (`1.11.0-kon` → `1.12.0`).

Pushing the tag starts `.github/workflows/release.yml`, which publishes the
image, the Android APK and the GitHub release.

### Legacy tags

`v1.11.0-kon`, `v1.11.1-kon` … `v1.16.0-kon` predate this scheme; the fork
line restarts at `v1.11.0-kon.1`. They stay published — never delete or re-tag
a released version. Because semver sorts every `1.11.x-kon.*` below
`1.16.0-kon`, anything ordered by semver alone treats the new line as older:

- containers: harmless, `:beta` plus `io.containers.autoupdate=registry` pulls
  whatever the tag points at;
- Android: handled by `versionCodeOf` below;
- the update panel: `-kon` versions parse as prereleases, so the panel's
  `stable` channel never offers them (deployments use `beta`).

## Android version code

`apps/tv-shell-android/app/build.gradle.kts` folds the fork counter into
`versionCode` (`major*10_000_000 + minor*100_000 + patch*1_000 + kon`) because
the version alone stops growing while the upstream base is unchanged, and
Android installs an update only over a higher code. Keep that formula in step
with the `<upstream>-kon.<n>` scheme.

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
