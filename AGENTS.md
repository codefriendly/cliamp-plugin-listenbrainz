# AGENTS.md

Guidelines for agents and contributors working on this repository.

## What this is

A cliamp 3 WebAssembly plugin (Go, ABI 1) that scrobbles playback to
ListenBrainz. Plugin ID is `listenbrainz`. The installer expects the built
`listenbrainz.wasm` at the repository root, and releases are tagged `vX.Y.Z`.

## Read first

Upstream cliamp documentation is the reference for the manifest, events, host
calls and limits:

- https://github.com/bjarneo/cliamp/blob/main/docs/plugin-development.md
- https://github.com/bjarneo/cliamp/blob/main/docs/plugins.md
- https://github.com/bjarneo/cliamp/blob/main/internal/pluginservice/api.md

The Go guest SDK is vendored in `sdk/plugin_wasip1.go`. Do not change it
without checking upstream.

## Build and test

```sh
go test ./...                     # unit tests against a fake host, no network
cliamp plugins build .            # writes listenbrainz.wasm
cliamp plugins check listenbrainz.wasm
cliamp plugins test listenbrainz.wasm
cliamp plugins install ./listenbrainz.wasm --yes
cliamp plugins reload listenbrainz
```

Live checks need a running cliamp and a track playing:

```sh
cliamp plugins call listenbrainz status
cliamp plugins call listenbrainz test
cliamp plugins logs listenbrainz
```

Restart cliamp after changing `plugin.json` or configuration. `plugins reload`
only replaces code.

## Invariants

- Hooks get 5 seconds and host `http.get`/`http.post` also time out at 5
  seconds. Never do network work in a playback event hook. Events write
  intents to the plugin store and return; the background worker sends them via
  `exec.run` + `curl` (`exec.stdout`/`exec.exit` callbacks are not bound by
  the hook deadline). Commands get 5 minutes, so `test` uses host `http.post`.
- Keep state that must survive an instance restart in `store.get`/`store.set`.
  A timed-out or panicking callback closes the Wasm instance and its variables
  are lost.
- `events` in `plugin.json` is validated against a whitelist that does not
  include `timer` or `exec.*`. Omit them from `events`; the host still
  delivers them to the handler.
- Plugin keys must not collide with cliamp core keys. Current keys:
  `alt+h` (love), `#` (pin), `&` (mode). `*` is reserved by core.
- Permissions declared: `http` (`test`), `exec` (curl), `keymap`, `credentials`.
  The token is a `secret` field and lives in the credential store; the plugin
  falls back to `[plugins.listenbrainz] token` in config. `curl` must be in
  `[plugins] allowed_binaries` in the user's config.
- Never log the token.
- Bump the version in both `plugin.json` and `pluginVersion` in `plugin.go`
  together. Commit the rebuilt `listenbrainz.wasm` and tag releases `vX.Y.Z`.
- Store keys currently used: `queue`, `now_playing`, `clear_now_playing`,
  `last_now_playing_key`, `msid`, `counts`, `loved`, `scrobbled`,
  `backoff_until`, `backoff_attempts`. Changing their shape should preserve
  existing data where reasonable.

## Layout

- `plugin.go` — all plugin logic, testable without Wasm.
- `main_wasip1.go` — Wasm entry point wiring `newPlugin(cliamp.Call).handle`.
- `plugin_test.go` — fake-host unit tests (scrobble/queue/now-playing/stream/love).
- `plugin.json` — manifest and settings fields.
- `sdk/` — vendored Go Wasm SDK.
- `README.md` — user docs; keep permissions and settings in sync with
  `plugin.json`.

## License and credits

MIT, see `LICENSE`. Keep the "Inspired by" credit in `README.md`; do not add
other copyright holders to `LICENSE`.
