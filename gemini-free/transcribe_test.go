package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/speech"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/tidwall/gjson"
)

const transcribeModel = defaultPool + "/" + defaultTranscribeModels

// google answers transcription requests; reply gives status and body.
type google struct {
	requests [][]byte
	keys     []string
	emitted  [][]byte
	closed   chan string
	reply    func(n int) (int, string)
}

func (g *google) provider(t *testing.T) *providerPlugin {
	t.Helper()
	g.closed = make(chan string, 1)
	return newProvider(framework.Host{Call: func(name string, input any) (json.RawMessage, error) {
		switch name {
		case pluginabi.MethodHostLog:
			return json.RawMessage(`{}`), nil
		case pluginabi.MethodHostStreamEmit:
			g.emitted = append(g.emitted, input.(map[string]any)["payload"].([]byte))
			return json.RawMessage(`{}`), nil
		case pluginabi.MethodHostStreamClose:
			g.closed <- input.(map[string]string)["error"]
			return json.RawMessage(`{}`), nil
		case pluginabi.MethodHostHTTPDo:
		default:
			return nil, fmt.Errorf("unexpected callback %s", name)
		}
		r := input.(map[string]any)
		if r["url"] != geminiAPI+"interactions" || r["method"] != http.MethodPost {
			return nil, fmt.Errorf("unexpected request %v %v", r["method"], r["url"])
		}
		g.requests = append(g.requests, r["body"].([]byte))
		g.keys = append(g.keys, r["headers"].(http.Header).Get("X-Goog-Api-Key"))
		status, body := 200, `{"status":"completed","steps":[{"type":"thought","content":[{"type":"text","text":"no"}]},{"type":"model_output","content":[{"type":"text","text":"Starte einen "},{"type":"text","text":"Thread."}]}],"usage":{"total_input_tokens":50,"total_output_tokens":4}}`
		if g.reply != nil {
			status, body = g.reply(len(g.requests))
		}
		return json.Marshal(framework.HTTPResponse{StatusCode: status, Body: []byte(body)})
	}})
}

func speechRequest(extra string, pcm []byte) []byte {
	return []byte(fmt.Sprintf(`{"model":%q,%s"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"format":"pcm16","data":%q}}]}]}`,
		transcribeModel, extra, base64.StdEncoding.EncodeToString(pcm)))
}

func piece(seq int, final bool, extra string, pcm []byte) []byte {
	return speechRequest(fmt.Sprintf(`%s"voice_session":{"id":"s","seq":%d,"final":%t},`, extra, seq, final), pcm)
}

func say(p *providerPlugin, method, key string, body []byte) (any, error) {
	c := credential{Type: provider, Project: "cliproxy-gf-0000000000000000", Email: "owner@example.test", Key: key}
	return p.execute(method, rpc{StreamID: "out", ExecutorRequest: pluginapi.ExecutorRequest{
		Model: transcribeModel, StorageJSON: c.auth().StorageJSON, SourceFormat: "openai", OriginalRequest: body, Payload: body}})
}

func heard(t *testing.T, result any, err error) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return gjson.GetBytes(result.(pluginapi.ExecutorResponse).Payload, "choices.0.message.content").String()
}

func status(err error) int {
	var coded interface{ StatusCode() int }
	var failed *framework.Error
	switch {
	case errors.As(err, &failed):
		return failed.HTTPStatus
	case errors.As(err, &coded):
		return coded.StatusCode()
	}
	return 0
}

func TestTranscribe(t *testing.T) {
	g := &google{}
	p := g.provider(t)
	result, err := say(p, pluginabi.MethodExecutorExecute, fakeKey, speechRequest(`"language":"de","keyterms":["Gboard"," T3  Code","Gboard",""],`, []byte{1, 0, 2, 0}))
	if got := heard(t, result, err); got != "Starte einen Thread." {
		t.Fatalf("transcript = %q", got)
	}
	payload := result.(pluginapi.ExecutorResponse).Payload
	if gjson.GetBytes(payload, "model").String() != transcribeModel || gjson.GetBytes(payload, "usage.total_tokens").Int() != 54 {
		t.Fatalf("answer = %s", payload)
	}
	sent := gjson.ParseBytes(g.requests[0])
	if sent.Get("model").String() != "gemini-transcribe-1" || sent.Get("store").Raw != "false" || g.keys[0] != fakeKey ||
		sent.Get("generation_config.transcription_config").Raw != `{"mode":"smart","language_codes":["de"],"custom_vocabulary":["Gboard","T3 Code"]}` ||
		sent.Get("input.0.type").String() != "audio" || sent.Get("input.0.mime_type").String() != "audio/wav" {
		t.Fatalf("request = %s", g.requests[0])
	}
	wav, _ := base64.StdEncoding.DecodeString(sent.Get("input.0.data").String())
	if pcm, err := speech.PCM(wav); err != nil || !bytes.Equal(pcm, []byte{1, 0, 2, 0}) {
		t.Fatalf("audio = %v, %v", pcm, err)
	}
	// Without a language, Google detects it.
	if _, err := say(p, pluginabi.MethodExecutorExecute, fakeKey, speechRequest(`"transcription_mode":"verbatim",`, []byte{1, 0})); err != nil {
		t.Fatal(err)
	}
	if raw := gjson.GetBytes(g.requests[1], "generation_config.transcription_config").Raw; raw != `{"mode":"verbatim","language_codes":[]}` {
		t.Fatalf("config = %s", raw)
	}
}

func TestTranscribeStream(t *testing.T) {
	g := &google{}
	if _, err := say(g.provider(t), pluginabi.MethodExecutorExecuteStream, fakeKey, speechRequest("", []byte{1, 0})); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-g.closed:
		if msg != "" || len(g.emitted) != 1 || gjson.GetBytes(g.emitted[0], "choices.0.delta.content").String() != "Starte einen Thread." {
			t.Fatalf("stream = %q %s", msg, g.emitted)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end")
	}
}

func TestVoiceSessionMovesToTheNextAccount(t *testing.T) {
	g := &google{reply: func(n int) (int, string) {
		if n == 1 {
			return 429, `{"error":{"status":"RESOURCE_EXHAUSTED"}}`
		}
		return 200, `{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"ja"}]}]}`
	}}
	p := g.provider(t)
	run := func(key string, body []byte) (any, error) { return say(p, pluginabi.MethodExecutorExecute, key, body) }
	for seq, body := range [][]byte{piece(0, false, `"language":"de","keyterms":["Prism"],`, []byte{1, 0}), piece(1, false, "", []byte{2, 0}), piece(1, false, "", []byte{2, 0})} {
		result, err := run("a", body)
		if got := heard(t, result, err); got != "" || len(g.requests) != 0 {
			t.Fatalf("request %d reached Google: %q", seq, got)
		}
	}
	last := piece(2, true, "", []byte{3, 0})
	if _, err := run("a", last); status(err) != 429 {
		t.Fatalf("err = %v", err)
	}
	result, err := run("b", last)
	if got := heard(t, result, err); got != "ja" || g.keys[1] != "b" {
		t.Fatalf("transcript = %q with keys %v", got, g.keys)
	}
	sent := gjson.ParseBytes(g.requests[1])
	wav, _ := base64.StdEncoding.DecodeString(sent.Get("input.0.data").String())
	if pcm, _ := speech.PCM(wav); !bytes.Equal(pcm, []byte{1, 0, 2, 0, 3, 0}) || sent.Get("generation_config.transcription_config.custom_vocabulary.0").String() != "Prism" {
		t.Fatalf("the next account got %v", pcm)
	}
	// It ended with its transcript, and a missing piece is not guessed.
	if _, err := run("a", piece(3, true, "", nil)); status(err) != 409 {
		t.Fatalf("ended session: %v", err)
	}
	if _, err := run("a", piece(0, false, "", []byte{1, 0})); err != nil {
		t.Fatal(err)
	}
	if _, err := run("a", piece(2, true, "", []byte{1, 0})); status(err) != 409 {
		t.Fatalf("missing piece: %v", err)
	}
	p.clearPending()
	if len(p.utterances.open) != 0 {
		t.Fatal("shutdown kept audio")
	}
}

func TestTranscribeRefusals(t *testing.T) {
	g := &google{reply: func(int) (int, string) { return 200, `{"status":"incomplete"}` }}
	p := g.provider(t)
	for name, c := range map[string]struct {
		method string
		body   []byte
		want   int
	}{
		"unfinished":         {pluginabi.MethodExecutorExecute, speechRequest("", []byte{1, 0}), 502},
		"bad mode":           {pluginabi.MethodExecutorExecute, speechRequest(`"transcription_mode":"x",`, []byte{1, 0}), 400},
		"no audio":           {pluginabi.MethodExecutorExecute, []byte(`{"messages":[]}`), 400},
		"too long":           {pluginabi.MethodExecutorExecute, speechRequest("", make([]byte, maxTranscribed+2)), 413},
		"too long in pieces": {pluginabi.MethodExecutorExecute, piece(0, false, "", make([]byte, maxTranscribed+2)), 413},
		"count":              {pluginabi.MethodExecutorCountTokens, speechRequest("", []byte{1, 0}), 501},
	} {
		if _, err := say(p, c.method, fakeKey, c.body); status(err) != c.want {
			t.Errorf("%s: %v (status %d), want %d", name, err, status(err), c.want)
		}
	}
	if err := p.configure([]byte("models: gemini-transcribe-1\n")); err == nil || !strings.Contains(err.Error(), "transcribe_models") {
		t.Fatalf("a transcription model was accepted as a chat model: %v", err)
	}
}

func TestVocabularyLimit(t *testing.T) {
	terms := make([]string, 1200)
	for i := range terms {
		terms[i] = fmt.Sprint("t", i)
	}
	if got := vocabulary(terms); len(got) != maxVocabulary {
		t.Fatalf("%d terms", len(got))
	}
}
