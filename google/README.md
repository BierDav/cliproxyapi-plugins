# Google

This C-ABI plugin serves the `google` MCP server through the CLIProxyAPI MCP
gateway: the Gmail, Google Calendar, Google Tasks and Google Contacts tools of
[workspace-mcp](https://github.com/taylorwilsdon/google_workspace_mcp) v2.6.0
(MIT), ported to Go with the same names, input schemas and output text. It
also links Google accounts with Google's OAuth consent flow and keeps each
one as an `mcp-google` host credential, which other plugins (the hub) read
too.

Build with Go 1.26+ and a C compiler:

```sh
make test
make build   # dist/cliproxyapi-google.so
```

Install the library at
`<plugins dir>/linux/<amd64-or-arm64>/cliproxyapi-google.so` and enable
`plugins.configs.cliproxyapi-google.enabled: true`. The provider key is
`mcp-google`.

## Tools

| Area | Tools |
| --- | --- |
| Gmail | `search_gmail_messages`, `get_gmail_message_content`, `get_gmail_messages_content_batch`, `get_gmail_attachment_content`, `send_gmail_message`, `draft_gmail_message`, `get_gmail_thread_content`, `get_gmail_threads_content_batch`, `list_gmail_labels`, `manage_gmail_label`, `list_gmail_filters`, `manage_gmail_filter`, `modify_gmail_message_labels`, `batch_modify_gmail_message_labels` |
| Calendar | `list_calendars`, `get_events`, `manage_event`, `manage_out_of_office`, `manage_focus_time`, `query_freebusy`, `manage_calendar` |
| Tasks (the to-dos in Google Calendar) | `list_task_lists`, `get_task_list`, `manage_task_list`, `list_tasks`, `get_task`, `manage_task` |
| Contacts | `list_contacts`, `get_contact`, `search_contacts`, `manage_contact`, `list_contact_groups`, `get_contact_group`, `manage_contacts_batch`, `manage_contact_group` |

workspace-mcp's `start_google_auth` is not served: accounts are linked on the
dashboard instead. As in workspace-mcp's single-user mode, the tools take no
`user_google_email` argument and act on the linked account. With several
linked accounts the plugin uses the one linked last, as the hub plugin's
contacts tools do.

`get_gmail_attachment_content` saves the attachment in `attachment_dir` on the
host and answers with its path; files there are removed after an hour.
`send_gmail_message` and `draft_gmail_message` take local attachments only
from inside that directory, and fetch `url` attachments only from public
addresses.

### Google Tasks for scripts

The Tasks tools answer with structured content besides workspace-mcp's text,
which shortens notes.

| Tool | Structured content |
| --- | --- |
| `list_task_lists` | `{"task_lists": [{"id", "title", "updated"}], "next_page_token"}` |
| `get_task_list`; `manage_task_list` with `create` or `update` | `{"task_list": {…}}` |
| `list_tasks` | `{"tasks": [{…}], "next_page_token"}` |
| `get_task`; `manage_task` with `create`, `update` or `move` | `{"task": {…}}` |
| `manage_task` and `manage_task_list` with `delete`, `clear_completed` | `{"deleted_task_id"}`, `{"deleted_task_list_id"}`, `{"cleared_task_list_id"}` |

```json
{"id": "dDE", "title": "Essay", "notes": "", "due": "2027-01-07", "completed": false,
 "position": "00000000000000000001", "updated": "2026-12-24T12:00:00.000Z", "url": "https://tasks.google.com/task/dDE"}
```

- `next_page_token` is always there: `null` means that this was everything.
  `list_tasks` returns 20 tasks unless `max_results` (up to 10000) says more.
- `due` is a date or `null`. Google keeps no time of day, and it is the day the
  to-do shows in the calendar, not the separate deadline that Google Tasks also
  has. When you set it, a timestamp counts with the date as it is written, so
  a midnight in Vienna doesn't end up on the day before.
- Completed tasks have `"completed": true` and `completed_at`. Google hides
  tasks completed in its own apps, so ask with `show_hidden: true` too to get
  them all.
- To complete a task, call `manage_task` with `action: "update"` and
  `status: "completed"`; `"needsAction"` opens it again.
- When the answer to a creation is lost, the error says that Google may have
  created it all the same. Look before you try again.

### Differences from workspace-mcp

- The Tasks tools take a date (`2027-01-07`) as well as a timestamp for `due`,
  `due_min` and `due_max`. `manage_task` sends Google only the changed fields
  instead of replacing the task.
- `get_gmail_message_content` with `full: true` returns the whole message
  inline, as workspace-mcp does in stateless mode; there is no five-minute
  page cache, so later pages are rendered from the message again.
- Batch tools fetch messages and threads with parallel requests instead of
  Google's batch HTTP endpoint.
- Every message is composed the way workspace-mcp composes Gmail-web style
  mail, also when it has attachments; replies quote the original like Gmail.
- Calendar events with attachments do not look up the Drive file's title.
- Google API errors read `HTTP <status>: <message>` instead of
  googleapiclient's error text.
- There is no attachment size limit (`WORKSPACE_MCP_MAX_FILE_BYTES`).
- Text direction, charset decoding and address parsing follow Python's
  behavior closely but not byte for byte.

## Setting up the OAuth client

1. In the Google Cloud console, create a project (or pick one) and enable the
   **Gmail API**, **Google Calendar API**, **Google Tasks API** and
   **People API**.
2. Configure the OAuth consent screen. While the app is in testing, add the
   Google accounts you will link as test users; refresh tokens of a testing
   app expire after seven days, so publish the app for lasting links.
3. Create an OAuth client ID of type **Web application** with the authorized
   redirect URI
   `<public_base_url>/v0/resource/plugins/cliproxyapi-google/callback`, for
   example `https://ai.example.com/v0/resource/plugins/cliproxyapi-google/callback`.
4. Put its client ID and secret into the plugin settings.

## Linking an account

1. Start a **Google** sign-in on the dashboard's credentials page (or
   `GET /v8/management/oauth/auth-url?provider=mcp-google`) and open its
   link. It is Google's consent page, asking for Gmail, Calendar, Tasks and
   Contacts access offline, with PKCE.
2. Google redirects to the callback page the plugin serves. The page posts
   the authorization code to the host's OAuth callback
   (`POST /v0/management/oauth-callback`), which accepts it only for a pending
   sign-in of this provider.
3. The plugin exchanges the code for a refresh token, asks Google for the
   account's email address and saves `mcp-google-<email>.json`:

```json
{"type": "mcp-google", "email": "ann@example.com", "refresh_token": "1//…",
 "client_id": "….apps.googleusercontent.com", "client_secret": "…",
 "scopes": ["openid", "…"], "linked_at": "2026-12-22T10:00:00Z"}
```

The credential keeps the OAuth client it was linked with, so changing the
configured client later does not break existing links; a credential without
`client_id` and `client_secret` uses the configured client. Linking the same
account again replaces its file; deleting the credential unlinks the account.
Every twelve hours the host refreshes the credential, which asks Google for
an access token, so a revoked link shows as a failed credential.

### Accounts linked before Google Tasks

Version 0.2.0 added the Google Tasks scope. An account linked before keeps its
Gmail, Calendar and Contacts tools; its Tasks tools answer that the account is
linked without access to Google Tasks. To add it, enable the **Google Tasks
API** in the OAuth client's project, then link the same account again and leave
the box for your tasks ticked on Google's page. If the API is not enabled, the
Tasks tools say so.

If Google returns no refresh token (it sends one only on the first consent of
an account), remove the app's access at
<https://myaccount.google.com/permissions> and link again.

## Settings

| Field | Default | Meaning |
| --- | --- | --- |
| `client_id` | (none) | Client ID of the Google OAuth client of type *Web application*. |
| `client_secret` | (none) | Client secret of that OAuth client. |
| `public_base_url` | (none) | Origin the dashboard is reached on, for example `https://ai.example.com`. Required: Google needs an absolute redirect URI. |
| `attachment_dir` | `<temp dir>/cliproxyapi-google` | Directory on the host that receives downloaded attachments and holds local attachments for outgoing mail. |

## Security

The callback page is a plugin resource, which the host serves without
management authentication. It holds no secret: it reads the code and state
from its own URL, removes them from the address bar and posts them to the
host's callback, and its Content Security Policy allows nothing but its own
inline script and requests to its origin. The code is useless without the
PKCE verifier, which never leaves the plugin.
