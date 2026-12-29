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
	"sync/atomic"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework/speech"
	"github.com/gorilla/websocket"
)

// voiceURL is Anthropic's dictation stream, as Claude Code uses it; tests
// point it at a local server.
var voiceURL = "wss://api.anthropic.com/api/ws/speech_to_text/voice_stream"

const sampleRate = speech.SampleRate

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
	s, err := openStream(ctx, token, j.language, j.keyterms, j.trace)
	if err != nil {
		return "", err
	}
	defer s.close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = s.conn.SetReadDeadline(deadline)
	}
	if err := s.send(j.pcm); err != nil {
		return "", err
	}
	return s.finish(ctx)
}

// stream is one open dictation stream: audio goes in as it comes, the
// transcript so far can be read at any time, and finish ends it.
type stream struct {
	conn *websocket.Conn
	// trace is the timing of the request the stream is working for now.
	trace atomic.Pointer[trace]
	// wmu lets one writer at a time at the connection (audio, KeepAlive, CloseStream).
	wmu sync.Mutex
	// mu guards what the reader collected.
	mu      sync.Mutex
	done    []string
	current string
	err     error
	// ended is closed when the server has closed the stream (or it broke).
	ended     chan struct{}
	closeOnce sync.Once
}

// openStream dials Claude's dictation with token and starts reading the
// transcript and keeping the stream alive.
func openStream(ctx context.Context, token, language string, keyterms []string, tr *trace) (*stream, error) {
	header := http.Header{
		"Authorization":             {"Bearer " + token},
		"User-Agent":                {"claude-cli/2.1.332 (external, cli)"},
		"X-App":                     {"cli"},
		"Anthropic-Client-Platform": {"cli"},
	}
	if k := keytermsHeader(keyterms); k != "" {
		header.Set("X-Config-Keyterms", k)
	}
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	tr.mark("dial")
	conn, resp, err := dialer.DialContext(ctx, streamURL(language), header)
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
				return nil, &refusedError{status: resp.StatusCode}
			}
			return nil, newStatusError(502, "Claude's dictation refused the connection: HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("connect to Claude's dictation: %w", err)
	}
	tr.mark("open")
	s := &stream{conn: conn, ended: make(chan struct{})}
	s.trace.Store(tr)
	if err := s.write(websocket.TextMessage, []byte(keepAlive)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("send to Claude's dictation: %w", err)
	}
	go s.read()
	go s.keepAlive()
	return s, nil
}

func (s *stream) write(kind int, data []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return s.conn.WriteMessage(kind, data)
}

func (s *stream) mark(name string) { s.trace.Load().mark(name) }

// send passes audio on in 100 ms frames, as Claude Code does.
func (s *stream) send(pcm []byte) error {
	for i := 0; i < len(pcm); i += chunkBytes {
		if err := s.write(websocket.BinaryMessage, pcm[i:min(i+chunkBytes, len(pcm))]); err != nil {
			return fmt.Errorf("send audio: %w", err)
		}
	}
	return nil
}

// keepAlive tells the server every 8 s that the stream is still wanted, as
// Claude Code does while the user talks, until the stream ends.
func (s *stream) keepAlive() {
	tick := time.NewTicker(8 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-s.ended:
			return
		case <-tick.C:
			if s.write(websocket.TextMessage, []byte(keepAlive)) != nil {
				return
			}
		}
	}
}

// text is what was heard so far, the utterance in progress included.
func (s *stream) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return joinTranscript(s.done, s.current)
}

// finish asks the server for the rest of the transcript and waits for it.
func (s *stream) finish(ctx context.Context) (string, error) {
	if err := s.write(websocket.TextMessage, []byte(closeStream)); err != nil {
		return "", fmt.Errorf("send to Claude's dictation: %w", err)
	}
	s.mark("sent")
	select {
	case <-s.ended:
	case <-ctx.Done():
		return "", newStatusError(504, "Claude's dictation did not finish in time")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return joinTranscript(s.done, s.current), s.err
}

func (s *stream) close() {
	s.closeOnce.Do(func() { _ = s.conn.Close() })
}

func joinTranscript(done []string, current string) string {
	all := done
	if c := strings.TrimSpace(current); c != "" {
		all = append(append([]string(nil), done...), c)
	}
	return strings.Join(all, " ")
}

// read collects the transcript until the server closes the stream: each
// TranscriptText replaces the current utterance, TranscriptEndpoint ends it.
func (s *stream) read() {
	defer close(s.ended)
	heard := func() bool { return len(s.done) > 0 || strings.TrimSpace(s.current) != "" }
	fail := func(err error) {
		s.mu.Lock()
		s.err = err
		s.mu.Unlock()
	}
	for {
		kind, data, err := s.conn.ReadMessage()
		if err != nil {
			s.mark("close")
			var closed *websocket.CloseError
			if errors.As(err, &closed) && (closed.Code == websocket.CloseNormalClosure || closed.Code == websocket.CloseNoStatusReceived) {
				return
			}
			s.mu.Lock()
			ok := heard()
			s.mu.Unlock()
			// The server may drop the connection right after the last words.
			if !ok {
				fail(fmt.Errorf("read from Claude's dictation: %w", err))
			}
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
			s.mu.Lock()
			if s.current == "" {
				s.mark("text")
			}
			s.current = m.Data
			s.mu.Unlock()
		case "TranscriptEndpoint":
			s.mark("endpoint")
			s.mu.Lock()
			if c := strings.TrimSpace(s.current); c != "" {
				s.done = append(s.done, c)
			}
			s.current = ""
			s.mu.Unlock()
		case "TranscriptError":
			reason := m.Description
			if reason == "" {
				reason = m.ErrorCode
			}
			fail(newStatusError(502, "Claude's dictation failed: %s", reason))
			s.close()
			return
		case "error":
			fail(newStatusError(502, "Claude's dictation failed: %s", m.Message))
			s.close()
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
