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

## Timing

The audio goes to the server as fast as it accepts it. Opening the dictation
stream takes about 0.7 s, and the server writes down about four seconds of
audio per second, so one request answers 1 to 2.5 s after the upload. Every
answer has an `X-Claude-Voice-Timing` header, and the plugin logs the same at
info level: the milliseconds since the request reached the plugin at which the
stream was dialed (`dial`) and open (`open`), all audio was sent (`sent`),
each utterance's first words (`text`) and end (`endpoint`) arrived, the server
closed the stream (`close`) and the answer was ready (`done`).

## Voice sessions

To have speech written down while the user is still talking, as Claude Code
does, send it in pieces that name a session:

```json
{
  "model": "claude-voice",
  "language": "de",
  "keyterms": ["Ada Lovelace"],
  "voice_session": {"id": "4f1c…", "seq": 0, "final": false},
  "messages": [{"role": "user", "content": [
    {"type": "input_audio", "input_audio": {"format": "pcm16", "data": "<base64>"}}
  ]}]
}
```

- `seq` 0 opens the stream (with that request's `language` and `keyterms`) on
  one account; it may have no audio, to open the stream before the user
  speaks. Each later piece has the next `seq` and the audio recorded since the
  last one; send them one after the other.
- Each answer is what was heard so far. The piece with `final: true` (with or
  without audio) ends the session and answers with the whole transcript, about
  0.3 s after the last words, since the server has kept up.
- A piece sent again with the same `seq` adds nothing and answers with the
  transcript so far.
- HTTP 409 means the session is unknown (it idled out after 45 s, ended, or
  another gateway took over) or a piece is missing: send the whole utterance
  in one request instead. Sessions live in the plugin's memory, so every piece
  must reach the same gateway.
