# cliamp-plugin-gpodder-sync

A [cliamp](https://github.com/bjarneo/cliamp) plugin that syncs podcasts with
[gpodder.net](https://gpodder.net) (or any
[gPodder API 2](https://gpoddernet.readthedocs.io/en/latest/api/) compatible server).

It keeps your subscriptions and listening progress in sync across devices (for example AntennaPod
on Android and cliamp on desktop).

## Compatibility

This repo ships both plugin formats with the same plugin ID (`gpodder-sync`):

- **cliamp 3.0+**: `gpodder-sync.wasm` (WebAssembly plugin)
- **cliamp 2.5**: `gpodder-sync.lua` (Lua plugin)

## Features

- **Subscription sync** (two-way) via the gPodder API.
- **First-run adoption** of subscriptions from your other gpodder devices.
- **Episode position sync** (`play` actions with position/total) so you can resume across devices.
- **Unified resume** for streamed/downloaded episodes (local file paths map back to episode URLs).
- **Podcast source generation** (`~/.config/cliamp/playlists/podcasts.toml`) from synced feeds.
- **Download & play** episodes via `yt-dlp` (default) or `curl`.
- **Auto-sync** + periodic flush/position reporting.

## Installation

### cliamp 3.0+ (WASM, recommended)

```sh
cliamp plugins install sollymay/cliamp-plugin-gpodder-sync
cliamp setup gpodder-sync
```

If prompted, approve/trust the plugin. To re-approve after an update:

```sh
cliamp plugins trust gpodder-sync
```

The WASM plugin declares these permissions: `control`, `credentials`, `exec`, `fs`, `http`, `keymap`.

### cliamp 2.5 (Lua)

Copy `gpodder-sync.lua` into your cliamp plugins directory:

```sh
mkdir -p ~/.config/cliamp/plugins
curl -fsSL https://raw.githubusercontent.com/sollymay/cliamp-plugin-gpodder-sync/main/gpodder-sync.lua \
  -o ~/.config/cliamp/plugins/gpodder-sync.lua
```

Then trust and restart cliamp:

```sh
cliamp plugins trust --yes gpodder-sync
```

## Configuration

Configure via `cliamp setup gpodder-sync` (cliamp 3) or in `config.toml`:

```toml
[plugins.gpodder-sync]
username = "your-gpodder-username"
password = "your-gpodder-password"

# optional
# server              = "https://gpodder.net"   # or a self-hosted gPodder API 2 server
# device_id           = "cliamp-desktop"         # stable device identifier
# device_name         = "cliamp on desktop"
# auto_sync           = true
# sync_interval_secs  = 3600
# flush_interval_secs = 300
# position_sync_secs  = 30
# scrobble            = true                     # upload play/position actions
# download_dir        = "~/.local/share/cliamp/podcasts"
# downloader          = "yt-dlp"                 # "yt-dlp" (default) or "curl"
```

Notes:
- For cliamp 3 WASM, the password can be stored via setup credentials; `username`/other fields come from config.
- `download_dir` must be a path cliamp allows the plugin to write to. If the configured path is not writable/allowed, the WASM plugin falls back to the default download directory.

## Commands

Call commands from cliamp plugin commands/UI, or via CLI:

```sh
cliamp plugins call gpodder-sync status
cliamp plugins call gpodder-sync sync
```

Available commands:

| Command | Description |
|---|---|
| `login [user] [pass]` | Verify/store credentials and log in |
| `logout` | Clear stored credentials and local sync state |
| `status` | Show config/sync state |
| `sync` | Full two-way sync (subs + actions) and refresh podcast source |
| `adopt` | Import subscriptions from your other gpodder devices |
| `pull` / `push` | Subscription pull/push only |
| `subscriptions` | List synced feed URLs |
| `subscribe <url>` / `unsubscribe <url>` | Queue local subscription changes (then `sync`) |
| `feeds` | List feeds and enabled state |
| `feed on|off <url>` | Enable/disable a feed in the generated podcast source |
| `playlist` | Refresh feed metadata and rewrite `podcasts.toml` |
| `download [url]` | Download an episode (or current stream) and queue/play it locally |
| `downloads` | List downloaded files |
| `positions` | Show stored resume positions |

## Keybinds

Default keybinds (cliamp 3 / WASM and Lua plugin):

- `Alt+G` — sync now
- `Alt+P` — refresh podcast source (`podcasts.toml`)
- `Alt+D` — download & play current episode

> Note: `Ctrl+G` / `Ctrl+P` are reserved by cliamp 3, so the plugin uses `Alt+G` / `Alt+P`.

## How it works

- **Device**: registers a stable device ID (`cliamp-<hostname>` by default) with gpodder.
- **Subscriptions**: incremental sync using gpodder subscription API with `since` timestamps.
- **Episode actions**: uploads `play` actions (position/total) for known podcast episodes; local music files are ignored.
- **Resume**: stores per-episode positions locally and merges server actions (newest timestamp wins). Positions below 15s are not uploaded (and not resumed) to avoid overwriting another device’s real progress.
- **Downloads**: downloaded episode files are mapped back to the episode URL so progress stays unified.

## Notes

- gpodder.net/self-hosted server must be reachable from cliamp (cliamp HTTP blocks private/loopback addresses).
- `subscribe`/`unsubscribe` update local state; run `sync` to push to the server.
- Downloads require `yt-dlp` (default) or `curl` to be available/allowed by cliamp `exec` permissions.
- If downloads fail with a permission/path error, set `download_dir` to a writable location.

## Development

- Lua plugin (cliamp 2.5): `gpodder-sync.lua`
- WASM plugin source (cliamp 3.0+): `wasm/` (Go, ABI 1)

Build WASM:

```sh
cd wasm
cliamp plugins build .
```

Validate:

```sh
cliamp plugins check ./gpodder-sync.wasm
cliamp plugins test ./gpodder-sync.wasm
```

## License

MIT. See [LICENSE](LICENSE).
