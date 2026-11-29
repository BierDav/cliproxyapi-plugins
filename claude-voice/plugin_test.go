package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func wav(rate, channels int, samples []int16) []byte {
	var b bytes.Buffer
	data := len(samples) * 2
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+data))
	b.WriteString("WAVEfmt ")
	_ = binary.Write(&b, binary.LittleEndian, uint32(16))
	_ = binary.Write(&b, binary.LittleEndian, uint16(1))
	_ = binary.Write(&b, binary.LittleEndian, uint16(channels))
	_ = binary.Write(&b, binary.LittleEndian, uint32(rate))
	_ = binary.Write(&b, binary.LittleEndian, uint32(rate*channels*2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(channels*2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(16))
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(data))
	for _, s := range samples {
		_ = binary.Write(&b, binary.LittleEndian, s)
	}
	return b.Bytes()
}

func TestWAVToPCM(t *testing.T) {
	in := []int16{1, -2, 300, -32768, 32767}
	pcm, err := wavToPCM(wav(16000, 1, in))
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range in {
		if got := int16(binary.LittleEndian.Uint16(pcm[i*2:])); got != s {
			t.Fatalf("sample %d = %d, want %d", i, got, s)
		}
	}
	stereo := make([]int16, 48000*2) // one second at 48 kHz, two channels
	for i := range stereo {
		stereo[i] = int16(100 * (i % 2))
	}
	pcm, err = wavToPCM(wav(48000, 2, stereo))
	if err != nil {
		t.Fatal(err)
	}
	if len(pcm) != 16000*2 {
		t.Fatalf("48 kHz stereo became %d bytes, want one second at 16 kHz", len(pcm))
	}
	if got := int16(binary.LittleEndian.Uint16(pcm[100:])); got != 50 {
		t.Fatalf("channels averaged to %d, want 50", got)
	}
	for _, bad := range [][]byte{[]byte("nope"), []byte("RIFF\x00\x00\x00\x00WAVE")} {
		if _, err := wavToPCM(bad); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
	eight := wav(16000, 1, nil)
	binary.LittleEndian.PutUint16(eight[34:], 8)
	if _, err := wavToPCM(eight); err == nil {
		t.Fatal("8-bit audio was accepted")
	}
}

func request(t *testing.T, format string, audio []byte, extra string) []byte {
	t.Helper()
	return []byte(fmt.Sprintf(`{"model":"claude-voice",%s"messages":[{"role":"user","content":[{"type":"text","text":"transcribe"},{"type":"input_audio","input_audio":{"format":%q,"data":%q}}]}]}`,
		extra, format, base64.StdEncoding.EncodeToString(audio)))
}

func TestParseJob(t *testing.T) {
	body := request(t, "wav", wav(16000, 1, []int16{1, 2, 3}), `"language":"de","keyterms":["Alexander Dickbauer","Steffanie Bieregger"],`)
	j, err := parseJob(body, body)
	if err != nil {
		t.Fatal(err)
	}
	if j.language != "de" || len(j.pcm) != 6 || strings.Join(j.keyterms, "|") != "Alexander Dickbauer|Steffanie Bieregger" {
		t.Fatalf("job = %+v", j)
	}
	// The translated payload may lose extra fields; the original request keeps them.
	stripped := request(t, "pcm16", []byte{1, 0, 2, 0}, "")
	j, err = parseJob(stripped, body)
	if err != nil || j.language != "de" || len(j.pcm) != 4 {
		t.Fatalf("job = %+v, %v", j, err)
	}
	j, err = parseJob(stripped, nil)
	if err != nil || j.language != "en" {
		t.Fatalf("default language: %+v, %v", j, err)
	}
	for name, bad := range map[string][]byte{
		"no audio":       []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
		"mp3":            request(t, "mp3", []byte{1, 2}, ""),
		"odd pcm":        request(t, "pcm16", []byte{1, 2, 3}, ""),
		"empty":          request(t, "pcm16", nil, ""),
		"bad language":   request(t, "pcm16", []byte{1, 0}, `"language":"de&x=1",`),
		"not base64 wav": []byte(`{"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"format":"wav","data":"%%%"}}]}]}`),
	} {
		if _, err := parseJob(bad, nil); err == nil {
			t.Errorf("%s was accepted", name)
		} else if s, ok := err.(*statusError); !ok || s.status/100 != 4 {
			t.Errorf("%s: %v is not a client error", name, err)
		}
	}
}

func TestKeyterms(t *testing.T) {
	if got := keytermsHeader([]string{"Prism", "Anna, Maria", "Prism", "Bürö", " ", "a  b"}); got != "Prism,Anna Maria,Br,a b" {
		t.Fatalf("keyterms = %q", got)
	}
	long := make([]string, 300)
	for i := range long {
		long[i] = fmt.Sprintf("word%d", i)
	}
	if got := keytermsHeader(long); len(got) > 1024 {
		t.Fatalf("keyterms are %d characters", len(got))
	}
}

func TestParseConfig(t *testing.T) {
	cfg, err := parseConfig([]byte("default_language: de\ncredential_provider: Claude\n"))
	if err != nil || cfg.Language != "de" || cfg.Provider != "claude" {
		t.Fatalf("config = %+v, %v", cfg, err)
	}
	if _, err := parseConfig([]byte("default_language: 'de x'")); err == nil {
		t.Fatal("a bad language was accepted")
	}
}

// fakeHost answers host.auth.list/get and collects the output stream.
type fakeHost struct {
	mu      sync.Mutex
	files   []pluginapi.HostAuthFileEntry
	creds   map[string]map[string]any
	emitted []string
	closed  chan string
}

func newFakeHost(t *testing.T) *fakeHost {
	f := &fakeHost{creds: map[string]map[string]any{}, closed: make(chan string, 1)}
	previous := hostCall
	hostCall = f.call
	t.Cleanup(func() { hostCall = previous })
	return f
}

func (f *fakeHost) add(index, provider string, cred map[string]any, entry pluginapi.HostAuthFileEntry) {
	entry.AuthIndex, entry.Provider, entry.Name = index, provider, index+".json"
	f.files = append(f.files, entry)
	f.creds[index] = cred
}

func (f *fakeHost) call(method string, payload any) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	args, _ := payload.(map[string]any)
	switch method {
	case pluginabi.MethodHostAuthList:
		return encode(map[string]any{"files": f.files}), nil
	case pluginabi.MethodHostAuthGet:
		cred, ok := f.creds[args["auth_index"].(string)]
		if !ok {
			return nil, fmt.Errorf("auth not found")
		}
		return encode(map[string]any{"auth_index": args["auth_index"], "json": cred}), nil
	case pluginabi.MethodHostStreamEmit:
		f.emitted = append(f.emitted, string(args["payload"].([]byte)))
		return encode(map[string]any{}), nil
	case pluginabi.MethodHostStreamClose:
		f.closed <- payload.(map[string]string)["error"]
		return encode(map[string]any{}), nil
	case pluginabi.MethodHostLog:
		return encode(map[string]any{}), nil
	}
	return nil, fmt.Errorf("unexpected host call %s", method)
}

// fakeVoice is the dictation server: it takes the token "good", checks the
// protocol and answers with two utterances.
type fakeVoice struct {
	mu       sync.Mutex
	tokens   []string
	language string
	keyterms string
	audio    int
	// interim makes the server write down each piece of audio as it comes.
	interim bool
}

func (v *fakeVoice) serve(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		v.mu.Lock()
		v.tokens = append(v.tokens, token)
		v.language = r.URL.Query().Get("language")
		v.keyterms = r.Header.Get("X-Config-Keyterms")
		v.mu.Unlock()
		if token != "good" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("encoding") != "linear16" || r.URL.Query().Get("sample_rate") != "16000" || r.Header.Get("X-App") != "cli" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if kind, msg, err := conn.ReadMessage(); err != nil || kind != websocket.TextMessage || string(msg) != keepAlive {
			t.Errorf("first frame = %q, %v; want KeepAlive", msg, err)
			return
		}
		for {
			kind, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.BinaryMessage {
				v.mu.Lock()
				v.audio += len(msg)
				interim := v.interim
				v.mu.Unlock()
				if interim {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"TranscriptText","data":"Ruf bitte"}`))
				}
				continue
			}
			if string(msg) == closeStream {
				break
			}
		}
		for _, m := range []string{
			`{"type":"TranscriptText","data":"Ruf bitte"}`,
			`{"type":"TranscriptText","data":"Ruf bitte Alexander Dickbauer an."}`,
			`{"type":"TranscriptEndpoint"}`,
			`{"type":"TranscriptText","data":"Danke. "}`,
		} {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(m))
		}
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	}))
	t.Cleanup(srv.Close)
	previous := voiceURL
	voiceURL = "ws" + strings.TrimPrefix(srv.URL, "http")
	t.Cleanup(func() { voiceURL = previous })
}

func executorRequest(t *testing.T, body []byte, stream string) []byte {
	return encode(map[string]any{"Model": "claude-voice", "Format": "openai", "Payload": body, "OriginalRequest": body,
		"stream_id": stream, "host_callback_id": "cb"})
}

func TestExecuteFallsThroughRefusedAccounts(t *testing.T) {
	configMu.Lock()
	config = pluginConfig{Language: "de", Provider: "claude"}
	configMu.Unlock()
	t.Cleanup(func() { _ = configure(nil) })
	h := newFakeHost(t)
	future := time.Now().Add(time.Hour).Format(time.RFC3339)
	past := time.Now().Add(-time.Hour).Format(time.RFC3339)
	h.add("expired", "claude", map[string]any{"access_token": "old", "expired": past}, pluginapi.HostAuthFileEntry{})
	h.add("disabled", "claude", map[string]any{"access_token": "good"}, pluginapi.HostAuthFileEntry{Disabled: true})
	h.add("cooling", "claude", map[string]any{"access_token": "good"}, pluginapi.HostAuthFileEntry{Unavailable: true})
	h.add("codex", "codex", map[string]any{"access_token": "good"}, pluginapi.HostAuthFileEntry{})
	h.add("signed-out", "claude", map[string]any{"access_token": "revoked", "expired": future}, pluginapi.HostAuthFileEntry{})
	h.add("alex", "claude", map[string]any{"access_token": "good", "expired": future, "prefix": "claude-alex"}, pluginapi.HostAuthFileEntry{})
	v := &fakeVoice{}
	v.serve(t)

	audio := wav(16000, 1, make([]int16, 16000)) // one second
	body := request(t, "wav", audio, `"keyterms":["Alexander Dickbauer"],`)
	// Rotation starts anywhere: every start must reach the good account.
	for range 3 {
		out, err := execute(pluginabi.MethodExecutorExecute, executorRequest(t, body, ""))
		if err != nil {
			t.Fatal(err)
		}
		resp := out.(executorResponse)
		var c struct {
			Choices []struct {
				Message struct{ Content string }
			}
		}
		if err := json.Unmarshal(resp.Payload, &c); err != nil || len(c.Choices) != 1 {
			t.Fatalf("payload = %s, %v", resp.Payload, err)
		}
		if got := c.Choices[0].Message.Content; got != "Ruf bitte Alexander Dickbauer an. Danke." {
			t.Fatalf("transcript = %q", got)
		}
		if resp.Attribution == nil || resp.Attribution.AuthIndex != "alex" || resp.Attribution.Source != "claude-alex" {
			t.Fatalf("attribution = %+v", resp.Attribution)
		}
		if timing := resp.Headers.Get(timingHeader); !strings.Contains(timing, "sent=") || !strings.Contains(timing, "endpoint=") || !strings.Contains(timing, "done=") {
			t.Fatalf("timing = %q", timing)
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, tok := range v.tokens {
		if tok != "good" && tok != "revoked" {
			t.Fatalf("a skipped account was used: token %q", tok)
		}
	}
	if v.language != "de" || v.keyterms != "Alexander Dickbauer" || v.audio != 3*32000 {
		t.Fatalf("server saw language %q, keyterms %q, %d audio bytes", v.language, v.keyterms, v.audio)
	}
}

func TestExecuteStream(t *testing.T) {
	h := newFakeHost(t)
	h.add("alex", "claude", map[string]any{"access_token": "good"}, pluginapi.HostAuthFileEntry{})
	(&fakeVoice{}).serve(t)
	body := request(t, "pcm16", make([]byte, 3200), "")
	out, err := execute(pluginabi.MethodExecutorExecuteStream, executorRequest(t, body, "s1"))
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["headers"].(http.Header).Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream answer = %+v", out)
	}
	select {
	case msg := <-h.closed:
		if msg != "" {
			t.Fatalf("stream closed with %q", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream never closed")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	all := strings.Join(h.emitted, "")
	if !strings.Contains(all, `"content":"Ruf bitte Alexander Dickbauer an. Danke."`) || !strings.HasSuffix(all, "data: [DONE]\n\n") {
		t.Fatalf("stream = %s", all)
	}
}

func TestExecuteWithoutAccounts(t *testing.T) {
	h := newFakeHost(t)
	h.add("codex", "codex", map[string]any{"access_token": "good"}, pluginapi.HostAuthFileEntry{})
	_, err := execute(pluginabi.MethodExecutorExecute, executorRequest(t, request(t, "pcm16", []byte{0, 0}, ""), ""))
	if s, ok := err.(*statusError); !ok || s.status != 503 {
		t.Fatalf("error = %v, want 503", err)
	}
	_, err = execute(pluginabi.MethodExecutorExecute, encode(map[string]any{"Model": "gpt-4o"}))
	if s, ok := err.(*statusError); !ok || s.status != 404 {
		t.Fatalf("another model: %v, want 404", err)
	}
}

func TestRouteModel(t *testing.T) {
	for _, m := range []string{"claude-voice", "Claude-Voice", "claude-voice/claude-voice"} {
		out, err := plugin.Dispatch(pluginabi.MethodModelRoute, encode(map[string]any{"RequestedModel": m}))
		if err != nil {
			t.Fatal(err)
		}
		if r := out.(modelRoute); !r.Handled || r.TargetKind != "self" {
			t.Fatalf("%s routes %+v", m, r)
		}
	}
	out, _ := plugin.Dispatch(pluginabi.MethodModelRoute, encode(map[string]any{"RequestedModel": "claude-sonnet-5-5"}))
	if out.(modelRoute).Handled {
		t.Fatal("another model was claimed")
	}
}

func TestStaticModel(t *testing.T) {
	out, err := plugin.Dispatch(pluginabi.MethodModelStatic, nil)
	if err != nil {
		t.Fatal(err)
	}
	models := out.(pluginapi.ModelResponse).Models
	if len(models) != 1 || models[0].ID != "claude-voice" {
		t.Fatalf("models = %+v", models)
	}
}

func TestVoiceSession(t *testing.T) {
	configMu.Lock()
	config = pluginConfig{Language: "de", Provider: "claude"}
	configMu.Unlock()
	t.Cleanup(func() { _ = configure(nil) })
	h := newFakeHost(t)
	h.add("alex", "claude", map[string]any{"access_token": "good", "prefix": "claude-alex"}, pluginapi.HostAuthFileEntry{})
	v := &fakeVoice{interim: true}
	v.serve(t)

	piece := func(id string, seq int, final bool, samples int) (string, error) {
		t.Helper()
		extra := fmt.Sprintf(`"voice_session":{"id":%q,"seq":%d,"final":%t},`, id, seq, final)
		var body []byte
		if samples == 0 {
			body = []byte(fmt.Sprintf(`{"model":"claude-voice",%s"messages":[{"role":"user","content":[]}]}`, extra))
		} else {
			body = request(t, "pcm16", make([]byte, samples*2), extra)
		}
		out, err := execute(pluginabi.MethodExecutorExecute, executorRequest(t, body, ""))
		if err != nil {
			return "", err
		}
		var c struct {
			Choices []struct {
				Message struct{ Content string }
			}
		}
		if err := json.Unmarshal(out.(executorResponse).Payload, &c); err != nil || len(c.Choices) != 1 {
			t.Fatalf("payload = %s, %v", out.(executorResponse).Payload, err)
		}
		return c.Choices[0].Message.Content, nil
	}
	status := func(err error) int {
		var s *statusError
		if errors.As(err, &s) {
			return s.status
		}
		return 0
	}

	// Opened before anything is said, then fed as the user talks.
	if text, err := piece("a", 0, false, 0); err != nil || text != "" {
		t.Fatalf("open = %q, %v", text, err)
	}
	if _, err := piece("a", 1, false, 8000); err != nil {
		t.Fatal(err)
	}
	// What was heard so far comes back while the user is still talking.
	deadline := time.Now().Add(2 * time.Second)
	text := ""
	for text != "Ruf bitte" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		var err error
		if text, err = piece("a", 1, false, 8000); err != nil { // a retry adds nothing
			t.Fatal(err)
		}
	}
	if text != "Ruf bitte" {
		t.Fatalf("interim = %q", text)
	}
	if _, err := piece("a", 3, false, 8000); status(err) != 409 {
		t.Fatalf("a piece out of order: %v", err)
	}
	text, err := piece("a", 2, true, 8000)
	if err != nil || text != "Ruf bitte Alexander Dickbauer an. Danke." {
		t.Fatalf("final = %q, %v", text, err)
	}
	v.mu.Lock()
	audio := v.audio
	v.mu.Unlock()
	if audio != 2*8000*2 {
		t.Fatalf("server got %d audio bytes, want the two pieces once each", audio)
	}
	// The session is over: more of it is unknown, so the client sends the utterance whole.
	if _, err := piece("a", 3, false, 8000); status(err) != 409 {
		t.Fatalf("after the end: %v", err)
	}
	if _, err := piece("never-opened", 5, false, 8000); status(err) != 409 {
		t.Fatalf("an unknown session: %v", err)
	}

	// A session that goes quiet is closed.
	if _, err := piece("b", 0, false, 0); err != nil {
		t.Fatal(err)
	}
	reapOnce(time.Now().Add(sessionIdle + time.Second))
	if _, err := piece("b", 1, false, 8000); status(err) != 409 {
		t.Fatalf("a quiet session is still open: %v", err)
	}
}
