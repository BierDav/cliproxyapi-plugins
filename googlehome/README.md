# Google Home plugin

Serves the user's Google Home devices as MCP tools through the CLIProxyAPI MCP
gateway, as the server `googlehome` (tools `googlehome__<tool>`). It replaces
the gateway's `ghome mcp` stdio upstream: the same tools, from the same Rust
code, linked into the plugin.

It needs a host with the fork patch "plugin-mcp" (BierDav/CLIProxyAPI,
`docs/mcp-gateway.md`, "Plugin servers"). Other hosts load it but never expose
its tools.

The tools speak to the Google Home app's private API (Foyer), which Google can
change or close at any time. Google's own Home MCP server needs a Google Home
Premium Advanced subscription; this does not.

## Tools

| Tool | Does |
| --- | --- |
| `ghome_devices` | Lists the devices (name, kind, room, online, what the tools can change), filtered by `name` and `room`, paged with `limit` and `cursor`. Reads only. |
| `ghome_device_state` | One device's state: power, brightness, color temperature, color, lock state. Reads only. |
| `ghome_device_set` | Sets one light, outlet or switch, named in full: power, brightness, color temperature or color. Reads the state back and says whether it shows the change. |
| `ghome_room_lights` | The same for the lights of one room, named in full. |

The writes carry `anthropic/requiresUserInteraction`, so clients ask the user
before every call. They change only lights, outlets and switches; locks,
doors, thermostats, speakers and routines are out of reach. Names, schemas and
results are those of `ghome mcp` (google-home-cli 0.10.0 with the gateway's
patch), except that a missing or rejected account asks the user to link one on
the dashboard instead of running `ghome auth login`.

Each call reads the linked account from the host, so linking or removing one
takes effect on the next call. The home graph (devices and rooms) is kept for
30 minutes per account, so a device renamed or added in Google Home reaches
the tools within that time. A write reads the state back after 0.7 s, 1.5 s
and 4.5 s at most; every Google request gives up after 15 s.

## Accounts

A linked account is a host credential `mcp-googlehome-<email>.json`:

```json
{
  "type": "mcp-googlehome",
  "email": "you@gmail.com",
  "master_token": "aas_et/…",
  "android_id": "0123456789abcdef",
  "linked_at": "2026-12-22T10:00:00Z"
}
```

`android_id` is the Android device id the master token was minted for: Google
mints the hour-long bearer only with the same id. An optional `home` (a home's
id or name) limits the tools to that home when the account has several, as
`ghome config set home` did. With several accounts linked, the tools act as
the one linked last.

### Linking

Add a credential of the provider **Google Home** on the dashboard. It opens
the plugin's sign-in page (`/v0/resource/plugins/cliproxyapi-googlehome/connect`):

1. Sign in at `https://accounts.google.com/EmbeddedSetup` with the account
   that owns the home and click *I agree* (the page then looks stuck).
2. Copy the `oauth_token` cookie (`oauth2_4/…`) from the browser's developer
   tools and paste it with the account's email.

The plugin exchanges the token for a master token on a new Android id, checks
it by reading the home graph, and saves the account. To move an account from
`ghome` or the gateway's `GHOME_MASTER_TOKEN`, paste the master token
(`aas_et/…`) instead, with its `android_id` (`GHOME_ANDROID_ID`, or
`android_id` in ghome's `config.json`).

A master token acts as the whole Google account until the account's password
changes or the device is removed at myaccount.google.com. The host checks it
once a day, so a revoked token shows on its credential.

## Configuration

`plugins.configs.cliproxyapi-googlehome`:

| Key | Meaning |
| --- | --- |
| `public_base_url` | Origin the dashboard is opened on (for example `https://ai.example.com`). Without it the sign-in link is a path on the dashboard's own origin. |

## Build

The Rust code in `ghome/` (vendored from google-home-cli, see
`ghome/NOTICE.md`) builds as a static library with a small C API (JSON in and
out, the account passed per call; `ghome/src/lib.rs`). The Go shell
(`ghome.go`) links it with cgo and serves its tools with
`framework/mcpserver`.

Requirements: Go (the version in `go.mod`), a C toolchain for cgo, and Rust
1.89 or newer with `rustfmt` and `clippy`. Cargo fetches crates.io and the
pinned `piekstra/cli-common` commit, so the build needs network access the
first time.

```sh
make test    # cargo fmt --check, clippy, cargo test, go vet, go test -race
make build   # dist/cliproxyapi-googlehome.so
```

Build through the Makefile: it builds the Rust library first and passes it to
the Go linker in `CGO_LDFLAGS`, because the go command refuses an archive with
LLVM bitcode (which Rust's standard library objects carry) named in a `#cgo`
directive. A plain `go test ./...` from the repository root cannot link this
package.

The tests use stub servers for Google's auth endpoint and Foyer and a fake
host; nothing reaches Google.
