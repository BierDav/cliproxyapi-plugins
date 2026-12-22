# Mail

`cliproxyapi-mail.so` is an MCP server for IMAP and JMAP mailboxes: read,
search, organize and send mail. The host's MCP gateway serves it as the
upstream `mail`, so agents call `mail__send_email` and so on through `/mcp`
with their client API key. It is a Go port of
[mailbox-mcp](https://github.com/jgalea/mailbox-mcp) (MIT, commit
`043fcd2`), which the gateway used to run as its built-in `mail` connector.
Its IMAP and JMAP tools keep their names, arguments and guards.

It needs a CLIProxyAPI host with the fork patch "plugin-mcp"
(BierDav/CLIProxyAPI, `docs/mcp-gateway.md`, "Plugin servers"). Other hosts
load the plugin but never expose its tools.

Build with Go 1.26+ and a C compiler:

```sh
make test
make build   # dist/cliproxyapi-mail.so
```

Install the library at
`<plugins dir>/linux/<amd64-or-arm64>/cliproxyapi-mail.so` and enable
`plugins.configs.cliproxyapi-mail.enabled: true`. The provider key is
`mcp-mailbox`.

## Mailboxes

Each mailbox is a host credential `mcp-mailbox-<alias>.json`:

```json
{"type": "mcp-mailbox", "alias": "uni", "provider": "imap", "email": "me@example.net",
 "host": "imap.example.net", "port": 993, "smtp_host": "smtp.example.net", "smtp_port": 587,
 "username": "me", "password": "…", "read_only": false, "drafts_only": false,
 "allowed_recipients": ["@example.org"], "daily_send_limit": 100, "linked_at": "…"}
```

- `provider` is `imap` (IMAP over TLS, port 993 by default, plus SMTP
  submission: STARTTLS on 587 by default, which is required, or TLS on 465) or
  `jmap` (`session_url`, by default `https://<host>/.well-known/jmap`; HTTPS
  only, and redirects are refused).
- `username` defaults to the email address.
- Guards: `read_only` refuses every tool that changes the mailbox,
  `drafts_only` turns every send into a draft for the owner to send,
  `allowed_recipients` (addresses or `@domain` entries) limits every
  recipient, and `daily_send_limit` (default 100) caps sends over 24 hours.

The hub plugin's `hub__mail_changes` reads these credentials too.

### Adding a mailbox

1. Start a **Mail** sign-in on the dashboard's credentials page (or
   `GET /v8/management/oauth/auth-url?provider=mcp-mailbox`) and open its
   link. It points at `/v0/resource/plugins/cliproxyapi-mail/connect`, with
   the sign-in state in the URL fragment, which browsers never send to a
   server.
2. Fill in the form: alias, protocol, address, servers, username, password
   (an app password where the provider offers one) and the guards. The page
   posts the form to the host's OAuth callback
   (`POST /v0/management/oauth-callback`) as the sign-in's code, which the
   host accepts only for a pending sign-in of this provider.
3. The plugin reads the form and deletes the callback file, then signs in to
   the mailbox (IMAP: opens INBOX and logs in to SMTP; JMAP: fetches the
   session) without sending or changing anything. It saves the credential
   only when that works.

Adding a mailbox with an alias that already exists replaces it. When the
password is left empty, the stored one is kept, so the guards can be changed
without entering the password again. Deleting the credential removes the
mailbox. The tools read the credentials on every call, so changes take
effect at once.

## Tools

Message IDs are `<folder>:<uid>` on IMAP (for example `INBOX:42`) and JMAP
email IDs on JMAP. Every tool takes `account`, the mailbox alias, except
`list_accounts`, `multi_account_search`, `list_recent_bulk_ops` and
`undo_bulk_op`.

| Tool | Purpose |
| --- | --- |
| `list_accounts` | The linked mailboxes with protocol, address and guards. |
| `search_emails`, `multi_account_search` | Search one mailbox, or all of them in parallel (IMAP: subject and body; JMAP: full text), optionally in one `folder`. |
| `read_email`, `read_thread` | One message with its body (HTML shown as visible text) and attachment list; a whole JMAP thread. |
| `inbox_summary`, `count_unread_by_label`, `emails_since` | Inbox counts and the latest messages; unread counts per folder; messages received after a timestamp. |
| `send_email`, `reply_email`, `forward_email` | Send mail, with `cc`, `bcc`, `html`, `from` (a send-as address), `attachments` (host paths) and `attachment_files` (inline base64, or a `gateway__upload_file` ref). `reply_email` takes `reply_all`. |
| `create_draft`, `update_draft`, `delete_draft`, `list_drafts`, `send_draft` | Drafts. `update_draft` stores the changed draft as a new message and returns its new ID. |
| `mark_read`, `star_email`, `archive_email`, `modify_email`, `batch_modify_emails`, `trash_emails` | Flags and folders. Labels are `UNREAD`, `STARRED`, IMAP flags and keywords, or JMAP mailboxes by name or ID and `$keywords`. |
| `bulk_trash`, `bulk_modify`, `list_recent_bulk_ops`, `undo_bulk_op` | Apply a change to every message a query matches (`dry_run` counts them first). Each operation is logged, and `undo_bulk_op` reverses a `bulk_modify`. |
| `list_labels`, `create_label`, `delete_label` | Folders (IMAP) or mailboxes (JMAP). |
| `download_attachment`, `export_email`, `export_thread` | Save an attachment or the raw `.eml` into `download_dir` (`save_to` picks a subdirectory). `inline: true` also returns the file in the result. |
| `save_template`, `list_templates`, `delete_template`, `send_template` | Saved subjects and bodies per account, sent to given recipients. |
| `unsubscribe`, `bulk_unsubscribe` | The `List-Unsubscribe` links of mailing list messages. Nothing is opened or sent. |
| `list_send_as` | The addresses an account can send as (JMAP identities, or the IMAP account's address). |
| `get_signature`, `set_signature`, `get_vacation`, `set_vacation` | The primary identity's signature and the vacation response (JMAP only). |

### Send guards

Every send (send, reply, forward, template, draft) runs the guards of
mailbox-mcp, in its order:

1. Each recipient must be a single plain address. Lists, several angle
   addresses, invisible characters and header injection are refused.
2. Every recipient must match `allowed_recipients`, if it is set.
3. Creating or updating a draft stops here, and so does every send on a
   `drafts_only` account, which creates a draft instead (`send_draft` is
   refused there).
4. Forwarding outside the account's own domain needs
   `confirm_external_forward: true`.
5. Recipients the account has never written to or heard from need
   `confirm_new_recipient: true`. Known recipients are the reply targets,
   addresses in the send log and the correspondence the mailbox search finds.
6. The daily limit counts the send log over the last 24 hours.
7. At most 10 sends per minute go out per account.

Mail content in results is fenced as untrusted (`[UNTRUSTED_<KIND>_<nonce>]`
markers, a fresh nonce for each response), and the server's MCP instructions
tell agents to treat it as data. Invisible characters are stripped, HTML is
reduced to the text a reader sees (with a warning when text was hidden), and
fence markers are removed from everything sent out.

## Configuration

`plugins.configs.cliproxyapi-mail`:

| Field | Default | Meaning |
| --- | --- | --- |
| `state_dir` | `<user config dir>/cliproxyapi-mail` | Host directory for the send log (`sends.jsonl`: daily limit and known recipients), the bulk operation log (`transactions.jsonl`) and templates (`templates.json`). Put it on persistent storage, for example a Docker volume. |
| `download_dir` | `<temp dir>/cliproxyapi-mail/downloads` | Host directory for downloaded attachments and exported messages. |
| `attachment_dirs` | (none) | More host directories, separated by commas, from which tools may attach files by path. `download_dir` is always allowed. |
| `max_inline_mb` | `8` | The largest file returned inline in a tool result, in MiB. A negative value disables inline results. |
| `public_base_url` | (none) | The origin the dashboard is opened on, for example `https://ai.example.com`. Without it, the sign-in link is a path on the dashboard's own origin. |

## Differences from mailbox-mcp

- Gmail is the `google` plugin's job. The Gmail-only filter tools
  (`list_filters`, `create_filter`, `delete_filter`) have no IMAP or JMAP
  equivalent and are left out, and so are the gateway's hidden tools
  (`authenticate`, `reauth`, `remove_account`), because mailboxes are linked
  on the dashboard.
- The following were Gmail-only upstream and now work on IMAP and JMAP:
  `update_draft`, `delete_draft`, `unsubscribe`, `bulk_unsubscribe` and the
  templates (kept in `state_dir`). Signatures and vacation responses work on
  JMAP.
- `undo_bulk_op` refuses to undo a `bulk_trash`, because the upstream undo
  did not work on IMAP or JMAP. Restore those messages from the Trash folder.
- Attachments by path come only from `download_dir` and `attachment_dirs`,
  never from `state_dir`. The plugin runs inside the host, which can read
  other credentials. Agents without access to the host's disk use
  `attachment_files`. Downloads go only to `download_dir` and can be returned
  inline.
- JMAP sends put the draft in Drafts, set the identity, move the sent message
  to Sent and keep the reply headers (`inReplyTo`, `references`). IMAP draft
  IDs are real `Drafts:<uid>` IDs, and `send_draft` never sends the `Bcc`
  header.
- mailbox-mcp's approval prompts, the read lock after untrusted content and
  the inbox triage were not configured in the gateway and are not ported.

## Security

The sign-in page is a plugin resource, which the host serves without
management authentication. It holds no secret: it only reads the state from
its own fragment and posts to the host's callback, and its Content Security
Policy allows nothing but its own inline script and requests to its origin.
Someone who learns a pending sign-in's state within its fifteen minutes could
link a mailbox of their own, so treat a sign-in link like an OAuth one.

Passwords stay in the host's credential store. Tool results and errors never
include them, and error texts are scrubbed of tokens and host paths.
