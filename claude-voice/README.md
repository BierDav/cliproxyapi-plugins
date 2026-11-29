# Claude Voice

This C-ABI plugin runs inside the CLIProxyAPI host and turns the dictation
Claude Code uses (Anthropic's `voice_stream` WebSocket) into speech to text on
Chat Completions. It brings no credentials of its own: each request runs on one
of the host's Claude OAuth accounts (Claude Pro or Max), chosen per request.

Build with Go 1.26+ and a C compiler:

```sh
make test
make build   # dist/cliproxyapi-claude-voice.so
```

Install the library at `/data/plugins/linux/<amd64-or-arm64>/cliproxyapi-claude-voice.so`
and enable `plugins.enabled: true` and `plugins.configs.cliproxyapi-claude-voice.enabled: true`.

```yaml
plugins:
  configs:
    cliproxyapi-claude-voice:
      enabled: true
      default_language: de        # for requests that name no language (default en)
      credential_provider: claude # whose accounts transcribe (default claude)
```

## Requests

Send the audio as an `input_audio` part to `POST /v1/chat/completions` with the
model `claude-voice`. The answer's message is the transcript; `stream: true`
sends it as one delta.

```json
{
  "model": "claude-voice",
  "language": "de",
  "keyterms": ["Ada Lovelace", "Kubernetes"],
  "messages": [{"role": "user", "content": [
    {"type": "input_audio", "input_audio": {"format": "wav", "data": "<base64>"}}
  ]}]
}
```

- `format` is `wav` (16-bit PCM, any rate and channel count; it is mixed down
  to mono and resampled to 16 kHz) or `pcm16` (raw 16 kHz mono 16-bit). Up to
  ten minutes per request.
- `language` is a language tag such as `en` or `de`. German also transcribes
  English and mixed speech well.
- `keyterms` are names and terms the recognizer should expect, sent as Claude
  Code sends them (`x-config-keyterms`: printable ASCII, at most 1024
  characters, the first terms first).

The transcript is punctuated and writes numbers as digits. Spoken formatting
("in quotes", "new paragraph") is written out as said; clean it up in the
client if needed.

## Accounts

A model router claims `claude-voice` and runs it on this plugin's executor
without a host-selected credential. The executor lists the host's credentials
(`host.auth.list`), keeps the ones of `credential_provider` that are neither
disabled nor cooling down, and starts one account further each request. It
reads an account's current access token (`host.auth.get`) and skips it when the
token has expired; the host refreshes tokens, the plugin never refreshes or
saves one. An account the dictation server refuses (HTTP 401, 403 or 429) gives
way to the next. The answer reports the account that transcribed as the
request's usage attribution.

The audio goes to the server as fast as it accepts it, so a request takes
about one to two seconds after the upload, whatever the utterance's length.
