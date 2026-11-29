package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// voiceURL is Anthropic's dictation stream, as Claude Code uses it; tests
// point it at a local server.
var voiceURL = "wss://api.anthropic.com/api/ws/speech_to_text/voice_stream"

const sampleRate = 16000

// chunkBytes is 100 ms of audio, the size Claude Code sends.
const chunkBytes = sampleRate / 10 * 2

const (
	keepAlive   = `{"type":"KeepAlive"}`
	closeStream = `{"type":"CloseStream"}`
)

// refusedError is an upgrade the server refused, which another account may pass.
type refusedError struct{ status int }

func (e *refusedError) Error() string { return fmt.Sprintf("voice stream refused: HTTP %d", e.status) }

func streamURL(language string) string {
	q := url.Values{
		"encoding": {"linear16"}, "sample_rate": {"16000"}, "channels": {"1"},
		"endpointing_ms": {"300"}, "utterance_end_ms": {"1000"},
		"language": {language}, "use_conversation_engine": {"true"},
	}
	return voiceURL + "?" + q.Encode()
}

// keytermsHeader is the vocabulary as Claude Code sends it in x-config-keyterms:
// printable ASCII, no commas, no repeats, at most 1024 characters.
func keytermsHeader(terms []string) string {
	seen := map[string]bool{}
	var out []string
	length := 0
	for _, t := range terms {
		var b strings.Builder
		for _, r := range strings.ReplaceAll(t, ",", " ") {
			if r >= 0x20 && r <= 0x7e {
				b.WriteRune(r)
			}
		}
		t = strings.Join(strings.Fields(b.String()), " ")
		if t == "" || seen[t] {
			continue
		}
		add := len(t)
		if len(out) > 0 {
			add++
		}
		if length+add > 1024 {
			break
		}
		seen[t] = true
		out = append(out, t)
		length += add
	}
	return strings.Join(out, ",")
}

// transcribe streams the audio to the dictation server with token and
// returns what it heard, utterance by utterance.
func transcribe(ctx context.Context, token string, j job) (string, error) {
	header := http.Header{
		"Authorization":             {"Bearer " + token},
		"User-Agent":                {"claude-cli/2.1.332 (external, cli)"},
		"X-App":                     {"cli"},
		"Anthropic-Client-Platform": {"cli"},
	}
	if k := keytermsHeader(j.keyterms); k != "" {
		header.Set("X-Config-Keyterms", k)
	}
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	j.trace.mark("dial")
	conn, resp, err := dialer.DialContext(ctx, streamURL(j.language), header)
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
				return "", &refusedError{status: resp.StatusCode}
			}
			return "", newStatusError(502, "Claude's dictation refused the connection: HTTP %d", resp.StatusCode)
		}
		return "", fmt.Errorf("connect to Claude's dictation: %w", err)
	}
	defer conn.Close()
	j.trace.mark("open")
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(deadline)
		_ = conn.SetWriteDeadline(deadline)
	}

	results := make(chan result, 1)
	go read(conn, results, j.trace)

	send := func(kind int, data []byte) error { return conn.WriteMessage(kind, data) }
	if err := send(websocket.TextMessage, []byte(keepAlive)); err != nil {
		return "", fmt.Errorf("send to Claude's dictation: %w", err)
	}
	for i := 0; i < len(j.pcm); i += chunkBytes {
		end := min(i+chunkBytes, len(j.pcm))
		if err := send(websocket.BinaryMessage, j.pcm[i:end]); err != nil {
			return "", fmt.Errorf("send audio: %w", err)
		}
	}
	if err := send(websocket.TextMessage, []byte(closeStream)); err != nil {
		return "", fmt.Errorf("send to Claude's dictation: %w", err)
	}
	j.trace.mark("sent")
	select {
	case r := <-results:
		return r.text, r.err
	case <-ctx.Done():
		return "", newStatusError(504, "Claude's dictation did not finish in time")
	}
}

type result struct {
	text string
	err  error
}

// read collects the transcript until the server closes the stream: each
// TranscriptText replaces the current utterance, TranscriptEndpoint ends it.
func read(conn *websocket.Conn, out chan<- result, tr *trace) {
	var done []string
	current := ""
	finish := func(err error) {
		if c := strings.TrimSpace(current); c != "" {
			done = append(done, c)
		}
		out <- result{text: strings.Join(done, " "), err: err}
	}
	for {
		kind, data, err := conn.ReadMessage()
		if err != nil {
			tr.mark("close")
			var closed *websocket.CloseError
			if errors.As(err, &closed) && (closed.Code == websocket.CloseNormalClosure || closed.Code == websocket.CloseNoStatusReceived) {
				finish(nil)
				return
			}
			if len(done) > 0 || strings.TrimSpace(current) != "" {
				// The server may drop the connection right after the last words.
				finish(nil)
				return
			}
			finish(fmt.Errorf("read from Claude's dictation: %w", err))
			return
		}
		if kind != websocket.TextMessage {
			continue
		}
		var m struct {
			Type        string `json:"type"`
			Data        string `json:"data"`
			Description string `json:"description"`
			ErrorCode   string `json:"error_code"`
			Message     string `json:"message"`
		}
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.Type {
		case "TranscriptText", "TranscriptInterim":
			if current == "" {
				tr.mark("text")
			}
			current = m.Data
		case "TranscriptEndpoint":
			tr.mark("endpoint")
			if c := strings.TrimSpace(current); c != "" {
				done = append(done, c)
			}
			current = ""
		case "TranscriptError":
			reason := m.Description
			if reason == "" {
				reason = m.ErrorCode
			}
			finish(newStatusError(502, "Claude's dictation failed: %s", reason))
			return
		case "error":
			finish(newStatusError(502, "Claude's dictation failed: %s", m.Message))
			return
		}
	}
}

// trace notes when each step of a transcription happened, in milliseconds
// since the request came, for the X-Claude-Voice-Timing header and the log.
// A nil trace notes nothing.
type trace struct {
	mu    sync.Mutex
	start time.Time
	marks []string
}

func newTrace() *trace { return &trace{start: time.Now()} }

func (t *trace) mark(name string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.marks) < 32 {
		t.marks = append(t.marks, fmt.Sprintf("%s=%d", name, time.Since(t.start).Milliseconds()))
	}
}

func (t *trace) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.marks, " ")
}
