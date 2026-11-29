package main

import (
	"context"
	"sync"
	"time"
)

// A voice session streams one dictation in pieces, so it is written down
// while the user is still talking, as Claude Code does: the client sends
// each new piece of audio as soon as it has it, in requests that name the
// session (voice_session: {id, seq, final}), and the plugin keeps one
// dictation stream open across them. Each answer is what was heard so far;
// the final one is the whole transcript. The stream opens with the first
// request (seq 0, which may have no audio, to open it before the user
// speaks), so neither dialing nor the server's work waits for the end.
//
// Sessions live in this plugin's memory, so a client that is told the session
// is unknown (another gateway took over, it idled out) sends the whole
// utterance in one request instead.

// sessionRef is the voice_session a request names.
type sessionRef struct {
	ID    string
	Seq   int
	Final bool
}

type session struct {
	mu     sync.Mutex
	stream *stream
	acc    account
	seq    int
	audio  int
	last   time.Time
}

const (
	// sessionIdle closes a session that hears nothing more for this long.
	sessionIdle = 45 * time.Second
	// maxSessions bounds the streams the plugin holds open at once.
	maxSessions = 64
)

var (
	sessionsMu sync.Mutex
	sessions   = map[string]*session{}
	reaperOnce sync.Once
)

// runSession adds the request's audio to its session and answers with what
// was heard so far, or with all of it when the request is the final one.
func runSession(ctx context.Context, callback string, j job) (string, account, error) {
	ref := j.session
	reaperOnce.Do(func() { go reap() })
	sessionsMu.Lock()
	s := sessions[ref.ID]
	sessionsMu.Unlock()
	if s == nil {
		if ref.Seq != 0 {
			return "", account{}, newStatusError(409, "Unknown voice session; send the whole utterance")
		}
		var st *stream
		acc, err := withAnyAccount(ctx, callback, func(a account) error {
			var err error
			st, err = openStream(ctx, a.token, j.language, j.keyterms, j.trace)
			return err
		})
		if err != nil {
			return "", account{}, err
		}
		fresh := &session{stream: st, acc: acc, seq: -1, last: time.Now()}
		sessionsMu.Lock()
		switch {
		case sessions[ref.ID] != nil:
			// The same first request twice: keep the stream that was first.
			st.close()
			s = sessions[ref.ID]
		case len(sessions) >= maxSessions:
			sessionsMu.Unlock()
			st.close()
			return "", account{}, newStatusError(503, "Too many open voice sessions")
		default:
			sessions[ref.ID] = fresh
			s = fresh
		}
		sessionsMu.Unlock()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.stream.trace.Store(j.trace)
	switch {
	case ref.Seq == s.seq:
		// A retry of the last piece: its audio is in already.
	case ref.Seq == s.seq+1:
		if s.audio+len(j.pcm) > maxAudio {
			drop(ref.ID, s)
			return "", s.acc, newStatusError(413, "The voice session is longer than ten minutes")
		}
		if err := s.stream.send(j.pcm); err != nil {
			drop(ref.ID, s)
			return "", s.acc, newStatusError(502, "Claude's dictation stream broke: %v", err)
		}
		s.audio += len(j.pcm)
		s.seq = ref.Seq
	default:
		return "", s.acc, newStatusError(409, "Voice session piece %d is out of order (the last was %d); send the whole utterance", ref.Seq, s.seq)
	}
	s.last = time.Now()
	if !ref.Final {
		select {
		case <-s.stream.ended:
			// The server ended the stream before the client did.
			drop(ref.ID, s)
			text, err := s.stream.finish(ctx)
			if err != nil {
				return "", s.acc, err
			}
			return text, s.acc, newStatusError(409, "Claude's dictation ended the voice session; send the whole utterance")
		default:
		}
		return s.stream.text(), s.acc, nil
	}
	drop(ref.ID, s)
	text, err := s.stream.finish(ctx)
	s.stream.close()
	return text, s.acc, err
}

// drop forgets a session (if it is still the one under id).
func drop(id string, s *session) {
	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	if sessions[id] == s {
		delete(sessions, id)
	}
}

// reap closes sessions that went quiet or whose stream the server ended.
func reap() {
	for range time.Tick(5 * time.Second) {
		reapOnce(time.Now())
	}
}

func reapOnce(now time.Time) {
	sessionsMu.Lock()
	var stale []*session
	for id, s := range sessions {
		if !s.mu.TryLock() {
			continue // in use
		}
		ended := false
		select {
		case <-s.stream.ended:
			ended = true
		default:
		}
		if ended || now.Sub(s.last) > sessionIdle {
			delete(sessions, id)
			stale = append(stale, s)
		}
		s.mu.Unlock()
	}
	sessionsMu.Unlock()
	for _, s := range stale {
		s.stream.close()
	}
}
