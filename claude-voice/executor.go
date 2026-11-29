package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/tidwall/gjson"
)

type execution struct {
	pluginapi.ExecutorRequest
	StreamID string `json:"stream_id"`
	Callback string `json:"host_callback_id"`
}

// executorResponse is pluginapi.ExecutorResponse with the usage attribution
// newer hosts read (the account that transcribed); older ones ignore it.
type executorResponse struct {
	Payload     []byte
	Headers     http.Header
	Attribution *usageAttribution `json:"attribution,omitempty"`
}

// usageAttribution names the credential that served a request, for the host's usage records.
type usageAttribution struct {
	AuthIndex string `json:"auth_index,omitempty"`
	AuthType  string `json:"auth_type,omitempty"`
	Source    string `json:"source,omitempty"`
}

// maxAudio bounds one request's audio: ten minutes at 16 kHz, 16 bits.
const maxAudio = 10 * 60 * sampleRate * 2

// job is what a request asks: the audio as 16 kHz mono PCM, the language and
// the vocabulary to expect.
type job struct {
	pcm      []byte
	language string
	keyterms []string
	// trace times the transcription (nil in tests that don't care).
	trace *trace
	// session is the voice session the audio belongs to, if any (session.go).
	session *sessionRef
}

// parseJob reads the newest input_audio part of an OpenAI Chat Completions
// request and its optional top-level language and keyterms fields.
func parseJob(payload, original []byte) (job, error) {
	body := payload
	if !gjson.GetBytes(body, "messages").IsArray() {
		body = original
	}
	var j job
	// Extra fields can be dropped from the translated payload; the client's own request has them.
	lookup := func(path string) gjson.Result {
		if v := gjson.GetBytes(original, path); v.Exists() {
			return v
		}
		return gjson.GetBytes(payload, path)
	}
	if ref := lookup("voice_session"); ref.Exists() {
		id := strings.TrimSpace(ref.Get("id").String())
		seq := ref.Get("seq")
		if id == "" || len(id) > 128 || !seq.Exists() || seq.Int() < 0 {
			return j, newStatusError(400, "voice_session needs an id and a seq from 0")
		}
		j.session = &sessionRef{ID: id, Seq: int(seq.Int()), Final: ref.Get("final").Bool()}
	}
	var audio gjson.Result
	messages := gjson.GetBytes(body, "messages").Array()
	for i := len(messages) - 1; i >= 0 && !audio.Exists(); i-- {
		for _, part := range messages[i].Get("content").Array() {
			if part.Get("type").String() == "input_audio" {
				audio = part.Get("input_audio")
			}
		}
	}
	if !audio.Exists() && j.session == nil {
		return j, newStatusError(400, "The request has no input_audio part")
	}
	if data := strings.TrimSpace(audio.Get("data").String()); data != "" || j.session == nil {
		pcm, err := decodeAudio(data, audio.Get("format").String())
		if err != nil {
			return j, err
		}
		j.pcm = pcm
	}
	// A piece of a voice session may be empty: the first opens the stream, the last ends it.
	if len(j.pcm) == 0 && j.session == nil {
		return j, newStatusError(400, "The audio is empty")
	}
	if len(j.pcm) > maxAudio {
		return j, newStatusError(413, "The audio is longer than ten minutes")
	}
	j.language = strings.TrimSpace(lookup("language").String())
	if j.language == "" {
		j.language = currentConfig().Language
	}
	if !validLanguage(j.language) {
		return j, newStatusError(400, "Invalid language %q", j.language)
	}
	for _, k := range lookup("keyterms").Array() {
		j.keyterms = append(j.keyterms, k.String())
	}
	return j, nil
}

// decodeAudio reads input_audio data: WAV (any rate and channels, made 16 kHz
// mono) or raw 16 kHz mono 16-bit PCM.
func decodeAudio(b64, format string) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, newStatusError(400, "input_audio.data is not base64")
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "wav", "":
		pcm, err := wavToPCM(data)
		if err != nil {
			return nil, newStatusError(400, "Unreadable WAV audio: %v", err)
		}
		return pcm, nil
	case "pcm16", "pcm", "linear16":
		if len(data)%2 != 0 {
			return nil, newStatusError(400, "PCM audio has an odd number of bytes")
		}
		return data, nil
	default:
		return nil, newStatusError(400, "Unsupported audio format %q; send wav or 16 kHz mono pcm16", format)
	}
}

func validLanguage(tag string) bool {
	if len(tag) == 0 || len(tag) > 16 {
		return false
	}
	for _, r := range tag {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

func execute(method string, raw []byte) (any, error) {
	var req execution
	if json.Unmarshal(raw, &req) != nil {
		return nil, fmt.Errorf("Invalid execution request")
	}
	stream := method == pluginabi.MethodExecutorExecuteStream
	if req.Model != "" && !strings.EqualFold(strings.TrimPrefix(req.Model, providerKey+"/"), modelID) {
		return nil, newStatusError(404, "unknown Claude Voice model %q", req.Model)
	}
	j, err := parseJob(req.Payload, req.OriginalRequest)
	if err != nil {
		return nil, err
	}
	if stream && req.StreamID == "" {
		return nil, fmt.Errorf("Missing output stream")
	}
	j.trace = newTrace()
	ctx, cancel := context.WithTimeout(context.Background(), transcribeTimeout(len(j.pcm)))
	defer cancel()
	var text string
	var account account
	if j.session != nil {
		text, account, err = runSession(ctx, req.Callback, j)
	} else {
		text, account, err = transcribeWithAnyAccount(ctx, req.Callback, j)
	}
	if err != nil {
		return nil, err
	}
	j.trace.mark("done")
	timing := j.trace.String()
	host().Log(req.Callback, "info", "Claude Voice transcribed", map[string]any{
		"audio_ms": len(j.pcm) * 1000 / (sampleRate * 2), "timing": timing, "auth_index": account.index})
	attribution := &usageAttribution{AuthIndex: account.index, AuthType: "oauth", Source: account.label}
	id := fmt.Sprintf("chatcmpl-voice-%d", time.Now().UnixNano())
	created := time.Now().Unix()
	if !stream {
		return executorResponse{Payload: completion(id, created, text),
			Headers: http.Header{"Content-Type": {"application/json"}, timingHeader: {timing}}, Attribution: attribution}, nil
	}
	go emitStream(req.StreamID, id, created, text)
	return map[string]any{"headers": http.Header{"Content-Type": {"text/event-stream"}, "Cache-Control": {"no-cache"}, timingHeader: {timing}},
		"attribution": attribution}, nil
}

// timingHeader tells the client when each step of its transcription
// happened: milliseconds since the request reached the plugin, for dialing
// Claude's dictation (dial), the open stream (open), all audio sent (sent),
// the first words of each utterance (text), each end of an utterance
// (endpoint), the server closing the stream (close) and the answer (done).
const timingHeader = "X-Claude-Voice-Timing"

// transcribeTimeout allows the audio's length (it is sent faster than real
// time, but the server may pace it) plus time to connect and finish.
func transcribeTimeout(pcmBytes int) time.Duration {
	return 30*time.Second + time.Duration(pcmBytes/(sampleRate*2))*time.Second
}

func completion(id string, created int64, text string) []byte {
	return encode(map[string]any{
		"id": id, "object": "chat.completion", "created": created, "model": modelID,
		"choices": []any{map[string]any{"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": text}}},
		"usage": map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
	})
}

// emitStream sends the transcript as one Chat Completions delta.
func emitStream(streamID, id string, created int64, text string) {
	ctx := context.Background()
	chunk := func(delta map[string]any, finish any) []byte {
		return encode(map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": modelID,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
	}
	for _, payload := range [][]byte{
		chunk(map[string]any{"role": "assistant", "content": text}, nil),
		chunk(map[string]any{}, "stop"),
		[]byte("[DONE]"),
	} {
		frame := append(append([]byte("data: "), payload...), '\n', '\n')
		if err := host().Emit(ctx, streamID, frame); err != nil {
			host().CloseOutput(ctx, streamID, "stream write failed")
			return
		}
	}
	host().CloseOutput(ctx, streamID, "")
}

// errNoAccount is returned when the host holds no usable account.
var errNoAccount = errors.New("no usable account")
