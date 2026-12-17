# libtorrent-rasterbar Torrent Engine

Torsher uses a genuine libtorrent-rasterbar engine. The fork later replaced the
built-in anacrolix engine outright: libtorrent-rasterbar is the only backend,
the engine selector and saved `engine` setting are gone, and the old anacrolix
engine source has been removed. It does not impersonate another client or run a
separate qBittorrent application.

Status: implemented and shipped as the only engine.
The remaining parity gaps (move, library maintenance, magnet resolve, per-torrent
connection limits, bind interface) are listed at the end and surfaced to the user.

## 1. Discovery and feasibility gate
- [x] Map the internal engine HTTP contract and every consumer in `apps/server/src/services/engine/` and `engine/`.
- [x] Inventory engine-dependent behavior: add/restore/remove, file selection, streaming readers, piece windows, status/peers, limits, networking, private announces, and seeding obligations.
- [x] Prototype genuine libtorrent-rasterbar identity and announce acceptance using a real Rasterbar build; no peer ID/User-Agent override.
- [x] Compare a C ABI/CGo bridge with a bundled native worker: chose a CGO C ABI worker (`engine/rasterbar`, `cmd/torsher-engine-rasterbar`) behind the existing local HTTP API, sharing the session JSON and payload layout with the built-in engine.
- [x] Verify piece-deadline/prioritization behavior supports Torsher's play-start and seek windows (see `spike_test.go` and SPEC results).
- [x] Pin a supported Rasterbar version (2.0.16) and confirm amd64/arm64 build feasibility (static build; arm64 stage emulates the target arch) and license requirements (BSD-3-Clause COPYING shipped).

## 2. Backend and settings
- [x] Add a backend setting (`engine`) with `anacrolix` as the unchanged default and `rasterbar` as an optional choice; superseded: the fork now uses Rasterbar only and the selector is removed.
- [x] Add the engine selector to Torrent settings; persist the choice, show restart-required state, and apply it through the existing safe engine restart flow.
- [x] Select exactly one engine for a running Torsher instance; never silently fall back if the selected backend is unavailable.
- [x] Keep existing installs, saved torrents, user settings, API behavior, and storage paths backward-compatible (no migration; defaults fill missing keys).

## 3. Rasterbar implementation
- [x] Implement the internal engine contract for lifecycle, metadata (`.torrent`), file priorities, progress, peers, tracker errors, pause/resume, removal, completion, stats and settings.
- [x] Preserve file storage, piece verification, completion state, existing data reuse, and Torsher's path ownership safeguards (same paths/session keys; guarded-path fields preserved; delete confined to the downloads root).
- [x] Implement Range streaming with responsive piece priorities/deadlines, seek updates, concurrent-reader handling, cancellation, and playback teardown.
- [x] Delegate private-torrent announces to real libtorrent; the duplicate Torsher private announcer is not used by this backend.
- [x] Enforce private-torrent rules (single primary tracker, no DHT/PEX for private torrents, paused until admission) and report started/completed/stopped plus transfer counters (as far as libtorrent exposes them).
- [x] Preserve per-torrent seeding behavior: continued seeding after playback, `seed=false` pause when idle, uploaded/seeded counters flushed to the shared session.
- [x] Map networking controls: total rate/connection limits work; `--bind-interface` maps to libtorrent listen/outgoing interfaces. Per-torrent connection limits are session-wide in libtorrent (documented); the nftables guard stays with the built-in engine.
- [x] Storage moves with journal/rollback/restart recovery and recheck after the copy; library maintenance with a durable fence, identity-pinned staged unlink, cancel/reattach and finalize (Linux; other platforms fail closed).
- [x] Magnet metadata resolution via libtorrent metadata download, with private torrents rejected on policy.

## 4. Verification and release
- [x] Unit tests for backend selection, settings persistence/defaults, engine binary selection, restart snapshot, and response mapping.
- [x] Rasterbar integration tests with a local mock tracker and legal generated torrents: identity, private flag/admission, storage reuse, stream ranges, seek prioritization, restart recovery, delete.
- [x] Existing engine/API/storage suites pass unchanged against anacrolix (`go test ./...` without the `rasterbar` tag; server/web/i18n suites green).
- [x] Verify switching engines never deletes payloads or loses seed obligations in tests; the shared session keeps selection/pause/seed/uploaded; libtorrent rechecks on start.
- [x] FileList whitelist acceptance on the live container: all three private torrents report an accepted announce and a left-zero acknowledgement with the genuine `libtorrent/2.0.16.0` identity; no mirror-tracker announces, rate/seed counters continuing. No credentials are stored in source, tests or logs.
- [x] Document installation, supported platforms, restart behavior, limitations, and rollback in README/SPEC.

## Remaining before full parity claim
1. Per-torrent connection limits are session-wide in libtorrent; only `connsTotal` is applied. The nftables network guard only runs for the built-in engine.
2. Tracker error codes are mapped coarsely (`rejected`); refine when the tracker UI needs it.
3. Maintenance unlink is Linux-only; add the equivalent identity-pinned primitive for other platforms if the engine is packaged there.
