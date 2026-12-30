# Hub

`cliproxyapi-hub.so` is the MCP server `hub`: structured, stable contracts
over the accounts linked on the host, for machine clients such as the Prism
Android app and client scripts. The host's MCP gateway serves it as the
upstream `hub`, so clients call `hub__mail_changes` and so on through `/mcp`
with their client API key. It replaces the gateway's former in-process hub
tools with the same tool names, input schemas and results.

It needs a CLIProxyAPI host with the fork patch "plugin-mcp"
(BierDav/CLIProxyAPI, `docs/mcp-gateway.md`, "Plugin servers"). Other hosts
load the plugin but never expose its tools.

## Tools

| Tool | Purpose |
| --- | --- |
| `mail_changes` | New-mail events for every linked mailbox (Gmail, IMAP, JMAP inboxes) with an opaque, stateless cursor. |
| `contacts_list` | Google contacts, paged, with incremental sync tokens. |
| `contacts_get` | One Google contact. |
| `contacts_create` | Creates a Google contact. |
| `contacts_update` | Updates a Google contact (etag checked). |
| `moodle_assignments` | Assignments of the linked Moodle account with due dates and submission state. |
| `moodle_submit_text` | Saves (and optionally finalizes) the online text submission of an assignment. |
| `moodle_submit_files` | Uploads files as the file submission of an assignment. |

## Accounts

The plugin links no accounts and has no settings. Every tool call reads the
host credentials that other plugins link, so linking or removing an account
takes effect on the next call:

| Credential type | Linked by | Used for | Fields read |
| --- | --- | --- | --- |
| `mcp-google` | `google/` | `mail_changes` (Gmail), `contacts_*` | `email`, `refresh_token`, `client_id`, `client_secret`, `linked_at` |
| `mcp-mailbox` | `mail/` | `mail_changes` (IMAP, JMAP) | `alias`, `provider`, `email`, `host`, `port`, `smtp_host`, `session_url`, `username`, `password` |
| `mcp-moodle` | `moodle/` | `moodle_*` | `url`, `token`, `linked_at` |

- Every linked Google account is a `mail_changes` source (`gmail:<email>`).
  The `contacts_*` tools use the most recently linked one (`linked_at`).
- Mailboxes are checked like the gateway checked its mailbox connector
  accounts (alias of letters, digits, `_` and `-`; provider `imap` with an
  `smtp_host`, or `jmap`; email, host and password set). Invalid or
  unreadable credentials are skipped and logged to the host log without
  secrets. `mail_changes` lists Google accounts first, then the mailboxes by
  credential file name.
- The Moodle tools use the most recently linked site, like the `moodle/`
  plugin.
- Google access tokens are cached per server instance across calls, keyed by
  the account's OAuth client and refresh token, so a relinked account never
  reuses the old token.

## File uploads

`moodle_submit_files` takes file content as base64 or text. For larger files
an agent passes a ref from `gateway__upload_file` instead: the gateway
replaces every argument string that equals a ref with the file's base64
before it calls any upstream, plugin servers included, so the plugin always
receives plain base64.

## Build

```sh
make -C hub test
make -C hub build   # dist/cliproxyapi-hub.so
```

## Common behaviour

- Every tool returns its result as `structuredContent` (JSON, described by the
  tool's `outputSchema`) plus a one-line text summary in `content`. The
  summary holds counts only, never mail or contact text.
- Errors are tool results with `isError: true` and a short message. Input
  outside the documented bounds is an error, not clamped.
- Subjects, names, snippets, contact fields and assignment names are
  untrusted data. Mail text is cleaned before it is returned: valid UTF-8, no
  control characters, white space collapsed, length capped.
- Credentials never appear in logs, errors or results. The Moodle token is
  sent in the POST body, not the URL.

### Deadlines

Hub clients sit behind a credential proxy that gives up after 20 seconds and
accepts at most 2 MB per response. So, deliberately:

- every tool call is bounded to 14 seconds (`Options.ToolTimeout`), and every
  outbound request runs under the request context narrowed to that budget;
- in `mail_changes` each account gets the budget minus 1.5 seconds, so a slow
  account becomes an `error` entry instead of failing the call;
- one `mail_changes` answer carries at most about 1 MiB of messages, one
  `contacts_list` page at most 1.5 MiB (a larger page is an error asking for a
  smaller `page_size`).

## mail_changes

New-mail events for every linked mailbox: each Google account (Gmail API) and
each linked mailbox (`mcp-mailbox`, `imap` or `jmap`). Only new arrivals in the
inbox are reported: Gmail label `INBOX`, the JMAP mailbox with role `inbox`,
the IMAP `INBOX`.

Input:

| Field | Meaning |
| --- | --- |
| `cursor` | Opaque cursor from the previous call. Omit it to baseline. |
| `max_messages` | 1-200, default 50, across all accounts. |

Output:

```json
{
  "cursor": "eyJ2IjoxLCJhY2NvdW50cyI6ey4uLn19",
  "has_more": false,
  "messages": [
    {
      "account": "gmail:me@example.com",
      "id": "18c2f0a9b1d2e3f4",
      "message_id": "<abc@example.com>",
      "thread_id": "18c2f0a9b1d2e3f4",
      "mailbox": "INBOX",
      "from": [{"name": "Alice", "address": "alice@example.com"}],
      "to": [{"address": "me@example.com"}],
      "cc": [],
      "subject": "Lunch?",
      "date": "2026-12-06T11:58:00Z",
      "received_at": "2026-12-06T12:00:00Z",
      "snippet": "Are you free at noon?"
    }
  ],
  "accounts": [
    {"account": "gmail:me@example.com", "provider": "gmail", "status": "ok"},
    {"account": "mailbox:uni", "provider": "imap", "status": "error", "error": "imap login: ..."}
  ]
}
```

| Field | Meaning |
| --- | --- |
| `account` | `gmail:<email>` (lower case) or `mailbox:<alias>`. |
| `id` | Stable per account: the Gmail message id, the JMAP Email id, or `<uidvalidity>:<uid>` for IMAP. |
| `message_id` | The `Message-ID` header, with angle brackets. |
| `thread_id` | Gmail or JMAP thread id; absent for IMAP. |
| `mailbox` | Always `INBOX`. |
| `from`, `to`, `cc` | Parsed addresses (encoded words decoded), at most 50 per list. |
| `date` | The `Date` header (JMAP `sentAt`), RFC 3339 UTC; absent if unparseable. |
| `received_at` | Gmail `internalDate`, JMAP `receivedAt`, IMAP `INTERNALDATE`; RFC 3339 UTC. |
| `snippet` | Plain text, at most 500 characters: Gmail's snippet (entities decoded), JMAP `preview`, or for IMAP the start of the first `text/plain` part (else `text/html`, tags stripped), fetched with a 4 KiB partial `BODY.PEEK`. |

`accounts[].status`:

| Status | Meaning |
| --- | --- |
| `baseline` | No position yet (no cursor, or the account is newly linked). The account is positioned at "now"; no messages. |
| `ok` | Changes since the stored position were read. |
| `reset` | The stored position was invalid (Gmail history `404`, JMAP `cannotCalculateChanges`, IMAP `UIDVALIDITY` changed). The account was re-baselined and the messages received since the stored last-seen time minus one hour were returned by a date search. |
| `error` | The account failed (`error` says why). Its position is copied unchanged into the new cursor; the other accounts proceed. |

### Event contract

- **Stateless.** All state is in the cursor; the plugin stores nothing. Any
  replica can answer any call.
- **Cursor.** Unpadded base64url of `{"v":1,"accounts":{"<account>": <position>}}`.
  A position holds the Gmail `history_id`, the JMAP `state`, or IMAP
  `uid_validity` and `uid`, plus `last_seen` (the latest returned
  `received_at`, or the baseline time). Clients must treat the cursor as
  opaque. Positions of accounts that are not linked any more are kept, so a
  relinked account resumes.
- **At-least-once.** The returned cursor covers only the messages actually
  returned. Clients deduplicate by `(account, id)`; duplicates can occur
  after a reset or an error.
- **Paging.** If the backlog exceeds `max_messages` (or the size budget), the
  oldest messages across accounts are returned, `has_more` is `true`, and
  each account is positioned just after its last returned message: Gmail at
  the last fully returned history record, JMAP at the exact state of the last
  `Email/changes` batch returned (batches are requested with `maxChanges`),
  IMAP at the last returned UID. A Gmail history record or JMAP batch is
  returned whole, so a single oversized one can exceed `max_messages` when it
  is the first thing returned (every call makes progress). Call again with the
  new cursor until `has_more` is `false`.
- **Reset recovery.** A reset first takes a new baseline, then searches the
  inbox by date from `last_seen - 1h` (24 hours back if there is no
  `last_seen`), oldest first. If that backlog exceeds the limit, the
  position records the search progress (`recover_since`, `recover_ids`) and
  later calls continue it with status `ok` before switching to the new
  baseline. Nothing received between the old position and the new baseline is
  lost.
- **Concurrency.** Accounts are queried in parallel; a slow or failing account
  never blocks the others beyond the deadline.

### Providers

- **Gmail**: OAuth refresh token flow against `https://oauth2.googleapis.com/token`
  with the OAuth client stored in the `mcp-google` credential; the access token is cached until 2 minutes
  before it expires, and a `401` drops it and retries once. Changes come from
  `users.history.list` (`historyTypes=messageAdded`, `labelId=INBOX`), details
  from `users.messages.get` (`format=metadata`, headers From, To, Cc,
  Subject, Date, Message-ID; 8 in parallel). Baseline: `users.getProfile`
  `historyId`; when all history was read the position moves to the mailbox's
  current history id. Reset search: `messages.list` with
  `q=in:inbox after:<epoch>`.
- **JMAP**: session at `session-url` or `https://<host>/.well-known/jmap`,
  HTTP Basic auth (`username`, default `email`). `Email/changes` plus
  `Email/get` (back-reference to `/created`), filtered to the inbox mailbox
  found with `Mailbox/query` `role: inbox`. Baseline: `Email/get` with
  `ids: []`. Reset search: `Email/query` `inMailbox` and `after`, sorted by
  `receivedAt` ascending.
- **IMAP**: TLS (port 993 by default), `LOGIN` with `username` (default
  `email`), `EXAMINE INBOX` (read-only, no `\Seen` changes). Changes:
  `UID SEARCH UID <n+1>:*`, then `UID FETCH` of `ENVELOPE`, `INTERNALDATE`,
  `BODYSTRUCTURE` and a partial `BODY.PEEK[<text part>]`. Baseline:
  `UIDNEXT - 1`. Reset search: `SEARCH SINCE` (one day of slack for the
  server's time zone) filtered by `INTERNALDATE`. The connection is closed
  without `LOGOUT` so a stalled server cannot hold the answer.

## Contacts

`contacts_list`, `contacts_get`, `contacts_create` and `contacts_update` use
the Google People API for the most recently linked Google account (same token handling as
Gmail).

Contact:

```json
{
  "resource_name": "people/c123",
  "etag": "%EgUBAi43PRoEAQIFByIM...",
  "names": [{"display_name": "Anna Berger", "given_name": "Anna", "family_name": "Berger", "middle_name": "", "prefix": "", "suffix": ""}],
  "nicknames": ["Anni"],
  "phones": [{"value": "202 555 0142", "canonical": "+12025550142", "type": "mobile"}],
  "emails": [{"value": "anna@example.org", "type": "home"}],
  "organizations": [{"name": "Example College", "title": "Lecturer"}],
  "birthdays": [{"date": "--03-09"}, {"date": "1990-03-09", "text": "9 March"}],
  "addresses": [{"formatted": "1 Example Street\n20001 Washington", "city": "Washington", "postal_code": "20001", "country": "USA", "type": "home"}],
  "starred": true,
  "updated_at": "2026-11-02T10:20:30Z"
}
```

- `starred` is membership in `contactGroups/starred`.
- `updated_at` is the latest `updateTime` of the person's `CONTACT` sources.
- `deleted: true` appears only for deleted contacts in a sync.
- Birthday `date` is `YYYY-MM-DD` or `--MM-DD` (no year); empty if Google has
  only a year.

| Tool | Input | Output |
| --- | --- | --- |
| `contacts_list` | `page_size` (1-1000, default 200), `page_token`, `request_sync_token`, `sync_token` | `{contacts, next_page_token?, next_sync_token?}` |
| `contacts_get` | `resource_name` | Contact |
| `contacts_create` | `contact` (ContactInput) | Contact |
| `contacts_update` | `resource_name`, `etag`, `contact` (ContactInput) | Contact |

- **Sync.** A full sync pages with `request_sync_token: true`; the last page
  carries `next_sync_token`. Passing `sync_token` returns only changed
  contacts, deleted ones with `deleted: true` (a sync token request always asks
  for the next token). An expired token fails with an error containing
  `sync_token_expired`; run a full sync again.
- **ContactInput** has the fields of Contact without `resource_name`, `etag`,
  `updated_at` and `deleted`; every field is optional. A name's
  `display_name` is written as the unstructured name when no given, family or
  middle name is set. `starred` adds the contact to or removes it from
  `contactGroups/starred` (`contactGroups.members.modify`).
- **Update.** Only the fields present in `contact` are replaced
  (`updatePersonFields` is built from the present keys); an empty list clears
  a field. The `etag` must be the contact's current etag, otherwise the call
  fails with an error containing `etag_mismatch` (also for a `starred`-only
  update, which is checked against a fresh read). After a starred change the
  contact is read again, so the returned etag is current.

## moodle_assignments

Assignments of the linked Moodle account (Moodle REST web services with the
mobile-app token: `core_webservice_get_site_info`,
`core_enrol_get_users_courses`, `mod_assign_get_assignments` in one call for
all courses, and `mod_assign_get_submission_status`, 6 in parallel).

Input: `course_id` (only this course; an error if not enrolled), `past_days`
(0-365, default 14).

Output:

```json
{
  "assignments": [
    {
      "course_id": 1, "course_name": "Math", "assignment_id": 11, "cmid": 111,
      "name": "Exercise 3",
      "due_at": "2026-12-09T12:00:00Z", "cutoff_at": "2026-12-10T12:00:00Z", "allow_from": "2026-12-05T12:00:00Z",
      "url": "https://elearning.example.at/mod/assign/view.php?id=111",
      "submission": {"status": "draft", "graded": false, "last_modified": "2026-12-05T12:00:00Z"}
    }
  ]
}
```

- Included: assignments whose due date is unset, in the future, or at most
  `past_days` days ago. Sorted by due date, earliest first; no due date last.
- `submission.status` is the user's or, for a team assignment without an own
  submission, the team's:

  | Status | Meaning |
  | --- | --- |
  | `submitted` | Submitted. |
  | `none`, `new`, `draft`, `reopened` | Moodle confirms that nothing is submitted: no attempt (`none`), or one that is open. |
  | `no_online_submission` | The assignment takes no submission in Moodle (`submissionsenabled` is false), for example a grade for work in class. |
  | `unknown` | Moodle did not say. It can be submitted or not. |

- `submission.reason` is there only for `unknown`: Moodle's error code when it
  refused the status of this assignment (for example `nopermissions`),
  `no_attempt_data` when its answer has nothing about the user's own
  submission (for example with a teacher's role in the course), or
  `unexpected_status: <status>` for a status the plugin doesn't know.
- `graded` is true when the grading status is `graded` or feedback carries a
  grade.
- When Moodle can't be reached for one of the assignments, the whole call
  fails.
- Unset dates are omitted.

## moodle_submit_text

Saves an online text submission for an assignment of the linked Moodle
account (`mod_assign_save_submission`), replacing the current online text.

- Input: `{assignment_id, text, finalize?}`. `assignment_id` is the
  `assignment_id` from `moodle_assignments`; `text` is HTML or plain text, at
  most 200 000 bytes.
- By default the submission stays a draft that the user can review in Moodle.
  `finalize: true` also submits it for grading
  (`mod_assign_submit_for_grading`, accepting the submission statement), which
  usually cannot be undone.
- An assignment without drafts submits for grading on every save. The tool
  reads its settings first (`mod_assign_get_assignments`), refuses a draft
  request without writing, and with `finalize: true` does not call
  `mod_assign_submit_for_grading` again.
- Output: `{assignment_id, finalized, submission}` with the submission status
  read back afterwards (same shape as in `moodle_assignments`).
- A Moodle warning (for example "submissions are closed") is a tool error.
  The tool is annotated destructive, so clients ask before calling it.
- Submitted files are kept.

## moodle_submit_files

Uploads files as the file submission of an assignment of the linked Moodle
account. The files go to a new draft area of the user
(`webservice/upload.php`, which needs file upload enabled in the mobile web
service), then `mod_assign_save_submission` points the submission at that
draft area.

- Input: `{assignment_id, files, keep_existing?, finalize?}`. `files` holds 1-20
  entries `{name, content_base64}` or `{name, content_text}` (UTF-8 text files),
  at most 32 MiB together. For anything but small files, `content_base64` should
  be a ref from `gateway__upload_file` (see "File uploads" in the CLIProxyAPI fork's `docs/mcp-gateway.md`);
  inline base64 is limited by the 4 MiB request size. `name` is a plain file name (no folders, none of
  `/ \ : * ? " < > |`); names must be unique.
- Before writing, the tool reads the assignment's settings
  (`mod_assign_get_assignments` for all courses) and fails without changing
  anything if the assignment takes no files, if a file is over the
  assignment's size limit, or if the submission would have more files than
  allowed. Moodle would otherwise drop those files without a warning, after
  the old files are gone.
- By default the files replace all files of the submission. With
  `keep_existing: true` the current files are downloaded
  (`webservice/pluginfile.php`, token in the POST body, only from the linked
  site) and uploaded again next to the new ones; a new file with the same name
  replaces the old one. Kept files count toward the 32 MiB and the file count.
- The online text plugin saves whatever the request holds, so the tool sends
  the current online text back. It reads it with `moodlewssettingraw=1` and
  `moodlewssettingfileurl=0`, which return the stored text and format with
  `@@PLUGINFILE@@` references, so the text is saved back unchanged.
- Group assignments: files and text are read from the team submission, which
  is where Moodle saves them.
- `finalize` works as in `moodle_submit_text`. An assignment without drafts
  submits for grading on every save, so the tool requires `finalize: true`
  for it and does not call `mod_assign_submit_for_grading` again.
- Output: `{assignment_id, finalized, files, submission}`; `files` lists every
  file of the submission after saving (`{name, path?, size}`).
- After saving, the tool reads the submission back and fails, before
  finalizing, if a new or kept file is missing (for example a file type the
  assignment does not accept).
- Moodle requests carry the token in the body, and Go resends the body on 307
  and 308 redirects. Moodle requests therefore refuse redirects to another
  host and from https to http.

## Limits and follow-ups

- Gmail reset recovery lists at most 5000 inbox messages in the recovery
  window per call. A larger backlog after an expired history id (Gmail keeps
  history for about a week) could skip the oldest part of that window.
- Messages moved into the IMAP `INBOX` get new UIDs and are reported as new;
  in Gmail and JMAP only newly created messages count.
- IMAP accounts need implicit TLS; `STARTTLS` on port 143 is not supported.
- JMAP and IMAP have no shared session cache; every call fetches the JMAP
  session and opens a new IMAP connection.
