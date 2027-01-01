# Gemini Free provider

CLIProxyAPI enrolls a Google account and provisions a project for the Gemini
Developer API. It creates or reuses one project for that Google account and
OAuth client, checks that Cloud Billing is unlinked, and creates a service
account bound API key restricted to Gemini. It runs a small generation request
before saving the key. Unless Vertex AI models are configured, Google Cloud
OAuth tokens are used only during enrollment and are kept in memory.

## Gateway setup

Build with `make -C gemini-free build` on the gateway's architecture and
install `dist/cliproxyapi-gemini-free.so` into the CLIProxyAPI plugin directory.

In Google Cloud, set up one OAuth client of type **Web application** for the
gateway. Register the exact redirect URI
`https://ai.example.com/v0/management/oauth-callback` (substitute your own
gateway origin if different). For a private gateway using an external app in
Testing, add each enrolling account as a test user. The app requests
`openid`, `email` and `https://www.googleapis.com/auth/cloud-platform`.
Enable the Cloud Resource Manager, Cloud Billing, Service Usage, IAM and API Keys
APIs in the OAuth client's project. Each enrolling account needs permission to
create and manage its own project.

Set `CLIPROXY_GEMINI_FREE_OAUTH_CLIENT_SECRET` in the gateway process
environment. Configure the client ID and origin in CLIProxyAPI:

```yaml
plugins:
  enabled: true
  configs:
    cliproxyapi-gemini-free:
      enabled: true
      oauth_client_id: YOUR_CLIENT_ID.apps.googleusercontent.com
      public_base_url: https://ai.example.com
      pool: gcp
      models: gemini-4-hydrogen
      transcribe_models: gemini-transcribe-1
      vertex_models: gemini-4-neon
      vertex_credit: "269.43"
```

`models` is a comma-separated list of Gemini models that every enrolled
account serves. It defaults to `gemini-3.1-flash-lite`. Only models the Free
tier allows are useful here; Google rejects the others with a quota of 0.
`pool` is the shared model prefix and defaults to `gcp`.
`transcribe_models` lists the speech-to-text models, which every enrolled
account serves too (see "Speech to text"). It defaults to
`gemini-transcribe-1`.

`vertex_models` lists models served through Vertex AI, for example with Google
Cloud trial credits. It is empty by default. When it is set, enrollment also
requests offline access and saves the account's Google refresh token. After
the Free tier key is set up, the plugin asks Cloud Billing for the projects
linked to the account's billing accounts and picks one, preferring one where
billing is enabled, then the newest.
It enables the Vertex AI API there and saves the project with the credential.
Requests then call Vertex AI's global endpoint as the signed-in user, so no API
or service account key is needed, which new projects' default organization
policies often forbid. An account whose billing is linked but not yet paid up
is still enrolled; its Vertex AI requests fail until billing works. Accounts
without a billed project serve only the Free tier models. Re-enroll existing
accounts after setting `vertex_models`. Vertex AI models also need
`vertex_credit`, since requests the credit doesn't cover are refused (see
"No charges beyond the credit").

`vertex_credit` is each account's Google Cloud credit in its billing currency,
as the credits page of Cloud Billing shows it (the $300 trial is €269.43 in
EUR accounts). With it set, the plugin's quota reports the remaining credit
and when it ends. Google offers no API for credit balances, so the plugin
derives both:

- **Credit used.** On the first quota read for an account, the plugin enables
  the Pub/Sub, Billing Budget and Cloud Logging APIs in the Vertex AI project.
  It then creates two budgets on the project's billing account, both counting
  from 2 January 2017, the earliest start Cloud Billing accepts, so they cover
  everything since the account opened. `CLIProxy credits` counts cost before
  credits, and `CLIProxy credits after promotions` counts cost after
  promotional credits such as the free trial. The difference is what the
  credit has paid. Cost the credit does not cover, such as Gemini API usage,
  which the trial no longer pays for, is not counted. Both budgets publish to
  the `cliproxy-credit` Pub/Sub topic in the same project. Cloud Billing does
  this a few times a day, so the figure lags real spend by hours. Until both
  budgets have reported, the quota shows the full credit. Budgets created by
  earlier versions, which counted only from the day tracking started, are
  updated in place. The amount of `CLIProxy credits` can be changed in Google
  Cloud, and the next report uses it.
- **End date.** The free trial ends 90 days after it starts, or when its
  credit runs out. The plugin reads the audit logs of the billing account's
  projects for the first time a project was linked to that billing account,
  which happens when the trial starts, and reports the trial's end as the
  quota's reset time. After that date, or once Google closes the billing
  account, the quota shows no credit left. Audit logs are kept for 400 days.
  If the start can't be found, the quota shows no end date.

## No charges beyond the credit

Google keeps serving a paid billing account whose credit is used up and
charges its payment method. Its spend caps count cost before credits and start
again every month, so they don't prevent that. The plugin therefore checks the
credit before every Vertex AI request, and refuses the request with HTTP 429
unless the credit is known to cover it. The gateway then tries the next
account. A request is refused when:

- the credit left, minus usage Cloud Billing has not reported yet, is down to
  a reserve of 10% of the credit;
- the free trial has ended, ends within an hour, or its end date is unknown;
- the billing account is closed; or
- the credit can't be read, or Cloud Billing's last report is over 12 hours
  old. It normally reports several times a day. A new account therefore serves
  Vertex AI models only after the first report.

The plugin reads the credit at most every five minutes. In between it adds up
the tokens of each response at prices above Gemini 4 Neon's. Google can take a
day to report usage, so the plugin also counts its own usage from the 24 hours
before the last report. An account close to its reserve can therefore pause
early and resume later. Raise the prices in `guard.go` before serving a more
expensive model. This count is in memory, so the reserve covers a gateway
restart and requests still running.

The check covers what this plugin sends. Other usage on the same billing
account can still be charged. Free tier models and token counts are free and
not checked.

## Enroll and use an account

On the credentials page, start **Gemini Free** sign-in, then choose or sign
in to the Google account in the browser and authorize the gateway. Repeat
for each account. Keep the credentials page open while the gateway polls
Google Cloud and saves the credential. The management API also supports
`GET /v0/management/gemini-free-auth-url` followed by polling
`GET /v0/management/get-auth-status?state=<state>`.

If Google requires AI Studio terms acceptance or phone verification, complete
the prompt using the enrolled account and start enrollment again. Google does
not provide a public API for this step. Re-enrollment reuses the project and
key if they're already set up.

Every account serves each configured model as `<pool>/<model>`, for example
`gcp/gemini-4-hydrogen`. The gateway pools the accounts behind that ID and
moves to the next account when one hits its quota. The plugin accepts native
Gemini, OpenAI Chat Completions and OpenAI Responses requests.
Enrollment still checks each new key with `gemini-3.1-flash-lite`.
The plugin checks billing at enrollment; keep billing unlinked on the project
to continue using the Free tier.

## Speech to text

`<pool>/gemini-transcribe-1` writes speech down with the accounts' existing
keys; accounts enrolled earlier need no new sign-in. Send it to
`POST /v1/chat/completions` as an `input_audio` part, the same request that
[Claude Voice](../claude-voice/README.md#requests) takes. The answer's message
is the transcript; `stream: true` sends it as one delta.

```json
{
  "model": "gcp/gemini-transcribe-1",
  "keyterms": ["Ada Lovelace", "Kubernetes"],
  "messages": [{"role": "user", "content": [
    {"type": "input_audio", "input_audio": {"format": "wav", "data": "<base64>"}}
  ]}]
}
```

- `format` is `wav` (16-bit PCM, any rate and channel count) or `pcm16` (raw
  16 kHz mono 16-bit), up to seven minutes per request.
- `language` is a hint such as `de` or `en-US`. Without it Google detects the
  language, also when it changes mid-sentence.
- `keyterms` are names and terms to expect, up to 1000.
- `transcription_mode` is `smart` (the default: no filler words or false
  starts, self-corrections applied) or `verbatim`.
- `voice_session` sends an utterance in pieces while it is said, as for
  [Claude Voice](../claude-voice/README.md#voice-sessions). Gemini transcribes
  it whole, so pieces before the final one answer with an empty message. The
  plugin keeps the audio in memory until the transcript is there, or for 45
  seconds without a new piece.

Requests are sent with `store: false`, so Google does not keep them as
interactions. Google's Free tier allows each project 300 requests a day for
this model (December 2026); when an account has used them up, the gateway moves
to the next, also in the middle of a voice session.

## HTTP 429 and cooldown

The plugin enables cooldown for its credentials. If Google rejects a request
before it streams any output, the gateway can try another eligible credential
for that model. When Google supplies `Retry-After` or a structured retry delay,
the plugin passes it to the gateway. Without a hint, the gateway applies its
usual per-model backoff. The plugin also includes Google's quota metric and
limit ID when it can identify them in the error details.

Set `routing.retry.request-retry` above zero and allow enough time under
`routing.retry.max-retry-interval` (in seconds) for the gateway to wait between
retry rounds. For example, a 60-second allowance lets it wait through a
one-minute cooldown if the client and reverse proxy can keep the request open.
Vertex AI can still return 429 during shared-capacity contention. A fixed
request rate cannot guarantee availability on shared capacity.
