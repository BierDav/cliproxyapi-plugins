package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHomeserver answers the client API requests the relay makes, for one
// user in a number of rooms.
type fakeHomeserver struct {
	t     *testing.T
	rooms []string

	mu       sync.Mutex
	syncs    []url.Values
	filters  map[string]json.RawMessage
	gone     map[string]bool
	other    []string
	syncHold chan struct{}
}

func newFakeHomeserver(t *testing.T, rooms int) *fakeHomeserver {
	f := &fakeHomeserver{t: t, filters: map[string]json.RawMessage{}, gone: map[string]bool{}}
	for i := 0; i < rooms; i++ {
		f.rooms = append(f.rooms, fmt.Sprintf("!room%02d:example.org", i))
	}
	return f
}

func (f *fakeHomeserver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"errcode":"M_UNKNOWN_TOKEN","error":"unknown token"}`)
		return
	}
	writeJSON := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	path := r.URL.Path
	switch {
	case path == "/_matrix/client/v3/account/whoami":
		writeJSON(map[string]string{"user_id": "@alice:example.org", "device_id": "DEV"})
	case path == "/_matrix/client/v3/joined_rooms":
		writeJSON(map[string]any{"joined_rooms": f.rooms})
	case path == "/_matrix/client/v3/user/@alice:example.org/filter" && r.Method == http.MethodPost:
		body, _ := io.ReadAll(r.Body)
		// Like Ruma, reject a not_rooms that is not an array.
		var def struct {
			Room map[string]json.RawMessage `json:"room"`
		}
		_ = json.Unmarshal(body, &def)
		if notRooms, ok := def.Room["not_rooms"]; ok && !strings.HasPrefix(string(notRooms), "[") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"errcode":"M_BAD_JSON","error":"not_rooms must be an array"}`)
			return
		}
		f.mu.Lock()
		id := fmt.Sprintf("f%d", len(f.filters))
		f.filters[id] = body
		f.mu.Unlock()
		writeJSON(map[string]string{"filter_id": id})
	case path == "/_matrix/client/v3/sync":
		f.mu.Lock()
		f.syncs = append(f.syncs, r.URL.Query())
		n := len(f.syncs)
		hold := f.syncHold
		f.mu.Unlock()
		if hold != nil {
			<-hold
		}
		writeJSON(map[string]any{"next_batch": fmt.Sprintf("s%d", n), "rooms": map[string]any{"join": map[string]any{}}})
	case strings.HasPrefix(path, "/_matrix/client/v3/rooms/"):
		rest := strings.TrimPrefix(path, "/_matrix/client/v3/rooms/")
		roomID, tail, _ := strings.Cut(rest, "/")
		f.mu.Lock()
		gone := f.gone[roomID]
		f.mu.Unlock()
		if gone {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"errcode":"M_FORBIDDEN"}`)
			return
		}
		switch tail {
		case "state":
			writeJSON([]map[string]any{
				{"type": "m.room.create", "state_key": "", "content": map[string]any{}},
				{"type": "m.room.member", "state_key": "@alice:example.org", "sender": "@alice:example.org", "content": map[string]any{"membership": "join"}},
				{"type": "m.room.member", "state_key": "@bob:example.org", "sender": "@bob:example.org", "content": map[string]any{"membership": "join"}},
				{"type": "m.room.member", "state_key": "@carol:example.org", "sender": "@carol:example.org", "content": map[string]any{"membership": "invite"}},
			})
		case "messages":
			if r.URL.Query().Get("dir") != "b" || r.URL.Query().Get("limit") != "5" {
				f.t.Errorf("messages query = %s", r.URL.RawQuery)
			}
			writeJSON(map[string]any{"chunk": []map[string]any{
				{"type": "m.room.message", "sender": "@bob:example.org", "event_id": "$2", "content": map[string]any{"body": "new"}},
				{"type": "m.room.message", "sender": "@bob:example.org", "event_id": "$1", "content": map[string]any{"body": "old"}},
			}, "end": "t1"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	default:
		f.mu.Lock()
		f.other = append(f.other, r.Method+" "+r.URL.RequestURI())
		f.mu.Unlock()
		writeJSON(map[string]string{"passed": r.URL.RequestURI()})
	}
}

func (f *fakeHomeserver) filter(t *testing.T, id string) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var out map[string]any
	if err := json.Unmarshal(f.filters[id], &out); err != nil {
		t.Fatalf("filter %s: %v", id, err)
	}
	return out
}

func (f *fakeHomeserver) syncCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.syncs)
}

func (f *fakeHomeserver) lastSync() url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.syncs[len(f.syncs)-1]
}

type testRelay struct {
	*relay
	base  string
	clock time.Time
	mu    sync.Mutex
}

func startTestRelay(t *testing.T, upstream, stateDir, mode string) *testRelay {
	t.Helper()
	r, err := newRelay(upstream, stateDir, mode)
	if err != nil {
		t.Fatal(err)
	}
	tr := &testRelay{relay: r, clock: time.Unix(1_800_000_000, 0)}
	r.logf = t.Logf
	r.now = func() time.Time { tr.mu.Lock(); defer tr.mu.Unlock(); return tr.clock }
	base, err := r.start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.close)
	tr.base = base
	return tr
}

func (tr *testRelay) advance(d time.Duration) {
	tr.mu.Lock()
	tr.clock = tr.clock.Add(d)
	tr.mu.Unlock()
}

func get(t *testing.T, base, target string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, base+target, nil)
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body
}

func joinedRooms(body map[string]any) []string {
	rooms, _ := body["rooms"].(map[string]any)
	join, _ := rooms["join"].(map[string]any)
	var out []string
	for id := range join {
		out = append(out, id)
	}
	return out
}

func TestRelayRollsRoomsInWindows(t *testing.T) {
	hs := newFakeHomeserver(t, 26)
	upstream := httptest.NewServer(hs)
	defer upstream.Close()
	stateDir := t.TempDir()
	tr := startTestRelay(t, upstream.URL, stateDir, syncWindow)

	// Initial sync: the first 20 rooms only; the others are filtered out.
	status, body := get(t, tr.base, "/_matrix/client/v3/sync?timeout=0")
	if status != http.StatusOK {
		t.Fatalf("initial sync status %d", status)
	}
	next, _ := body["next_batch"].(string)
	if next != "s1" {
		t.Fatalf("initial next_batch = %q", next)
	}
	filter := hs.filter(t, hs.lastSync().Get("filter"))
	notRooms := filter["room"].(map[string]any)["not_rooms"].([]any)
	if len(notRooms) != 6 || notRooms[0] != "!room20:example.org" {
		t.Fatalf("initial filter leaves out %v", notRooms)
	}
	saved, err := os.ReadFile(filepath.Join(stateDir, digest("@alice:example.org\nDEV")[:24]+".json"))
	if err != nil || !strings.Contains(string(saved), "!room25:example.org") {
		t.Fatalf("rollout state %s (%v)", saved, err)
	}

	// Within the window gap: an incremental sync only, marked.
	status, body = get(t, tr.base, "/_matrix/client/v3/sync?since="+next+"&timeout=30000")
	marked1, _ := body["next_batch"].(string)
	if status != http.StatusOK || !strings.HasPrefix(marked1, "s2"+windowMark) || len(joinedRooms(body)) != 0 {
		t.Fatalf("gap sync: %d %v", status, body)
	}
	if since := hs.lastSync().Get("since"); since != "s1" {
		t.Fatalf("relay sent since %q to the homeserver", since)
	}
	if timeout := hs.lastSync().Get("timeout"); timeout == "0" || timeout == "30000" {
		t.Fatalf("gap sync timeout %q should wait out the gap", timeout)
	}

	// After the gap: the next window of rooms, built from state and messages.
	tr.advance(16 * time.Second)
	hs.mu.Lock()
	hs.gone["!room21:example.org"] = true
	hs.mu.Unlock()
	status, body = get(t, tr.base, "/_matrix/client/v3/sync?since="+url.QueryEscape(marked1))
	marked2, _ := body["next_batch"].(string)
	rooms := joinedRooms(body)
	if status != http.StatusOK || len(rooms) != 5 || !strings.Contains(marked2, windowMark) {
		t.Fatalf("window sync: %d rooms %v body %v", status, rooms, body)
	}
	room := body["rooms"].(map[string]any)["join"].(map[string]any)["!room20:example.org"].(map[string]any)
	summary := room["summary"].(map[string]any)
	if summary["m.joined_member_count"] != float64(2) || summary["m.invited_member_count"] != float64(1) {
		t.Fatalf("summary = %v", summary)
	}
	heroes := summary["m.heroes"].([]any)
	if len(heroes) != 2 || heroes[0] != "@bob:example.org" || heroes[1] != "@carol:example.org" {
		t.Fatalf("heroes = %v", heroes)
	}
	timeline := room["timeline"].(map[string]any)
	events := timeline["events"].([]any)
	if events[0].(map[string]any)["event_id"] != "$1" || timeline["prev_batch"] != "t1" {
		t.Fatalf("timeline = %v", timeline)
	}
	stateEvents := room["state"].(map[string]any)["events"].([]any)
	if len(stateEvents) != 3 { // create, alice, bob (carol sent nothing)
		t.Fatalf("state events = %v", stateEvents)
	}

	// A retry of the same request gets the same answer without new work.
	before := hs.syncCount()
	_, again := get(t, tr.base, "/_matrix/client/v3/sync?since="+url.QueryEscape(marked1))
	if again["next_batch"] != marked2 || hs.syncCount() != before {
		t.Fatalf("retry was not served from the job: %v", again["next_batch"])
	}

	// Syncing from that response delivers the window; the rollout finishes
	// and the next sync passes through.
	tr.advance(16 * time.Second)
	_, body = get(t, tr.base, "/_matrix/client/v3/sync?since="+url.QueryEscape(marked2))
	if next, _ := body["next_batch"].(string); strings.Contains(next, windowMark) {
		t.Fatalf("rollout did not finish: %v", body)
	}
	if hs.lastSync().Has("filter") {
		t.Fatalf("finished rollout still filters: %v", hs.lastSync())
	}
	if _, err := os.Stat(filepath.Join(stateDir, digest("@alice:example.org\nDEV")[:24]+".json")); !os.IsNotExist(err) {
		t.Fatalf("rollout state was not removed: %v", err)
	}
}

func TestRelayResumesRolloutAfterRestart(t *testing.T) {
	hs := newFakeHomeserver(t, 22)
	upstream := httptest.NewServer(hs)
	defer upstream.Close()
	stateDir := t.TempDir()
	first := startTestRelay(t, upstream.URL, stateDir, syncWindow)
	_, body := get(t, first.base, "/_matrix/client/v3/sync")
	next := body["next_batch"].(string)
	first.close()

	// Like the sidecar, a resumed rollout waits one window gap first.
	second := startTestRelay(t, upstream.URL, stateDir, syncWindow)
	_, body = get(t, second.base, "/_matrix/client/v3/sync?since="+next)
	gap := body["next_batch"].(string)
	if rooms := joinedRooms(body); len(rooms) != 0 || !strings.Contains(gap, windowMark) {
		t.Fatalf("resumed gap sync = %v", body)
	}
	second.advance(16 * time.Second)
	_, body = get(t, second.base, "/_matrix/client/v3/sync?since="+url.QueryEscape(gap))
	if rooms := joinedRooms(body); len(rooms) != 2 {
		t.Fatalf("resumed window = %v", rooms)
	}
}

// With no more rooms than one window, the initial sync filter still leaves
// out an empty array of rooms, never null.
func TestRelayInitialSyncWithFewRoomsSendsArray(t *testing.T) {
	hs := newFakeHomeserver(t, 3)
	upstream := httptest.NewServer(hs)
	defer upstream.Close()
	tr := startTestRelay(t, upstream.URL, t.TempDir(), syncWindow)

	status, body := get(t, tr.base, "/_matrix/client/v3/sync?timeout=0")
	if status != http.StatusOK || body["next_batch"] != "s1" {
		t.Fatalf("initial sync: %d %v", status, body)
	}
	filter := hs.filter(t, hs.lastSync().Get("filter"))
	notRooms, ok := filter["room"].(map[string]any)["not_rooms"].([]any)
	if !ok || len(notRooms) != 0 {
		t.Fatalf("not_rooms = %#v", filter["room"].(map[string]any)["not_rooms"])
	}
}

func TestRelayPassesThroughAndPauses(t *testing.T) {
	hs := newFakeHomeserver(t, 3)
	upstream := httptest.NewServer(hs)
	defer upstream.Close()

	paused := startTestRelay(t, upstream.URL, "", syncPause)
	if status, _ := get(t, paused.base, "/_matrix/client/v3/sync"); status != http.StatusServiceUnavailable {
		t.Fatalf("paused initial sync = %d", status)
	}
	status, body := get(t, paused.base, "/_matrix/client/v3/rooms/!x:example.org/messages?dir=b&limit=5")
	if status != http.StatusOK || len(body) == 0 {
		t.Fatalf("pass-through = %d %v", status, body)
	}
	status, body = get(t, paused.base, "/_matrix/client/v3/profile/@bob:example.org")
	if status != http.StatusOK || body["passed"] != "/_matrix/client/v3/profile/@bob:example.org" {
		t.Fatalf("pass-through = %d %v", status, body)
	}

	// A sync with a filter of its own is never changed; an incremental sync
	// without a rollout passes through.
	full := startTestRelay(t, upstream.URL, "", syncWindow)
	get(t, full.base, "/_matrix/client/v3/sync?filter=mine")
	if got := hs.lastSync().Get("filter"); got != "mine" {
		t.Fatalf("own filter replaced by %q", got)
	}
	get(t, full.base, "/_matrix/client/v3/sync?since=s9")
	if got := hs.lastSync(); got.Get("since") != "s9" || got.Has("filter") {
		t.Fatalf("incremental sync changed: %v", got)
	}

	// Full mode: one initial sync with lazy-loaded members.
	fullMode := startTestRelay(t, upstream.URL, "", syncFull)
	get(t, fullMode.base, "/_matrix/client/v3/sync")
	if got := hs.lastSync().Get("filter"); got != lazyFilter {
		t.Fatalf("full initial sync filter = %q", got)
	}

	// Upstream errors reach the client as they are.
	req, _ := http.NewRequest(http.MethodGet, full.base+"/_matrix/client/v3/sync", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token sync = %d", resp.StatusCode)
	}
}

func TestRelayHandsSlowSyncToRetry(t *testing.T) {
	hs := newFakeHomeserver(t, 2)
	hs.syncHold = make(chan struct{})
	upstream := httptest.NewServer(hs)
	defer upstream.Close()
	tr := startTestRelay(t, upstream.URL, "", syncFull)

	// The client gives up on the first request; the sync keeps running.
	client := &http.Client{Timeout: 200 * time.Millisecond}
	req, _ := http.NewRequest(http.MethodGet, tr.base+"/_matrix/client/v3/sync", nil)
	req.Header.Set("Authorization", "Bearer tok")
	if resp, err := client.Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected the first request to time out")
	}
	close(hs.syncHold)
	_, body := get(t, tr.base, "/_matrix/client/v3/sync")
	if body["next_batch"] != "s1" || hs.syncCount() != 1 {
		t.Fatalf("retry = %v after %d upstream syncs", body, hs.syncCount())
	}
}

func TestNextSize(t *testing.T) {
	for _, tc := range []struct {
		rooms   int
		seconds float64
		want    int
	}{{20, 0, 40}, {20, 10, 40}, {20, 40, 10}, {20, 200, 10}, {150, 1, 200}, {1, 100, 1}} {
		if got := nextSize(tc.rooms, tc.seconds); got != tc.want {
			t.Errorf("nextSize(%d, %v) = %d, want %d", tc.rooms, tc.seconds, got, tc.want)
		}
	}
}
