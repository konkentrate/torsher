# libtorrent-rasterbar Engine: Specification

> **Fork status:** implemented as the only torrent engine. The optional selector
> and the built-in anacrolix backend were removed; the sections below preserve
> the design and parity notes from the original optional-backend work.

## Goal

Add libtorrent-rasterbar as an optional torrent backend for Torsher. The built-in anacrolix backend remains the default. A user selects the backend in **Settings → Torrent**; the rest of Torsher's user experience, torrent lifecycle, storage, playback, and seeding behavior should remain unchanged.

The Rasterbar backend must use libtorrent-rasterbar itself and its genuine client identity. It must not forge qBittorrent, Transmission, or another client's peer ID or User-Agent. It must not require a separate qBittorrent application or Web UI.

## User-facing contract

- Add one global engine selector to Torrent settings: **Built-in (anacrolix)** and **Libtorrent (Rasterbar)**.
- Existing installations default to **Built-in (anacrolix)** without a migration prompt or behavior change.
- Persist the selection across restarts and upgrades.
- Changing the selection uses Torsher's existing restart-required flow. Show the normal restart notice and pause/resume playback as today.
- Show a clear unavailable/error state if the selected engine cannot start. Never silently run a different engine from the one selected.
- Do not expose implementation-only controls, qBittorrent settings, or tracker credentials in the user-facing selector.

## Architecture requirements

Torsher's Node server supervises a bundled Go engine and consumes its private loopback HTTP API. The current Go engine uses anacrolix/torrent and contains Torsher-specific storage, streaming, private-tracker, and seeding logic.

Before selecting an implementation approach, map the complete internal API and all engine call sites. Preserve the Node-facing engine contract, routes, response shapes, failure semantics, and supervisor health/restart behavior. The implementation may use a C ABI/CGo bridge inside the Go engine or a bundled native worker behind the existing local API, but it must be a component of the Torsher deployment—not an external torrent-management application. Choose one approach only after a prototype proves the streaming and lifecycle requirements.

Pin the Rasterbar version. Build and package it reproducibly for every supported Torsher architecture. Document the native dependencies and comply with applicable licenses. A missing library or unsupported platform must produce a useful engine-unavailable state, not a fallback to anacrolix.

## Behavioral parity

### Torrent lifecycle and data

- Add torrents from the same metainfo sources and preserve the private flag, info hash, selected files, storage paths, and Torsher ownership safeguards.
- Restore torrents after engine or container restart; keep existing payload data and recheck it as needed without deleting or duplicating files.
- Preserve pause/resume, remove-with/without-data, queue/limits, file selection, completion verification, statistics, peer state, and failure reporting as observed by the current UI/API.
- Switching engines must not discard saved torrents, downloaded bytes, library data, or outstanding seed obligations. Define and test state handoff/recheck behavior.

### Playback and streaming

- Retain Torsher's authenticated media/range streaming path; devices must not connect directly to the torrent engine.
- Prioritize pieces around the active read position and move priorities when playback seeks, using Rasterbar's deadline/priority mechanisms.
- Preserve startup buffering, cancellation when readers close, concurrent readers, file boundaries, partial-file reads, and hash verification.
- Establish and document measurable acceptance thresholds for play-start and seek latency against the current backend. If Rasterbar cannot provide equivalent behavior, identify the limitation before enabling the selector in a release.

### Private trackers and seeding

- For private torrents, announce through the selected engine exactly once. Disable Torsher's custom private announcer for torrents owned by Rasterbar to prevent duplicate sessions.
- Use Rasterbar's real client identity and standard announce behavior. Do not copy an allowed client's identity string into another implementation.
- Preserve private-torrent restrictions: no DHT, PEX, web seeds, or extra trackers unless explicitly permitted by the metainfo and current Torsher policy.
- Preserve started/completed/stopped events, uploaded/downloaded/left counters, tracker status, seed-ratio/time obligations, and continued seeding after playback stops.
- Verify the actual Rasterbar announce against FileList's whitelist using an authorized test account, without committing announce URLs, passkeys, cookies, account data, or credentials to source, tests, fixtures, or logs. A whitelist entry is not considered proven until the tracker accepts the genuine Rasterbar client.

### Settings and networking

Map every engine-facing Torrent setting to Rasterbar or document a deliberate incompatibility: listen port, interface/network binding and guard, encryption, DHT/PEX policy, upload/download limits, connection limits, and UPnP behavior. Keep current defaults and private-torrent safety rules.

## Test requirements

- Unit-test backend selection, settings persistence/defaults, engine startup failures, response mapping, and restart behavior.
- Use a local mock tracker and legal test torrents for deterministic lifecycle, tracker-event, and private-flag tests.
- Test storage reuse, hash checks, file selection, partial data, streaming ranges, seek reprioritization, reader cancellation, and restart recovery.
- Run the existing suite unchanged against anacrolix; add explicit Rasterbar integration coverage for each preserved behavior.
- Keep all credentials and announce secrets out of logs and tests. Diagnostic logs may include sanitized tracker errors only.

## Non-goals

- Replacing the default anacrolix backend.
- Adding qBittorrent, Transmission, or Deluge as required services.
- Spoofing a whitelisted client identity.
- Changing the user-facing playback flow, indexer configuration, or library organization.
- Weakening private-torrent or seeding safeguards to accommodate backend differences.

## Acceptance criteria

1. A user can select either engine in Torrent settings; an existing installation stays on anacrolix unless changed.
2. Both engines satisfy the same server API and Torsher workflows, including add/restore, download, play, seek, pause/resume, keep/import, and seeding obligations.
3. A genuine Rasterbar build is accepted by FileList's whitelist in a controlled test; no identity spoofing is used.
4. Private torrents remain private and are announced once; no prohibited peer-discovery/source mechanism is enabled.
5. Backend switching and rollback preserve torrent data and obligations; unavailable selected engines fail visibly and do not silently fall back.
6. The implementation builds and passes tests on every supported architecture, and documented limitations do not contradict the user-facing parity promise.

## Implementation notes (architecture decided after the spike)

Pinned library: **libtorrent-rasterbar 2.0.16**, built from the upstream release
tarball as a static library (`BUILD_SHARED_LIBS=OFF`, deprecated functions on), then
linked with CGO into a second engine binary, `torsher-engine-rasterbar`. The Node
supervisor picks the binary from the persisted `engine` setting: no fallback, and a
missing binary surfaces the existing `not_installed` state.

The worker keeps Torsher's loopback HTTP contract and the on-disk session format
(`<data>/torrents/<hash>.torrent` + `.json`, same JSON keys, including move/guarded
fields it must preserve). Payloads use the same paths as the anacrolix engine
(`<dir>/<name>/<path>`, single-file `<dir>/<name>`), so switching reuses data and
libtorrent rechecks it. Private announces are libtorrent's own; Torsher's custom
private announcer is not used by this backend. Torrents that require admission are
added to libtorrent in the paused state, so no tracker sees them before admission.

### Spike results (2026-11-28, amd64, local mock tracker)

| Check | Result |
|---|---|
| Identity | libtorrent peer ID (`-LT…`) and `User-Agent: libtorrent/2.0.16.0` observed at the tracker; no override |
| Private torrent | `is_private` reported, one `started` announce per session, only the primary tracker, no duplicate announcer |
| Storage reuse | pre-filled 4 MiB payload: `total_done` complete with < 128 KiB re-downloaded |
| Piece deadlines | under a 1 MiB/s seeder, a 48 MiB-offset deadline window completed in ~1.5 s while the file start was still missing |
| Seek via HTTP Range | 64 KiB range at 36 MiB served in ~3.5 s, bytes identical to the source |
| Restart | paused state and payload reused after a new engine process starts |
| Move / maintenance (integration tests) | payload moved and reopened, foreign destinations refused, interrupted move rolled back, detach/unlink/finalize, staged-file cancel restore, interrupted prepare resumed, reattach recovery after restart |
| Live FileList (2026-11-28) | three private torrents accepted at `reactor.filelist.io` with the genuine `libtorrent/2.0.16.0` identity, `accepted` + left-zero markers, no mirror-tracker announces, uploads continuing |

Notes that shaped the design: `set_piece_deadline` alone does not outrank already
queued pieces — the window must also raise piece priority; file checking resets piece
priorities, so the window is re-applied every second; the default peer request queue
is deep enough to delay a seek, so it is shortened (`max_out_request_queue=100`,
`request_queue_time=1`); pieces of files at priority 0 go to a hidden `.parts`
directory, so a streamed file gets priority 1 while readers are open; `piece_priority`
readback confirms the window is applied.

### Deliberate incompatibilities

- Storage moves copy the payload with the same session journal
  (`movingTo`/`placed`/`movedFrom`), rollback and restart recovery, then reopen
  the torrent at the target. libtorrent has no completion-preserving storage move,
  so the target is rechecked instead of carrying piece completion over.
- Library maintenance implements the durable fence protocol in
  `<data>/maintenance/<id>.json`: identity-pinned manifest validation, synchronous
  detach, staged unlink with per-index `staged`/`removed` results, cancel with
  stage restore and reattach, finalize, inventory, and source-file previews.
  Identity-pinned unlink is implemented on Linux; other platforms fail closed.
- Magnet metadata resolution works for public torrents. A private torrent is
  rejected once its metadata arrives (Torsher policy: private torrents need a
  metainfo file); libtorrent does not fetch metadata for private torrents, so an
  unknown private magnet can end in a timeout instead of an immediate rejection.
- Per-torrent connection limits are session-wide in libtorrent: only the total
  connection and rate limits are applied. `--bind-interface` is mapped to
  libtorrent `listen_interfaces`/`outgoing_interfaces`; the nftables network guard
  helper is still only run by the built-in engine.
- `seed=false` pauses a completed torrent when no reader is active; playback resumes
  it. Ratio/time accounting stays in the Node seeding service, which is unchanged.

These limitations are visible in the engine selector text and the README; they are
the remaining work before claiming full behavioral parity.
