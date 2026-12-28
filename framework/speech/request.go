// Package speech reads speech-to-text requests: an OpenAI Chat Completions
// request with an input_audio part, and the top-level fields language,
// keyterms and voice_session. Every speech plugin takes the same requests, so
// a client changes recognizers by changing the model.
package speech

import (
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

const (
	// SampleRate is the rate of all audio here: 16 kHz mono 16-bit PCM.
	SampleRate = 16000
	// BytesPerSecond is one second of that audio.
	BytesPerSecond = SampleRate * 2
	// MaxAudio bounds one request's audio: ten minutes.
	MaxAudio = 10 * 60 * BytesPerSecond
)

// Error is a request the client has to change, with its HTTP status.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

// StatusCode gives the error's HTTP status to the framework.
func (e *Error) StatusCode() int { return e.Status }

func refuse(status int, format string, args ...any) error {
	return &Error{Status: status, Message: fmt.Sprintf(format, args...)}
}

// Session is the voice_session a request names: one utterance sent in pieces
// while it is said.
type Session struct {
	ID    string
	Seq   int
	Final bool
}

// Request is what a client asks: the audio as 16 kHz mono PCM, the language
// (empty when it names none) and the vocabulary to expect.
type Request struct {
	PCM      []byte
	Language string
	Keyterms []string
	// Session is the voice session the audio belongs to, if any.
	Session *Session
}

// Duration is how long pcm plays.
func Duration(pcm []byte) time.Duration {
	return time.Duration(len(pcm)) * time.Second / BytesPerSecond
}

// Parse reads the newest input_audio part of a Chat Completions request and
// its optional top-level fields. payload is the request as the host
// translated it, original as the client sent it.
func Parse(payload, original []byte) (Request, error) {
	body := payload
	if !gjson.GetBytes(body, "messages").IsArray() {
		body = original
	}
	var r Request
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
			return r, refuse(400, "voice_session needs an id and a seq from 0")
		}
		r.Session = &Session{ID: id, Seq: int(seq.Int()), Final: ref.Get("final").Bool()}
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
	if !audio.Exists() && r.Session == nil {
		return r, refuse(400, "The request has no input_audio part")
	}
	if data := strings.TrimSpace(audio.Get("data").String()); data != "" || r.Session == nil {
		pcm, err := decodeAudio(data, audio.Get("format").String())
		if err != nil {
			return r, err
		}
		r.PCM = pcm
	}
	// A piece of a voice session may be empty: the first opens it, the last ends it.
	if len(r.PCM) == 0 && r.Session == nil {
		return r, refuse(400, "The audio is empty")
	}
	if len(r.PCM) > MaxAudio {
		return r, refuse(413, "The audio is longer than ten minutes")
	}
	r.Language = strings.TrimSpace(lookup("language").String())
	if r.Language != "" && !ValidLanguage(r.Language) {
		return r, refuse(400, "Invalid language %q", r.Language)
	}
	for _, k := range lookup("keyterms").Array() {
		r.Keyterms = append(r.Keyterms, k.String())
	}
	return r, nil
}

// decodeAudio reads input_audio data: WAV (any rate and channels, made 16 kHz
// mono) or raw 16 kHz mono 16-bit PCM.
func decodeAudio(b64, format string) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, refuse(400, "input_audio.data is not base64")
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "wav", "":
		pcm, err := PCM(data)
		if err != nil {
			return nil, refuse(400, "Unreadable WAV audio: %v", err)
		}
		return pcm, nil
	case "pcm16", "pcm", "linear16":
		if len(data)%2 != 0 {
			return nil, refuse(400, "PCM audio has an odd number of bytes")
		}
		return data, nil
	default:
		return nil, refuse(400, "Unsupported audio format %q; send wav or 16 kHz mono pcm16", format)
	}
}

// ValidLanguage reports whether tag looks like a language tag such as de or en-US.
func ValidLanguage(tag string) bool {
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
