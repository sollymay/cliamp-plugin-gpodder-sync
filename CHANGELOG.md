# Changelog

## [1.0.0] - 2026-12-15

### Added

- **cliamp 3.0+ WebAssembly plugin** (`gpodder-sync.wasm`) with the same `gpodder-sync` plugin ID, commands, keybinds, config fields, and sync behavior as the Lua plugin.
- WASM build source in `wasm/` (Go, ABI 1) so the plugin can be rebuilt with `cliamp plugins build wasm`.

### Compatibility

- Keeps the original `gpodder-sync.lua` for cliamp 2.5 Lua plugin users.
- The WASM port keeps the same plugin ID so config and plugin data remain associated with `gpodder-sync`.
- Includes the merged sync fixes from 0.0.x: advance `actions_since` only on pulls, and skip position uploads below the resume threshold.

## [0.0.3] - 2026-08-15

### Fixed

- **Resume positions now sync on first `ctrl+g`.** `actions.pull` skipped the episode-action
  request whenever no baseline `actions_since` timestamp was stored yet, so the very first sync
  never downloaded your saved scrub positions from gpodder.net — resume-on-open had nothing to
  seek to until an action had been uploaded at least once. The first pull now uses `since=0` to
  fetch the full action history and establishes the baseline from the response.
- **Resume store keeps the most recent episodes.** With the first pull now returning the full
  history, the `STORE_LIMIT` prune could previously keep an arbitrary subset of episodes; it now
  keeps the 1000 most-recently-touched entries.

## [0.0.2] - 2026-08-14

### Fixed

- **HTTP timeouts no longer break sync.** `cliamp.http` raises a Lua error on transport
  failures (it caps requests at 5s), and `api.get`/`api.post` passed that straight through. A
  slow gpodder.net response could throw out of `actions.pull`, `actions.upload`, etc., and a
  throwing step in `engine.sync` left `syncing` stuck on `true` — every later sync then failed
  with "sync already in progress" until restart. All HTTP calls are now `pcall`-guarded (returning
  `status 0` on transport errors, handled like any non-200 response) and every sync step runs in
  its own `pcall`, so a failed step is reported but sync keeps running and the flag is always
  released.
- Queued play actions and resume positions continue to be retried on the next `sync` / flush
  timer, so nothing is lost on a timeout.
- **`sync` no longer crashes on device registration.** `pcall(device.register)` was assigning the
  boolean returned by `device.register` to the message variable, so `"device: " .. <boolean>`
  raised a concat error and `ctrl+g` reported `keybind ctrl+g error` instead of syncing. The
  result and message are now captured separately, and a failed registration marks the sync as
  failed rather than silently succeeding.

## [0.0.1] - 2026-08-10

Initial release of `cliamp-plugin-gpodder-sync`.

### Added

- **Sign in** to gpodder.net (or any gPodder API 2 compatible server) via `login` or
  `[plugins.gpodder-sync]` config.
- **Subscription sync** — incremental two-way sync of subscriptions with a `since` timestamp.
- **First-run adoption** — imports subscriptions from all of your devices on first sync.
- **Position sync** — `play` actions with position/total are uploaded every 30 seconds while
  playing and immediately on pause/stop, quit, and scrobble. Timeouts are queued and retried so
  positions are never lost.
- **Unified resume** — streamed, downloaded, and gpodder.net-synced playback share one position
  per episode. Opening an episode seeks to the stored spot (skipped near the start or end);
  server positions merge into the same store with newest-timestamp-wins.
- **Podcast source** — synced feeds exposed as a native `podcasts.toml` playlist, with per-feed
  enable/disable (`feed on|off`).
- **Download & play** — asynchronous episode download via `yt-dlp` or `curl`, with a persistent
  registry so re-requesting a downloaded episode plays the cached file.
- **Auto-sync** — background timers for subscription sync, queued-action retries, and live
  position reporting.
- **Commands** — `login`, `logout`, `sync`, `adopt`, `pull`, `push`, `subscriptions`,
  `subscribe`, `unsubscribe`, `feeds`, `feed on|off`, `playlist`, `download`, `downloads`,
  `positions`, `status`, `help`.

### Architecture

- Single-file plugin (cliamp loads plugins as one Lua file), organised as small namespaced
  modules: `util`, `store`, `config`, `auth`, `api`, `rss`, `device`, `subs`, `actions`,
  `metadata`, `playlist`, `download`, `playback`, `engine`, with cliamp wiring (commands, hooks,
  keybinds) at the end.
- Consistent `(ok, message)` return convention and `STORE_LIMIT` / `QUEUE_LIMIT` / `RESUME`
  tuning constants.
