# CLIProxyAPI plugins

Native C-ABI provider plugins for the official
[CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) v8.0.48 host. The
repository is one Go module; each plugin has its own directory and README, and
all of them are built on the shared framework:

| Directory | Library | Provider |
| --- | --- | --- |
| [`jetbrains/`](jetbrains) | `cliproxyapi-jetbrains.so` | JetBrains AI |
| [`make/`](make) | `cliproxyapi-make.so` | Make AI Agents |
| [`gemini-free/`](gemini-free) | `cliproxyapi-gemini-free.so` | Gemini Developer API Free tier, with speech to text |
| [`claude-voice/`](claude-voice) | `cliproxyapi-claude-voice.so` | Speech to text with Claude's dictation, on the host's Claude accounts |
| [`github-actions/`](github-actions) | `cliproxyapi-github-actions.so` | GitHub personal access tokens for GitHub Actions, added from the dashboard, with each account's Actions minutes |
| [`library/`](library) | `cliproxyapi-library.so` | MCP server: search library sources (Z-Library) and download documents |
| [`maps/`](maps) | `cliproxyapi-maps.so` | MCP server `maps`: questions about places and routes, answered from Google Maps |
| [`oebb/`](oebb) | `cliproxyapi-oebb.so` | MCP server `oebb`: public transport stops and connections in Austria, from the ÖBB timetable |
| [`moodle/`](moodle) | `cliproxyapi-moodle.so` | MCP server `moodle`: courses, assignments and updates of linked Moodle sites |
| [`hub/`](hub) | `cliproxyapi-hub.so` | MCP server `hub`: contacts, mail changes and Moodle submissions across the linked Google, mail and Moodle accounts |
| [`mail/`](mail) | `cliproxyapi-mail.so` | MCP server `mail`: IMAP and JMAP mailboxes, linked from the dashboard |
| [`google/`](google) | `cliproxyapi-google.so` | MCP server `google`: Gmail, Calendar, Tasks and Contacts of a linked Google account |
| [`googlehome/`](googlehome) | `cliproxyapi-googlehome.so` | MCP server `googlehome`: Google Home devices (Rust library) |
| [`matrix/`](matrix) | `cliproxyapi-matrix.so` | MCP server `matrix`: a linked Matrix account with end-to-end encryption (Rust library) |
| [`framework/`](framework) | | shared plugin runtime |

## Framework

`framework` holds everything that is the same for every provider plugin:

- `framework.Plugin` describes a plugin (identifier, metadata, capabilities,
  configuration, quiesce and shutdown hooks) and routes RPC methods to the
  `Handler`s it registers. It answers `plugin.register`/`plugin.reconfigure`,
  the `*.identifier` methods and unknown methods itself, and turns errors into
  envelopes: an `*framework.Error` keeps its own fields, an error with a
  `StatusCode()` gets that status (retryable for 429 and 5xx), and anything
  else is a 500.
- `framework.Host` makes the host callbacks: upstream HTTP (`Do`), upstream
  streams (`OpenStream`, `ReadStream`, `CloseStream`), the client's output
  stream (`Emit`, `CloseOutput`) and `SaveAuth`. Tests give it a fake `Caller`.
- `framework/abi` is the only cgo code: it exports `cliproxy_plugin_init` and
  serves the `Plugin` a plugin passes to `abi.Serve` from its `init` function.
- `framework/mcpserver` serves a go-sdk `mcp.Server` through the host's MCP
  gateway, for plugins that provide MCP tools. This needs the CLIProxyAPI fork
  patch "plugin-mcp" (BierDav/CLIProxyAPI, `docs/mcp-gateway.md`, "Plugin
  servers"); the official host ignores the declaration.
- `framework/speech` reads speech-to-text requests, so every speech plugin
  takes the same ones.
- `framework/sse` splits upstream server-sent events into frames, and
  `framework.ResolveAuthDir` finds the host's auth directory.

A new plugin is a `package main` directory that builds a `framework.Plugin`,
calls `abi.Serve` from `init` and has an empty `main`.

## Build

Go 1.26.10 and a C compiler are required; `googlehome` and `matrix` also need
Rust 1.93 or newer (with rustfmt and clippy) and cmake. Build on the target
Linux architecture:

```sh
make test            # all plugins and the framework
make -C make test    # one plugin and the framework
make -C make build   # one plugin, into make/dist/
```

CI runs the same in the pinned golang image from the `Dockerfile`:

```sh
docker build --build-arg PLUGIN=make .
```

## Deployment

GitHub Actions tests and builds every plugin on native Linux/amd64 and
Linux/arm64. When a push to `main` passes, it publishes the libraries as the
GitHub release `build-<commit>`, with one
`cliproxyapi-<name>-linux-<amd64-or-arm64>.so` per plugin and architecture and
their checksums in `SHA256SUMS`. Deploy a plugin by pinning a release and the
library's SHA-256.

You can also build a Go plugin yourself: pin a verified commit and the SHA-256
of its source archive, then build the plugin's package from the repository
root, since every plugin needs the root `go.mod` and `framework/`:

```sh
go build -mod=readonly -trimpath -buildmode=c-shared \
  -o cliproxyapi-make.so ./make
```

The package path is the plugin's directory. `googlehome` and `matrix` also
need their Rust library, so build them with `make -C <name> build`.

Install the library as
`<plugins dir>/linux/<amd64-or-arm64>/cliproxyapi-<name>.so` and enable it in
the host's `plugins.configs`, as each plugin's README describes.

After the release, the `deploy` job can notify a deployment: set the
repository secrets `PLUGIN_DEPLOY_URL` and `PLUGIN_DEPLOY_TOKEN` and it POSTs
`{"ref":"main","inputs":{"commit":"<verified commit>"}}` to that URL, with
`Authorization: token <PLUGIN_DEPLOY_TOKEN>`. Without them the job does nothing. A `[skip ci]`
commit runs no CI, so it should not be deployed.

## License

Apache License 2.0, see [LICENSE](LICENSE). Parts derive from MIT-licensed
code; [NOTICE](NOTICE) retains that copyright and license.
