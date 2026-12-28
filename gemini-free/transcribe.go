package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/speech"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	translator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

const (
	// maxTranscribed keeps a request below Google's 20 MB, base64 included.
	maxTranscribed = 7 * 60 * speech.BytesPerSecond
	// maxVocabulary is how many custom vocabulary terms Google accepts.
	maxVocabulary = 1000
	// utteranceIdle forgets a voice session that hears nothing more for this long.
	utteranceIdle = 45 * time.Second
	// maxUtterances bounds the voice sessions kept in memory at once.
	maxUtterances = 64
)

// utterances holds the audio of voice sessions (speech.Session) until their
// final piece. Gemini transcribes an utterance whole, so the pieces only save
// the client the upload at the end. The host picks an account per request,
// so the audio stays until a transcript is there: when one account is out of
// quota, the next gets all of it.
type utterances struct {
	mu   sync.Mutex
	open map[string]*utterance
}

type utterance struct {
	request speech.Request
	seq     int
	expiry  *time.Timer
}

// add puts a piece into its session and returns everything said so far.
func (u *utterances) add(r speech.Request) (speech.Request, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	id := r.Session.ID
	s := u.open[id]
	if s == nil {
		if r.Session.Seq != 0 {
			return r, failure(http.StatusConflict, "Unknown voice session; send the whole utterance")
		}
		if len(u.open) >= maxUtterances {
			return r, failure(http.StatusServiceUnavailable, "Too many open voice sessions")
		}
		s = &utterance{request: speech.Request{Language: r.Language, Keyterms: r.Keyterms}, seq: -1}
		s.expiry = time.AfterFunc(utteranceIdle, func() { u.drop(id, s) })
		if u.open == nil {
			u.open = make(map[string]*utterance)
		}
		u.open[id] = s
	}
	switch r.Session.Seq {
	case s.seq: // sent again, by the client or for the next account: its audio is in already
	case s.seq + 1:
		if len(s.request.PCM)+len(r.PCM) > maxTranscribed {
			s.expiry.Stop()
			delete(u.open, id)
			return r, tooLong()
		}
		s.request.PCM = append(s.request.PCM, r.PCM...)
		s.seq = r.Session.Seq
	default:
		return r, failure(http.StatusConflict, fmt.Sprintf("Voice session piece %d is out of order (the last was %d); send the whole utterance", r.Session.Seq, s.seq))
	}
	s.expiry.Reset(utteranceIdle)
	whole := s.request
	whole.Session = r.Session
	return whole, nil
}

// drop forgets a session, if it is still s (or whichever it is, for nil).
func (u *utterances) drop(id string, s *utterance) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if held := u.open[id]; held != nil && (s == nil || held == s) {
		held.expiry.Stop()
		delete(u.open, id)
	}
}

func (u *utterances) clear() {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, s := range u.open {
		s.expiry.Stop()
	}
	clear(u.open)
}

func tooLong() error {
	return failure(http.StatusRequestEntityTooLarge, "The audio is longer than seven minutes")
}

type audioInput struct {
	Type     string `json:"type"`
	Data     []byte `json:"data"`
	MIMEType string `json:"mime_type"`
}

type transcriptionConfig struct {
	Mode          string   `json:"mode"`
	LanguageCodes []string `json:"language_codes"`
	Vocabulary    []string `json:"custom_vocabulary,omitempty"`
}

type interactionRequest struct {
	Model string `json:"model"`
	// Store is false: Google otherwise keeps the audio and the transcript.
	Store            bool         `json:"store"`
	Input            []audioInput `json:"input"`
	GenerationConfig struct {
		Transcription transcriptionConfig `json:"transcription_config"`
	} `json:"generation_config"`
}

type interaction struct {
	Status string
	Steps  []struct {
		Type    string
		Content []struct{ Type, Text string }
	}
	Usage struct {
		Input  int64 `json:"total_input_tokens"`
		Output int64 `json:"total_output_tokens"`
	}
}

func (i interaction) text() string {
	var b strings.Builder
	for _, step := range i.Steps {
		if step.Type != "model_output" {
			continue
		}
		for _, part := range step.Content {
			if part.Type == "text" {
				b.WriteString(part.Text)
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// vocabulary drops blank and repeated terms and the ones past Google's limit.
func vocabulary(terms []string) []string {
	seen := make(map[string]bool, len(terms))
	var out []string
	for _, term := range terms {
		term = strings.Join(strings.Fields(term), " ")
		if term == "" || seen[term] {
			continue
		}
		seen[term] = true
		if out = append(out, term); len(out) == maxVocabulary {
			break
		}
	}
	return out
}

func transcriptionRequest(key, model, mode string, r speech.Request) framework.HTTPRequest {
	body := interactionRequest{Model: model, Input: []audioInput{{Type: "audio", Data: speech.WAV(r.PCM), MIMEType: "audio/wav"}}}
	config := &body.GenerationConfig.Transcription
	// No language code means that Google detects it, also when it changes mid-sentence.
	config.Mode, config.LanguageCodes, config.Vocabulary = mode, []string{}, vocabulary(r.Keyterms)
	if r.Language != "" {
		config.LanguageCodes = append(config.LanguageCodes, r.Language)
	}
	raw, _ := json.Marshal(body)
	return framework.HTTPRequest{
		Method: http.MethodPost, URL: geminiAPI + "interactions",
		Headers: http.Header{"X-Goog-Api-Key": {key}, "Content-Type": {"application/json"}}, Body: raw,
	}
}

// transcribe answers a speech request (package speech) with its transcript as
// a Chat Completions message.
func (p *providerPlugin) transcribe(method string, r rpc, source translator.Format, key, model, alias string) (any, error) {
	if method == pluginabi.MethodExecutorCountTokens {
		return nil, failure(http.StatusNotImplemented, "Speech to text does not count tokens")
	}
	if source != translator.FormatOpenAI {
		return nil, failure(http.StatusBadRequest, "Send speech to Chat Completions")
	}
	stream := method == pluginabi.MethodExecutorExecuteStream
	if stream && r.StreamID == "" {
		return nil, failure(http.StatusInternalServerError, "Missing Gemini Free output stream")
	}
	mode := gjson.GetBytes(r.OriginalRequest, "transcription_mode").String()
	if mode == "" {
		mode = gjson.GetBytes(r.Payload, "transcription_mode").String()
	}
	switch mode {
	case "":
		mode = "smart"
	case "smart", "verbatim":
	default:
		return nil, failure(http.StatusBadRequest, "transcription_mode must be smart or verbatim")
	}
	request, err := speech.Parse(r.Payload, r.OriginalRequest)
	if err != nil {
		var refused *speech.Error
		if errors.As(err, &refused) {
			return nil, failure(refused.Status, refused.Message)
		}
		return nil, err
	}
	session := request.Session
	if session != nil {
		if request, err = p.utterances.add(request); err != nil {
			return nil, err
		}
	}
	if len(request.PCM) > maxTranscribed {
		return nil, tooLong()
	}
	var result interaction
	// Earlier pieces have no transcript yet, and silence needs none.
	if (session == nil || session.Final) && len(request.PCM) > 0 {
		started := time.Now()
		if err := p.call(r.HostCallbackID, "transcribe with Gemini Free", transcriptionRequest(key, model, mode, request), &result); err != nil {
			return nil, err
		}
		if result.Status != "" && result.Status != "completed" {
			return nil, failure(http.StatusBadGateway, "Google did not finish the transcript")
		}
		p.host.Log(r.HostCallbackID, "info", "Gemini transcribed", map[string]any{
			"model": model, "audio_ms": speech.Duration(request.PCM).Milliseconds(), "took_ms": time.Since(started).Milliseconds()})
	}
	if session != nil && session.Final {
		p.utterances.drop(session.ID, nil)
	}
	now := time.Now()
	id := fmt.Sprintf("chatcmpl-transcribe-%d", now.UnixNano())
	answer := func(object string, choice map[string]any) []byte {
		choice["index"] = 0
		raw, _ := json.Marshal(map[string]any{"id": id, "object": object, "created": now.Unix(), "model": alias, "choices": []any{choice},
			"usage": map[string]int64{"prompt_tokens": result.Usage.Input, "completion_tokens": result.Usage.Output, "total_tokens": result.Usage.Input + result.Usage.Output}})
		return raw
	}
	message := map[string]any{"role": "assistant", "content": result.text()}
	if !stream {
		return pluginapi.ExecutorResponse{Headers: http.Header{"Content-Type": {"application/json"}},
			Payload: answer("chat.completion", map[string]any{"message": message, "finish_reason": "stop"})}, nil
	}
	chunk := answer("chat.completion.chunk", map[string]any{"delta": message, "finish_reason": "stop"})
	go func() {
		ctx, failed := context.Background(), ""
		if p.host.Emit(ctx, r.StreamID, chunk) != nil {
			failed = "Could not send the transcript"
		}
		p.host.CloseOutput(ctx, r.StreamID, failed)
	}()
	return map[string]any{"headers": http.Header{"Content-Type": {"text/event-stream"}}}, nil
}
