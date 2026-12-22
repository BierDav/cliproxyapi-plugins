# MCP plugins

Conventions for plugins that serve MCP tools through the host's MCP gateway.
They need the CLIProxyAPI fork patch "plugin-mcp" (BierDav/CLIProxyAPI,
`docs/mcp-gateway.md`, "Plugin servers"). These plugins replace the gateway's
built-in connectors (Google, mailboxes, Matrix, Moodle, Google Home) and its
in-process `hub` tools, so the CLIProxyAPI image no longer bundles Node, Python
or Rust MCP servers.

## Serving tools

Build an ordinary go-sdk `*mcp.Server` and serve it with `framework/mcpserver`
(see `library/` for a complete plugin):

```go
var server = mcpserver.New(mcpserver.Info{Name: "moodle", Title: "Moodle"})

func newPlugin() *framework.Plugin {
	p := &framework.Plugin{ /* metadata, Configure, Shutdown */ }
	mcpserver.Register(p, server)
	return p
}
// In Configure (register and reconfigure): server.Set(buildServer(cfg))
```

- The server name is the gateway upstream name and tool prefix. Keep the
  names agents use today, so the move is invisible to them:

  | Plugin | Server | Replaces |
  | --- | --- | --- |
  | `google/` | `google` | workspace-mcp connector |
  | `mail/` | `mail` | mailbox-mcp connector |
  | `moodle/` | `moodle` | Moodle-MCP connector |
  | `googlehome/` | `googlehome` | ghome connector |
  | `matrix/` | `matrix` | matrix-mcp deployment and connector |
  | `hub/` | `hub` | the gateway's in-process hub tools (`mail_changes`, `contacts_*`, `moodle_*`) |
  | `sentry/` | `sentry` | nothing, it is new |

- Keep the tool names, input schemas and result shapes of the tools the
  gateway exposes today, as far as the new implementation allows. The live
  gateway is the reference: its tools are the `mcp__cliproxy__<server>__*`
  tools available to agents (load their schemas with ToolSearch; never call
  them, they act on real accounts). Tools the connectors hide
  (the `*HiddenTools` lists in `internal/mcpgateway/connectors.go`) are not ported.
- The hub tools keep their `hub__*` names in their own plugin: the Prism
  Android app and client scripts call them. The hub plugin links no accounts;
  it reads the `mcp-google`, `mcp-mailbox` and `mcp-moodle` credentials the
  other plugins link.
- Tool handlers get the host callback ID with `mcpserver.CallbackID(ctx)` for
  host callbacks (`framework.Host`).
- Each tool call bounds its own work where the old implementation did (hub
  tools answer within about 15 s); otherwise follow the upstream behavior.

## Accounts

Accounts are host credentials owned by the plugin, linked from the dashboard,
never plugin configuration:

- Store each account as a host credential with `framework.Host.SaveAuth`,
  named `<type>-<id>.json`, whose JSON has `"type": "<type>"`. Types are
  prefixed with `mcp-` so they never collide with model providers:

  | Type | JSON fields (snake_case) |
  | --- | --- |
  | `mcp-google` | `email`, `refresh_token`, `client_id`, `client_secret`, `scopes`, `linked_at` |
  | `mcp-mailbox` | `alias`, `provider` (`imap`/`jmap`), `email`, `host`, `port`, `smtp_host`, `smtp_port`, `session_url`, `username`, `password`, `read_only`, `drafts_only`, `allowed_recipients`, `daily_send_limit`, `linked_at` |
  | `mcp-moodle` | `url`, `token`, `full_name`, `linked_at` |
  | `mcp-googlehome` | `email`, `master_token`, `android_id` (the master token only works with the android_id it was minted for), optional `home`, `linked_at` |
  | `mcp-matrix` | `homeserver`, `user_id`, `device_id`, `access_token`, `linked_at` |
  | `mcp-sentry` | `url`, `token`, `name` (optional), `user`, `user_id`, `linked_at` |

  Other plugins may read these types: the hub plugin reads `mcp-google`,
  `mcp-mailbox` and `mcp-moodle`.
- Read accounts on every tool call with `framework.Accounts[T](host, type)`, so
  linking or removing an account takes effect without a reload.
- Link accounts like `github-actions/` does: declare the auth provider and
  the Management API capability, start the sign-in from the dashboard
  (`auth.login.start`), serve the sign-in page as a plugin resource and save the
  credential. Port the linking flows of `internal/mcpgateway/linking.go`
  (Google OAuth, Matrix SSO login, Moodle token / SSO launch, mailbox form,
  Google Home master token). The credentials serve no model.
- Non-secret settings (OAuth client, public URL, limits) are plugin
  configuration under `plugins.configs.cliproxyapi-<plugin>`.

## Rust code

Matrix and Google Home keep their Rust implementations. Compile the Rust code
as a static library with a small C API and link it into a Go plugin shell with
cgo, so the plugin uses the same framework (ABI, accounts, linking pages,
`mcpserver`) as the Go plugins. The plugin's `Makefile` builds the Rust part
first.

## Layout

Each plugin is a `package main` directory with `plugin.go`, tests, a
`Makefile` (`test`, `build` into `dist/cliproxyapi-<plugin>.so`) and a
`README.md` (tools, accounts, configuration). The root `Makefile`, `README.md`,
`Dockerfile` and CI workflow list every plugin.
