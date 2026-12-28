# cliamp-plugin-listenbrainz

A [cliamp](https://github.com/bjarneo/cliamp) 3 plugin that scrobbles playback
to [ListenBrainz](https://listenbrainz.org). Written in Go and shipped as a
single WebAssembly file.

It sends now-playing updates, timestamps each listen from when the track
started, queues listens offline and retries them with backoff, and supports
live radio streams with changing ICY metadata.

## Requirements

- cliamp 3.x
- a ListenBrainz account and personal API token
  (<https://listenbrainz.org/settings/>)
- `curl` allowed for plugins (`exec` permission)

## Install

```sh
cliamp plugins install codefriendly/cliamp-plugin-listenbrainz
cliamp setup listenbrainz
```

Enter the ListenBrainz API token in the setup form. The token is stored in
cliamp's plugin credential store. A username is optional; it enables stats and
pinning.

`curl` must be allowed in `~/.config/cliamp/config.toml`:

```toml
[plugins]
allowed_binaries = "curl"
```

Without `curl` allowed, the plugin logs `curl unavailable via cliamp.exec`
and buffers scrobbles until you add it and restart cliamp.

Alternatively the token and username can be set from the config file; the
plugin reads `token` from the credential store first and falls back to
`[plugins.listenbrainz]`.

## Permissions and settings

Permissions requested by the plugin:

- `http` — the `test` command submits a playing-now listen
- `exec` — runs `curl` (must be allowed via `allowed_binaries`)
- `keymap` — registers `alt+h`, `#` and `&`
- `credentials` — stores the `token` secret

Settings (`cliamp setup listenbrainz` or `[plugins.listenbrainz]`):

- `token` — ListenBrainz API token (secret, stored in the credential store)
- `username` — ListenBrainz username (optional; enables stats and pinning)

## Keys

| Key     | Action                                   |
|---------|------------------------------------------|
| `alt+h` | Love or unlove the current track         |
| `#`     | Pin or unpin the current track           |
| `&`     | Cycle mode: normal, silent, off          |

## Commands

Run while cliamp is running:

```sh
cliamp plugins call listenbrainz status
cliamp plugins call listenbrainz test
```

`status` reports mode, config state, queue length, pending now-playing track
and the current track. `test` submits a playing-now update with the current
track to verify the token.

## How it works

- Playback events never block on the network. They write scrobbles and
  now-playing intents to the plugin's store, and a background worker flushes
  them every 60 seconds or immediately after a playback change.
- HTTP runs in `curl` subprocesses through cliamp's `exec` API, so a slow or
  unreachable ListenBrainz cannot trip cliamp's 5-second hook deadline.
- Listens are sent one at a time (`single`) or batched (`import`) when queued,
  and failed submissions stay queued with exponential backoff (up to 120 s).
- For live streams, each ICY artist/title change is tracked as its own song
  and scrobbled after 30 seconds of playback.
- Now playing is cleared when playback stops; pausing keeps it.

## Development

```sh
go test ./...
cliamp plugins build .
cliamp plugins check listenbrainz.wasm
cliamp plugins test listenbrainz.wasm
```

`go test ./...` runs the unit tests against a fake host; they do not touch the
network.

## Credits

Inspired by the original Lua cliamp ListenBrainz plugin by
[geokkjer](https://github.com/geokkjer/cliamp-plugin-listenbrainz).

## License

[MIT](LICENSE)
