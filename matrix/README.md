# Matrix

An MCP server, served through the host's MCP gateway as `matrix`, that reads
and sends Matrix messages as a linked account, including in end-to-end
encrypted rooms. It replaces the separate matrix-mcp deployment (with its
`device-session` and `sync-relay` sidecars) and the gateway's Matrix
connector. It needs a host with the CLIProxyAPI fork patch "plugin-mcp";
other hosts load the plugin but never expose its tools.

The Matrix client, E2EE and every tool are
[matrix-mcp](https://github.com/BierDav/matrix-mcp)'s Rust code, vendored
unmodified under `rust/vendor/` (see `NOTICE`) and built as a static library
with a small C API. The Go plugin links it with cgo. matrix-mcp's HTTP
server, OAuth resource server and MAS token introspection are left out,
because the gateway's keys authenticate callers.

## Tools

These are matrix-mcp's 64 tools, with the same names, input schemas,
descriptions and results the gateway exposed as `matrix__*`:

`whoami`, `verify_status`, `bootstrap_cross_signing`, `request_room_keys`,
`list_joined_rooms`, `list_recent_activity`, `get_unread_summary`,
`read_recent_messages`, `read_thread`, `read_reactions`, `search_messages`,
`list_threads_in_room`, `room_info`, `room_members`, `get_room_state`,
`get_space_hierarchy`, `get_event_receipts`, `get_user_receipts`,
`send_text_message`, `send_reaction`, `send_bulk`, `send_broadcast`,
`message_edit`, `message_forward`, `redact_message`, `mark_read`,
`send_file`, `send_file_bytes`, `send_contact`, `send_image_from_url`,
`send_video`, `send_audio`, `send_voice_message`, `send_tts_voice_message`,
`upload_media_from_url`, `download_attachment`, `room_create`,
`room_create_dm`, `join_room`, `leave_room`, `invite_user`, `invites_list`,
`invites_accept`, `invites_reject`, `room_kick`, `room_ban`, `room_unban`,
`room_pin_message`, `room_unpin_message`, `set_room_name`, `set_room_topic`,
`admin_get_power_levels`, `admin_set_power_level`, `users_get_profile`,
`me_set_displayname`, `me_set_avatar`, `get_presence`, `set_presence`,
`ignore_user`, `unignore_user`, `list_ignored_users`, `get_account_data`,
`set_account_data`, `set_audit_room`.

`send_file_bytes` accepts the gateway's upload refs (`gateway__upload_file`),
which the gateway expands for plugin servers as for any upstream.
`send_tts_voice_message` needs `tts_base_url` and `tts_bearer_token`.

## Accounts

Each account is a host credential `mcp-matrix-<user>.json`:

```json
{"type": "mcp-matrix", "homeserver": "https://matrix.example.org", "user_id": "@alice:example.org",
 "device_id": "MATRIXMCP-ABCD2345", "access_token": "…", "linked_at": "2026-12-22T10:00:00Z"}
```

The tools act as the account named by `user_id` in the configuration, or as
the most recently linked account. Accounts are read on every call, so linking or
removing one takes effect at once. The host checks each token with
`/account/whoami` every 12 hours, so a revoked token shows on its credential.

### Linking

Set `homeserver` and `public_base_url`, then add an `mcp-matrix` credential
in the dashboard. Its link opens the plugin's sign-in page
(`/v0/resource/plugins/cliproxyapi-matrix/connect`), the port of the
gateway's Matrix linking:

1. The plugin picks the device the login binds to: `device_id` from the
   configuration, else the device of the account already linked on that
   homeserver, else a new `MATRIXMCP-…` id. Relinking therefore keeps the
   device and its E2EE keys. To move the old gateway's link over, set
   `device_id` to its device (for example `MATRIXMCP-HJL7ZN6H`).
2. The page sends you through the homeserver's SSO login
   (`/_matrix/client/v3/login/sso/redirect`; with Matrix Authentication
   Service a compatibility login) and back with a login token.
3. The plugin exchanges the token at `/_matrix/client/v3/login` for an access
   token bound to that device, saves the credential and starts the device:
   its first sync and key upload run right away.

The previous session of the same user is logged out only when it used
another device. On the same device a logout would delete the device the new
login uses, keys included; that old session stays valid until you end it in
your account's session list.

### Encrypted rooms

A device reads encrypted rooms once it is cross-signed and holds the key
backup key. On the sign-in page, enter the account's Secret Storage recovery
key (or passphrase) before you sign in. After linking, the plugin waits until
the homeserver lists the device's keys, imports the cross-signing and key
backup keys with it (as matrix-mcp's `/setup` did) and restores room keys of
up to 200 encrypted rooms from key backup; the page shows the outcome. The
key travels in the same POST as the login token, to the host's OAuth callback
for that pending sign-in, and is never stored or put in a URL. Until then it
waits in that browser tab's session storage, because the login token
expires within seconds of the homeserver's redirect. Recovery is needed once
per device: the keys stay in the store. To do it later, sign in again with the
key (the device stays). `verify_status` reports the state.

## State

`state_dir` (default `~/.cli-proxy-api/matrix`) must be persistent and is
used by one process only (a lock file refuses a second one):

- `store/<sha256(user id)>/`: matrix-sdk's state and crypto stores (Olm and
  Megolm sessions, cross-signing keys), encrypted with a passphrase derived
  from the store pepper. `store/<…>.device` records the store's device; when
  an account comes back with another device, the old store is moved aside to
  `<…>.device-<old id>` rather than deleted.
- `store-pepper`: the generated pepper (mode 0600), unless `store_pepper` is
  configured. Losing it makes the stores unreadable.
- `sync-relay/`: which rooms a new device has yet to receive.

Run the plugin's Matrix account on one replica only: two processes driving one
device with separate stores break its encryption.

### Sync relay

The plugin puts the matrix-mcp deployment's sync relay in front of the
homeserver, on loopback, in process (`relay.go`). matrix-sdk gives each
request 60 seconds, and a homeserver like Palpo needs minutes for the initial
sync of an account in hundreds of rooms. The relay passes everything through
except `/sync`, and gives a new device its rooms in rolling windows built from
`/rooms/{id}/state` and `/messages`, sized to about 20 seconds and at least 15
seconds apart (`initial_sync: window`). Slow syncs finish in the background
and answer matrix-sdk's retry. `full` makes one initial sync with lazy-loaded
members instead; `pause` refuses initial syncs. Since the store persists, only
a new device needs this.

## Configuration

`plugins.configs.cliproxyapi-matrix`:

| Field | Default | |
|---|---|---|
| `homeserver` | | Client API base URL accounts sign in at. |
| `public_base_url` | | Origin the dashboard is opened on; the sign-in returns there. |
| `device_id` | | Device a sign-in binds to (see Linking). |
| `user_id` | | Account the tools act as when several are linked. |
| `state_dir` | `~/.cli-proxy-api/matrix` | Persistent state (see State). |
| `store_pepper` | generated | Secret (32+ characters) the store passphrases derive from. |
| `initial_sync` | `window` | `window`, `full` or `pause`. |
| `rate_limit_reads_per_min` | 180 | Read tool calls per minute. |
| `rate_limit_writes_per_min` | 30 | Write tool calls per minute. |
| `download_max_mb` | 5 | Largest attachment `download_attachment` returns. |
| `upload_max_mb` | 10 | Largest file the URL upload tools fetch. |
| `tts_base_url`, `tts_bearer_token` | | OpenAI-compatible TTS for `send_tts_voice_message`. |
| `log_filter` | `warn,cliproxyapi_matrix=info` | Log filter of the Rust library (stderr). |

The Matrix client talks to the homeserver directly (rustls with its own
roots), not through the host's proxy settings.

## Build

Needs Go with cgo, a C compiler, Rust (1.93 or later, with `cargo`) and
CMake (libopus is built from source and linked statically).

```sh
make test    # Rust library, its tests, then go test -race
make build   # dist/cliproxyapi-matrix.so
```

`make` builds `rust/` with `cargo build --release --locked` and copies
`libcliproxyapi_matrix.a` to `rust/lib/`. Go links it through `$CGO_LDFLAGS`,
which the Makefile sets: the go command refuses archives named in
`#cgo LDFLAGS` that carry LLVM bitcode, as Rust's prebuilt standard library
does. A plain `go build` or `go test` without that variable fails to link.

`rust/src/ffi.rs` documents the C API: one JSON request in, one JSON answer
out (`cpmx_call`, `cpmx_free`, `cpmx_shutdown`). `rust/vendor/update.sh`
moves the vendored matrix-mcp to another commit.
