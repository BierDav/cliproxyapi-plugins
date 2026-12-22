# Sentry

`cliproxyapi-sentry.so` is an MCP server over the web API of
[Sentry](https://sentry.io). It works with any number of accounts at once, on
sentry.io and on self-hosted servers. The host's MCP gateway serves it as the
upstream `sentry`, so agents call `sentry__search_issues` and so on through
`/mcp` with their client API key.

It needs a CLIProxyAPI host with the fork patch "plugin-mcp"
(BierDav/CLIProxyAPI, `docs/mcp-gateway.md`, "Plugin servers"). Other hosts
load the plugin but never expose its tools.

It is an independent implementation, not Sentry's own
[MCP server](https://github.com/getsentry/sentry-mcp), which serves one server
and one token per process. Tools that do the same have the same names.

## Tools

| Tool | Purpose |
| --- | --- |
| `list_accounts` | The linked accounts with their server, user, token scopes and organizations. |
| `find_projects`, `find_teams`, `find_releases`, `find_dsns` | List or search what an organization has. |
| `search_issues` | Issues matching a Sentry search query, default `is:unresolved` of the last 14 days. |
| `get_issue` | One issue with the stack trace, breadcrumbs, tags and contexts of its latest or a chosen event, as text. |
| `get_event`, `search_issue_events` | One event, or the events of an issue. |
| `get_issue_tag_values`, `get_issue_activity` | How an issue's events are distributed over releases, devices and other tags; its comments and status changes. |
| `search_events` | A table of fields and aggregates over events (`errors`, `spans`, `logs`, ...). |
| `find_attachments`, `download_attachment` | Attachments, downloaded through a link on the gateway. This needs the host's "File downloads". |
| `search_replays`, `get_replay` | Session replays. |
| `api_get` | Any other resource of the web API, read-only. |
| `update_issue`, `add_issue_note` | Resolve, ignore, assign or prioritize an issue; comment on it. |
| `create_team`, `create_project`, `create_dsn` | Set up a project for an app. |

Every tool takes `account` and most take `organization`. Both can be left out
when there is only one to choose from. An issue is a numeric ID, a short ID
such as `BACKEND-1A` or a URL; a URL also selects the account by its server and
is refused when no account of that server is linked.

`account` is the account's name, `<server>/<user>`, or the server or user alone
when only one account has it. If it is ambiguous or missing, the error lists
the possible values.

## Accounts

Each account is a host credential of type `mcp-sentry`, stored as
`mcp-sentry-<server>-<user id>.json`:

```json
{"type": "mcp-sentry", "url": "https://sentry.example.com", "token": "sntryu_…", "name": "work", "user": "you@example.com", "user_id": "1", "linked_at": "2026-12-22T10:00:00Z"}
```

The tools read the accounts on every call, so linking or removing one takes
effect without a reload. The host checks each token once a day
(`auth.refresh`), so a revoked token shows on its credential.

The token is only sent to its own server: redirects to another host are
refused.

### Linking

1. Start a **Sentry** (`mcp-sentry`) sign-in on the dashboard and open its link.
2. Enter the server's address. Any link copied from it works too. `http://` has
   to be written out and sends the token unencrypted. Every `*.sentry.io`
   address means sentry.io, whatever the organization's region.
3. **Create a token on Sentry** opens that server's page for personal tokens.
   Choose Read & Write for Project, Team and Issue & Event, and Read for
   Organization; or Read everywhere, and the changing tools are refused by
   Sentry. Organization, Project and Issue & Event need at least Read.
4. Paste the token, optionally with a short name for the account.

Repeat this for every account. Signing in again as the same user of the same
server replaces that account's token.

Personal tokens are used instead of OAuth, because an OAuth application would
have to be registered on every server first. Organization tokens (`sntrys_…`)
can only upload releases and are refused.

## Configuration

```yaml
plugins:
  configs:
    cliproxyapi-sentry:
      enabled: true
      public_base_url: https://ai.example.com   # origin of the dashboard; default: a relative link
      site_url: https://sentry.example.com      # prefills the sign-in page; default sentry.io
```

## Build

Build with Go 1.26+ and a C compiler:

```sh
make test
make build   # dist/cliproxyapi-sentry.so
```
