# Moodle

`cliproxyapi-moodle.so` is an MCP server over the Moodle web service API of a
linked Moodle account: courses, assignments, quizzes and recent updates. The
host's MCP gateway serves it as the upstream `moodle`, so agents call
`moodle__moodle_weekly_digest` and so on through `/mcp` with their client API
key. It replaces the gateway's built-in Moodle-MCP connector, under the same
tool names and input schemas.

It needs a CLIProxyAPI host with the fork patch "plugin-mcp"
(BierDav/CLIProxyAPI, `docs/mcp-gateway.md`, "Plugin servers"). Other hosts
load the plugin but never expose its tools.

The assignment tools of the former `hub` upstream (`moodle_assignments`,
`moodle_submit_text`, `moodle_submit_files`) are not part of this plugin; the
`hub` plugin serves them and reads the account this plugin links.

## Tools

All tools are read-only. They are ported from
[Moodle-MCP](https://github.com/Faixiang/Moodle-MCP) 1.4.0 (MIT, see
`NOTICE`) with the same names, descriptions, input schemas and result shapes;
the upstream's Chinese labels are in English. Times are in the host's local
time zone, `YYYY-MM-DD HH:MM`.

| Tool | Result |
| --- | --- |
| `moodle_site_info` | Site name, account, user id, Moodle version and the web service functions the token may call. |
| `moodle_list_courses` | The enrolled courses, `- [shortname] fullname (ID n)`. |
| `moodle_recent_updates` | JSON list of `core_course_get_updates_since` entries of the last `days` (default 7), newest first: `course_id`, `component`, `name`, `timeupdated`, `itemurl`, `time_text`. Courses whose updates Moodle refuses are skipped. |
| `moodle_pending_assignments` | JSON list of unsubmitted assignments: `course`, `name`, `due`, `bucket` (`due_soon` within `ahead_days`, default 14; `overdue`; `open`; `no_online_submission`), `days_left`, `status`. `new` (also without any attempt), `draft` and `reopened` are confirmed as not submitted. `unknown(<reason>)` means that Moodle did not say: its error code, `no_attempt_data` or `unexpected_status`. `no_online_submission` means that there is nothing to submit in Moodle. |
| `moodle_weekly_digest` | Markdown brief: recent updates, due soon, overdue, other open assignments, counts. |
| `moodle_quiz_status` | Markdown table of every quiz's attempt state (`submitted`, `in progress`, `not attempted`, `attempt abandoned`, `unverifiable`), window, attempts, best grade. `only_pending` drops submitted quizzes. |

`course_ids` restricts the tools that take it to those courses. Moodle-MCP's
`moodle_setup_guide`, `moodle_config_status`, `moodle_course_files` and
`moodle_download_week` are not ported: the gateway hid them, because setup is
the dashboard sign-in and the file tools return download URLs that carry the
token.

The token is only sent in POST bodies to the linked site, never in URLs, and
requests do not follow redirects to another host. One Moodle request may take
up to 40 seconds, as with Moodle-MCP.

## Account

The account is a host credential of type `mcp-moodle`, stored as
`mcp-moodle-<site>-<user id>.json`:

```json
{"type": "mcp-moodle", "url": "https://moodle.example.edu", "token": "…", "full_name": "…", "linked_at": "2026-12-22T10:00:00Z"}
```

The tools read it on every call, so linking or removing it takes effect
without a reload. One linked site is expected; if there are several
credentials, the most recently linked one is used. Without one, every tool
fails with "no Moodle account is linked". The host checks the token with
Moodle once a day (`auth.refresh`), so a revoked token shows on the
credential.

### Linking

1. Start a **Moodle** (`mcp-moodle`) sign-in on the dashboard's credentials
   page and open its link. It points at
   `/v0/resource/plugins/cliproxyapi-moodle/connect`, with the sign-in state
   and a random passport in the URL fragment, which browsers never send to a
   server.
2. Enter the Moodle address and choose how you sign in:
   - **Single sign-on**: the page opens the site's mobile launch page
     (`/admin/tool/mobile/launch.php?service=moodle_mobile_app&passport=…&urlscheme=moodlemobile&confirmed=1`).
     After the login Moodle offers to open the app; copy that link's address
     (`moodlemobile://token=…`) and paste it into the page. The plugin checks
     its signature, `md5(wwwroot + passport)`, against this sign-in's
     passport and the site's `httpswwwroot` from
     `tool_mobile_get_public_config`, so a link from another sign-in is
     refused.
   - **Username and password**, for sites with Moodle logins: the plugin
     requests a token from `/login/token.php` for the `moodle_mobile_app`
     service. The password is used once and not stored.
   - **Access token**: a key of the *Moodle mobile web service* from
     Preferences → Security keys.
3. The page posts the choice as the sign-in's code to the host's OAuth
   callback (`POST /v0/management/oauth-callback`), which accepts it only for
   a pending sign-in of this provider. The plugin checks the token with
   `core_webservice_get_site_info` and saves the credential.

The site must allow the Moodle app (mobile web service). A wrongly pasted
link uses up the sign-in; start a new one.

## Configuration

```yaml
plugins:
  configs:
    cliproxyapi-moodle:
      enabled: true
      public_base_url: https://ai.example.com   # origin of the dashboard; default: a relative link
      site_url: https://moodle.example.edu      # prefills the sign-in page
```

## Build

Build with Go 1.26+ and a C compiler:

```sh
make test
make build   # dist/cliproxyapi-moodle.so
```
