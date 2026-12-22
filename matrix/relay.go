package main

// The sync relay sits between matrix-sdk and the homeserver, on loopback.
// It is the in-process port of the matrix-mcp deployment's sync-relay
// sidecar (selfhosted-platform manifests/matrix-mcp/sync-relay.py), with the
// same behavior:
//
// matrix-sdk gives every request 60 seconds and repeats it after that, and a
// homeserver like Palpo needs minutes for an initial /sync of an account in
// hundreds of rooms; two full initial syncs once overloaded its database. So
// the relay passes every request through unchanged except /sync, and brings
// the account's rooms in with a rolling window (initial_sync "window", the
// default):
//
//   - The initial sync (no `since`) asks for the first windowRooms joined
//     rooms only, each with its last timelineLimit messages and lazy-loaded
//     members; a filter leaves the other joined rooms out.
//   - While rooms are still missing, each later sync first runs the
//     incremental sync without them, then builds the next window of rooms
//     from /rooms/{id}/state and /messages (not /sync, which makes Palpo
//     visit every joined room) and adds them to the response; matrix-sdk
//     takes them like rooms it has just joined. Windows are sized to take
//     about windowSeconds and start at least windowGapSeconds apart.
//   - Older messages are never synced: the tools read history on demand with
//     /messages, which passes through.
//
// While rooms are missing, the relay appends a mark of its own to each
// next_batch and takes it off again before the token reaches the
// homeserver, so a new sync can be told from a retry. A window counts as
// delivered once matrix-sdk syncs from the token of the response that
// carried it. The missing rooms are kept under the state directory, so a
// restart continues where it stopped. Every relayed sync runs in the
// background and its response is kept for keepDuration, so a matrix-sdk retry
// of the same request receives it.
//
// initial_sync "full" makes one initial sync of every room with lazy-loaded
// members instead; "pause" answers initial syncs with 503. A sync with a
// filter of its own is never changed. Only counts and status lines are
// logged, never sync responses.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	keepDuration     = 900 * time.Second
	staleDuration    = 2400 * time.Second
	windowRooms      = 20
	windowMaxRooms   = 200
	windowSeconds    = 20.0
	windowGapSeconds = 15.0
	timelineLimit    = 5
	windowMark       = "~relay"
	clientAPI        = "/_matrix/client/v3"
)

const lazyFilter = `{"room":{"state":{"lazy_load_members":true}}}`

var syncPaths = map[string]bool{"/_matrix/client/v3/sync": true, "/_matrix/client/r0/sync": true}

// Initial sync modes.
const (
	syncWindow = "window"
	syncFull   = "full"
	syncPause  = "pause"
)

// Headers that are hop-by-hop or set by the relay itself. Accept-Encoding is
// dropped so relayed sync bodies can be read and changed.
var skipHeaders = map[string]bool{"connection": true, "keep-alive": true, "proxy-authenticate": true,
	"proxy-authorization": true, "te": true, "trailer": true, "transfer-encoding": true, "upgrade": true,
	"host": true, "content-length": true, "accept-encoding": true, "content-encoding": true}

// result is one upstream answer, buffered.
type result struct {
	status int
	header http.Header
	body   []byte
}

func errorResult(status int, message string) result {
	body, _ := json.Marshal(map[string]string{"errcode": "M_UNKNOWN", "error": message})
	return result{status: status, header: http.Header{"Content-Type": {"application/json"}}, body: body}
}

// upstreamError is a homeserver answer the client gets as it is.
type upstreamError struct{ result result }

func (e *upstreamError) Error() string {
	body := e.result.body
	if len(body) > 200 {
		body = body[:200]
	}
	return fmt.Sprintf("status %d: %s", e.result.status, body)
}

func passHeaders(in http.Header) http.Header {
	out := http.Header{}
	for k, v := range in {
		if !skipHeaders[strings.ToLower(k)] {
			out[k] = append([]string(nil), v...)
		}
	}
	return out
}

func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func queryOf(target string) url.Values {
	u, err := url.Parse(target)
	if err != nil {
		return url.Values{}
	}
	return u.Query()
}

// withQuery replaces query parameters; an empty value removes one.
func withQuery(target string, params map[string]string) string {
	u, err := url.Parse(target)
	if err != nil {
		return target
	}
	q := u.Query()
	for k, v := range params {
		if v == "" {
			q.Del(k)
		} else {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.RequestURI()
}

// splitMark takes the relay's mark off since: the target for the homeserver
// and the mark ("" when there is none).
func splitMark(target string) (string, string) {
	since, ok := queryOf(target)["since"]
	if !ok || len(since) == 0 || !strings.Contains(since[0], windowMark) {
		return target, ""
	}
	base, mark, _ := strings.Cut(since[0], windowMark)
	return withQuery(target, map[string]string{"since": base}), mark
}

// syncKind is "" for a request that is not a sync, else "initial" or
// "incremental".
func syncKind(method, target string) string {
	u, err := url.Parse(target)
	if method != http.MethodGet || err != nil || !syncPaths[u.Path] {
		return ""
	}
	if u.Query().Has("since") {
		return "incremental"
	}
	return "initial"
}

type job struct {
	authKey  string
	done     chan struct{}
	result   result
	started  time.Time
	finished time.Time
}

// rollout is the joined rooms matrix-sdk has not received yet, for one
// device.
type rollout struct {
	key        string
	userID     string
	pending    []string
	size       int
	total      int
	inflight   *window
	lastWindow time.Time
	filters    map[string]string

	mu sync.Mutex
}

type window struct {
	mark  string
	rooms []string
}

type rolloutState struct {
	UserID  string   `json:"user_id"`
	Pending []string `json:"pending"`
	Size    int      `json:"size"`
	Total   int      `json:"total"`
}

// relay is one homeserver's sync relay.
type relay struct {
	upstream *url.URL
	stateDir string
	mode     string
	client   *http.Client
	logf     func(format string, args ...any)
	now      func() time.Time

	jobsMu sync.Mutex
	jobs   map[string]*job

	rolloutsMu sync.Mutex
	identities map[string][2]string
	rollouts   map[string]*rollout

	url      string
	listener net.Listener
	server   *http.Server
	proxy    *httputil.ReverseProxy
}

func newRelay(homeserver, stateDir, mode string) (*relay, error) {
	upstream, err := url.Parse(strings.TrimRight(homeserver, "/"))
	if err != nil || (upstream.Scheme != "https" && upstream.Scheme != "http") || upstream.Host == "" {
		return nil, fmt.Errorf("invalid homeserver URL %q", homeserver)
	}
	if mode == "" {
		mode = syncWindow
	}
	r := &relay{upstream: upstream, stateDir: stateDir, mode: mode, client: &http.Client{},
		logf: log.Printf, now: time.Now, jobs: map[string]*job{}, identities: map[string][2]string{},
		rollouts: map[string]*rollout{}}
	r.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(r.upstream)
			pr.Out.Host = r.upstream.Host
			if syncKind(pr.In.Method, pr.In.URL.RequestURI()) != "" {
				target, _ := splitMark(pr.In.URL.RequestURI())
				if u, err := url.Parse(target); err == nil {
					pr.Out.URL.RawQuery = u.RawQuery
				}
			}
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			r.logf("matrix relay: %s %s: %v", req.Method, req.URL.Path, err)
			reply(w, errorResult(http.StatusBadGateway, "relay: "+err.Error()))
		},
	}
	return r, nil
}

// start listens on a loopback port and returns the relay's base URL.
func (r *relay) start() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("start the Matrix sync relay: %w", err)
	}
	r.listener = ln
	r.server = &http.Server{Handler: r, ReadHeaderTimeout: 30 * time.Second}
	go func() {
		if errServe := r.server.Serve(ln); errServe != nil && !errors.Is(errServe, http.ErrServerClosed) {
			r.logf("matrix relay stopped: %v", errServe)
		}
	}()
	return "http://" + ln.Addr().String(), nil
}

func (r *relay) close() {
	if r.server != nil {
		_ = r.server.Close()
	}
}

func reply(w http.ResponseWriter, res result) {
	for k, v := range res.header {
		if !skipHeaders[strings.ToLower(k)] {
			w.Header()[k] = v
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(res.body)))
	w.WriteHeader(res.status)
	_, _ = w.Write(res.body)
}

func (r *relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	target := req.URL.RequestURI()
	kind := syncKind(req.Method, target)
	if kind == "initial" && r.mode == syncPause {
		reply(w, errorResult(http.StatusServiceUnavailable, "initial sync paused by the operator"))
		return
	}
	if kind != "" {
		headers := passHeaders(req.Header)
		res, handled, err := r.sync(req.Context(), kind, target, headers)
		if err != nil {
			var upstream *upstreamError
			if errors.As(err, &upstream) {
				res, handled = upstream.result, true
			} else if !errors.Is(err, context.Canceled) {
				r.logf("matrix relay: %v", err)
				res, handled = errorResult(http.StatusBadGateway, "sync relay: "+err.Error()), true
			} else {
				return
			}
		}
		if handled {
			reply(w, res)
			return
		}
	}
	r.proxy.ServeHTTP(w, req)
}

// fetch makes one upstream request.
func (r *relay) fetch(method, target string, headers http.Header, body []byte) (result, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	base := strings.TrimRight(r.upstream.String(), "/")
	req, err := http.NewRequest(method, base+target, reader)
	if err != nil {
		return result{}, err
	}
	req.Header = passHeaders(headers)
	resp, err := r.client.Do(req)
	if err != nil {
		return result{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return result{}, err
	}
	return result{status: resp.StatusCode, header: passHeaders(resp.Header), body: data}, nil
}

func (r *relay) fetchJSON(method, target string, headers http.Header, payload any, out any) error {
	var body []byte
	if payload != nil {
		var err error
		if body, err = json.Marshal(payload); err != nil {
			return err
		}
		headers = headers.Clone()
		headers.Set("Content-Type", "application/json")
	}
	res, err := r.fetch(method, target, headers, body)
	if err != nil {
		return err
	}
	if res.status != http.StatusOK {
		return &upstreamError{result: res}
	}
	return json.Unmarshal(res.body, out)
}

// background runs work once per token and target; a retry of the request
// gets its result. matrix-sdk gives up on a request after 60 seconds and
// repeats it with the same since, so a slow sync is finished in the
// background and handed to the retry.
func (r *relay) background(ctx context.Context, target string, headers http.Header, work func() (result, error)) (result, error) {
	authKey := digest(headers.Get("Authorization"))
	key := digest(authKey + "\n" + target)
	now := r.now()
	r.jobsMu.Lock()
	for oldKey, old := range r.jobs {
		select {
		case <-old.done:
			// A request with another target means the client moved on.
			if now.Sub(old.finished) > keepDuration || (old.authKey == authKey && oldKey != key) {
				delete(r.jobs, oldKey)
			}
		default:
		}
	}
	j := r.jobs[key]
	if j != nil {
		select {
		case <-j.done:
		default:
			if now.Sub(j.started) > staleDuration {
				r.logf("matrix relay: sync %s abandoned after %.0fs", key[:12], now.Sub(j.started).Seconds())
				j = nil
			}
		}
	}
	if j == nil {
		j = &job{authKey: authKey, done: make(chan struct{}), started: now}
		r.jobs[key] = j
		go r.runJob(key, j, work)
	}
	r.jobsMu.Unlock()
	select {
	case <-j.done:
		return j.result, nil
	case <-ctx.Done():
		return result{}, ctx.Err()
	}
}

func (r *relay) runJob(key string, j *job, work func() (result, error)) {
	res, err := work()
	if err != nil {
		var upstream *upstreamError
		if errors.As(err, &upstream) {
			res = upstream.result
		} else {
			res = errorResult(http.StatusBadGateway, "sync relay: "+err.Error())
		}
	}
	j.result = res
	j.finished = r.now()
	if res.status != http.StatusOK {
		body := res.body
		if len(body) > 300 {
			body = body[:300]
		}
		r.logf("matrix relay: sync %s failed: status %d, %s", key[:12], res.status, body)
		// Do not keep failures; the next retry starts anew.
		r.jobsMu.Lock()
		if r.jobs[key] == j {
			delete(r.jobs, key)
		}
		r.jobsMu.Unlock()
	}
	close(j.done)
}

func (r *relay) fullInitialSync(target string, headers http.Header) (result, error) {
	started := r.now()
	r.logf("matrix relay: full initial sync started")
	if !queryOf(target).Has("filter") {
		target = withQuery(target, map[string]string{"filter": lazyFilter})
	}
	res, err := r.fetch(http.MethodGet, target, headers, nil)
	if err == nil {
		r.logf("matrix relay: full initial sync finished: status %d, %d bytes, %.0fs", res.status, len(res.body), r.now().Sub(started).Seconds())
	}
	return res, err
}

// --- Rolling window ----------------------------------------------------------

func (r *relay) statePath(key string) string {
	if r.stateDir == "" {
		return ""
	}
	return filepath.Join(r.stateDir, key+".json")
}

func (r *relay) save(ro *rollout) {
	path := r.statePath(ro.key)
	if path == "" {
		return
	}
	data, _ := json.Marshal(rolloutState{UserID: ro.userID, Pending: ro.pending, Size: ro.size, Total: ro.total})
	err := os.MkdirAll(r.stateDir, 0o700)
	if err == nil {
		tmp := path + ".tmp"
		if err = os.WriteFile(tmp, data, 0o600); err == nil {
			err = os.Rename(tmp, path)
		}
	}
	if err != nil {
		// Without the file a restart cannot resume; the sync still works.
		r.logf("matrix relay: rollout state not saved: %v", err)
	}
}

func (r *relay) forget(ro *rollout) {
	if path := r.statePath(ro.key); path != "" {
		_ = os.Remove(path)
	}
}

func (r *relay) load(key string) *rollout {
	path := r.statePath(key)
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var state rolloutState
	if json.Unmarshal(data, &state) != nil {
		return nil
	}
	total := state.Total
	if total == 0 {
		total = len(state.Pending)
	}
	return &rollout{key: key, userID: state.UserID, pending: state.Pending, size: max(state.Size, 1), total: total,
		lastWindow: r.now(), filters: map[string]string{}}
}

// rolloutKey names the device behind a token; a relinked token keeps its
// rollout.
func (r *relay) rolloutKey(headers http.Header) (userID, key string, err error) {
	authKey := digest(headers.Get("Authorization"))
	r.rolloutsMu.Lock()
	identity, ok := r.identities[authKey]
	r.rolloutsMu.Unlock()
	if !ok {
		var whoami struct {
			UserID   string `json:"user_id"`
			DeviceID string `json:"device_id"`
		}
		if err := r.fetchJSON(http.MethodGet, clientAPI+"/account/whoami", headers, nil, &whoami); err != nil {
			return "", "", err
		}
		identity = [2]string{whoami.UserID, digest(whoami.UserID + "\n" + whoami.DeviceID)[:24]}
		r.rolloutsMu.Lock()
		r.identities[authKey] = identity
		r.rolloutsMu.Unlock()
	}
	return identity[0], identity[1], nil
}

func (r *relay) findRollout(headers http.Header) *rollout {
	_, key, err := r.rolloutKey(headers)
	if err != nil {
		return nil // the sync itself reports the failure
	}
	r.rolloutsMu.Lock()
	defer r.rolloutsMu.Unlock()
	ro := r.rollouts[key]
	if ro == nil {
		if ro = r.load(key); ro != nil {
			r.rollouts[key] = ro
			r.logf("matrix relay: rollout resumed: %d of %d rooms left", len(ro.pending), ro.total)
		}
	}
	return ro
}

// filterID uploads a filter once and returns its id; filters with room
// lists do not fit in a URL.
func (r *relay) filterID(ro *rollout, headers http.Header, definition any) (string, error) {
	text, _ := json.Marshal(definition)
	if id, ok := ro.filters[string(text)]; ok {
		return id, nil
	}
	var created struct {
		FilterID string `json:"filter_id"`
	}
	if err := r.fetchJSON(http.MethodPost, clientAPI+"/user/"+url.PathEscape(ro.userID)+"/filter", headers, definition, &created); err != nil {
		return "", err
	}
	if len(ro.filters) >= 4 {
		clear(ro.filters)
	}
	ro.filters[string(text)] = created.FilterID
	return created.FilterID, nil
}

// withoutPending is the filter for syncs while rooms are missing: it leaves
// those rooms out.
func withoutPending(ro *rollout) any {
	// not_rooms must be an array: homeservers such as Conduit (Ruma) reject null.
	notRooms := ro.pending
	if notRooms == nil {
		notRooms = []string{}
	}
	return map[string]any{"room": map[string]any{
		"not_rooms": notRooms,
		"timeline":  map[string]any{"limit": timelineLimit},
		"state":     map[string]any{"lazy_load_members": true},
	}}
}

// nextSize sizes the next window to take about windowSeconds, changing at
// most by half or double.
func nextSize(rooms int, seconds float64) int {
	wanted := rooms * 2
	if seconds > 0 {
		wanted = int(float64(rooms)*windowSeconds/seconds + 0.5)
	}
	return max(1, rooms/2, min(wanted, rooms*2, windowMaxRooms))
}

func (r *relay) startRollout(target string, headers http.Header) (result, error) {
	started := r.now()
	userID, key, err := r.rolloutKey(headers)
	if err != nil {
		return result{}, err
	}
	var joined struct {
		JoinedRooms []string `json:"joined_rooms"`
	}
	if err := r.fetchJSON(http.MethodGet, clientAPI+"/joined_rooms", headers, nil, &joined); err != nil {
		return result{}, err
	}
	rooms := joined.JoinedRooms
	first := min(windowRooms, len(rooms))
	ro := &rollout{key: key, userID: userID, pending: append([]string(nil), rooms[first:]...), size: windowRooms,
		total: len(rooms), filters: map[string]string{}}
	filter, err := r.filterID(ro, headers, withoutPending(ro))
	if err != nil {
		return result{}, err
	}
	res, err := r.fetch(http.MethodGet, withQuery(target, map[string]string{"filter": filter}), headers, nil)
	if err != nil || res.status != http.StatusOK {
		return res, err
	}
	elapsed := r.now().Sub(started).Seconds()
	ro.size = nextSize(max(first, 1), elapsed)
	ro.lastWindow = r.now()
	r.rolloutsMu.Lock()
	delete(r.rollouts, key)
	if len(ro.pending) > 0 {
		r.rollouts[key] = ro
	}
	r.rolloutsMu.Unlock()
	if len(ro.pending) > 0 {
		r.save(ro)
	} else {
		r.forget(ro)
	}
	r.logf("matrix relay: initial sync: %d of %d rooms, %d bytes, %.0fs", len(rooms)-len(ro.pending), len(rooms), len(res.body), elapsed)
	return res, nil
}

var errRoomGone = errors.New("room gone")

type stateEvent struct {
	Type     string `json:"type"`
	StateKey string `json:"state_key"`
	Sender   string `json:"sender"`
	Content  struct {
		Membership string `json:"membership"`
	} `json:"content"`
}

// roomSnapshot builds a joined room as an initial sync with lazy-loaded
// members would show it.
func (r *relay) roomSnapshot(ro *rollout, roomID string, headers http.Header) (json.RawMessage, error) {
	room := clientAPI + "/rooms/" + url.PathEscape(roomID)
	var state []json.RawMessage
	if err := r.fetchJSON(http.MethodGet, room+"/state", headers, nil, &state); err != nil {
		var upstream *upstreamError
		if errors.As(err, &upstream) && (upstream.result.status == http.StatusForbidden || upstream.result.status == http.StatusNotFound) {
			return nil, errRoomGone
		}
		return nil, err
	}
	query := url.Values{"dir": {"b"}, "limit": {strconv.Itoa(timelineLimit)}, "filter": {`{"lazy_load_members":true}`}}
	var page struct {
		Chunk []json.RawMessage `json:"chunk"`
		End   *string           `json:"end"`
	}
	if err := r.fetchJSON(http.MethodGet, room+"/messages?"+query.Encode(), headers, nil, &page); err != nil {
		return nil, err
	}
	senders := map[string]bool{ro.userID: true}
	for _, raw := range page.Chunk {
		var e stateEvent
		_ = json.Unmarshal(raw, &e)
		senders[e.Sender] = true
	}
	members := map[string]string{}
	var order []string
	keep := []json.RawMessage{}
	for _, raw := range state {
		var e stateEvent
		_ = json.Unmarshal(raw, &e)
		if e.Type == "m.room.member" {
			if _, seen := members[e.StateKey]; !seen {
				order = append(order, e.StateKey)
			}
			members[e.StateKey] = e.Content.Membership
			if !senders[e.StateKey] {
				continue
			}
		}
		keep = append(keep, raw)
	}
	var joined, invited, heroes []string
	for _, user := range order {
		switch members[user] {
		case "join":
			joined = append(joined, user)
		case "invite":
			invited = append(invited, user)
		default:
			continue
		}
		if user != ro.userID {
			heroes = append(heroes, user)
		}
	}
	sort.Strings(heroes)
	if len(heroes) > 5 {
		heroes = heroes[:5]
	}
	if heroes == nil {
		heroes = []string{}
	}
	events := make([]json.RawMessage, 0, len(page.Chunk))
	for i := len(page.Chunk) - 1; i >= 0; i-- {
		events = append(events, page.Chunk[i])
	}
	timeline := map[string]any{"events": events, "limited": page.End != nil && len(page.Chunk) >= timelineLimit}
	if page.End != nil {
		timeline["prev_batch"] = *page.End
	}
	return json.Marshal(map[string]any{
		"summary": map[string]any{
			"m.heroes":               heroes,
			"m.joined_member_count":  len(joined),
			"m.invited_member_count": len(invited),
		},
		"state":                map[string]any{"events": keep},
		"timeline":             timeline,
		"account_data":         map[string]any{"events": []any{}},
		"ephemeral":            map[string]any{"events": []any{}},
		"unread_notifications": map[string]any{},
	})
}

// marked appends mark to the response's next_batch and adds rooms to its
// joined rooms.
func marked(res result, mark string, rooms map[string]json.RawMessage) (result, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(res.body, &body); err != nil {
		return result{}, fmt.Errorf("invalid sync response: %w", err)
	}
	var next string
	if err := json.Unmarshal(body["next_batch"], &next); err != nil {
		return result{}, fmt.Errorf("sync response without next_batch")
	}
	body["next_batch"], _ = json.Marshal(next + windowMark + mark)
	if len(rooms) > 0 {
		var all map[string]json.RawMessage
		if raw, ok := body["rooms"]; ok {
			_ = json.Unmarshal(raw, &all)
		}
		if all == nil {
			all = map[string]json.RawMessage{}
		}
		var join map[string]json.RawMessage
		if raw, ok := all["join"]; ok {
			_ = json.Unmarshal(raw, &join)
		}
		if join == nil {
			join = map[string]json.RawMessage{}
		}
		for id, room := range rooms {
			join[id] = room
		}
		all["join"], _ = json.Marshal(join)
		body["rooms"], _ = json.Marshal(all)
	}
	data, err := json.Marshal(body)
	if err != nil {
		return result{}, err
	}
	header := res.header.Clone()
	header.Set("Content-Type", "application/json")
	return result{status: res.status, header: header, body: data}, nil
}

// continueRollout runs the incremental sync without the missing rooms and
// adds the next window of them.
func (r *relay) continueRollout(ro *rollout, target, mark string, headers http.Header) (result, error) {
	ro.mu.Lock()
	defer ro.mu.Unlock()
	if ro.inflight != nil {
		sent := ro.inflight
		ro.inflight = nil
		if mark == sent.mark {
			delivered := map[string]bool{}
			for _, room := range sent.rooms {
				delivered[room] = true
			}
			kept := ro.pending[:0:0]
			for _, room := range ro.pending {
				if !delivered[room] {
					kept = append(kept, room)
				}
			}
			ro.pending = kept
			r.save(ro)
		}
		// Otherwise matrix-sdk never got that response; the rooms stay missing.
	}
	if len(ro.pending) == 0 {
		r.rolloutsMu.Lock()
		if r.rollouts[ro.key] == ro {
			delete(r.rollouts, ro.key)
		}
		r.rolloutsMu.Unlock()
		r.forget(ro)
		r.logf("matrix relay: rollout finished: all %d rooms synced", ro.total)
		return r.fetch(http.MethodGet, target, headers, nil)
	}

	wait := windowGapSeconds - r.now().Sub(ro.lastWindow).Seconds()
	timeout, _ := strconv.Atoi(queryOf(target).Get("timeout"))
	if wait <= 0 {
		timeout = 0
	} else {
		timeout = min(timeout, int(wait*1000))
	}
	filter, err := r.filterID(ro, headers, withoutPending(ro))
	if err != nil {
		return result{}, err
	}
	incremental, err := r.fetch(http.MethodGet, withQuery(target, map[string]string{"filter": filter, "timeout": strconv.Itoa(timeout)}), headers, nil)
	if err != nil || incremental.status != http.StatusOK {
		return incremental, err
	}
	newMark := strconv.FormatInt(r.now().UnixNano(), 16)
	if wait > 0 {
		return marked(incremental, newMark, nil)
	}

	started := r.now()
	joined := map[string]json.RawMessage{}
	var done []string
	var failure error
	for _, roomID := range ro.pending[:min(ro.size, len(ro.pending))] {
		snapshot, err := r.roomSnapshot(ro, roomID, headers)
		if errors.Is(err, errRoomGone) {
			done = append(done, roomID)
			continue
		}
		if err != nil {
			// Deliver the rooms read so far; this one stays missing.
			failure = err
			break
		}
		joined[roomID] = snapshot
		done = append(done, roomID)
	}
	elapsed := r.now().Sub(started).Seconds()
	ro.lastWindow = r.now()
	if failure != nil {
		r.logf("matrix relay: window stopped after %d rooms: %v", len(done), failure)
		ro.size = max(1, ro.size/2)
	} else {
		ro.size = nextSize(len(done), elapsed)
	}
	if len(done) == 0 {
		return marked(incremental, newMark, nil)
	}
	ro.inflight = &window{mark: newMark, rooms: done}
	r.logf("matrix relay: window: %d rooms in %.0fs, %d of %d left, next window %d", len(joined), elapsed, len(ro.pending)-len(done), ro.total, ro.size)
	return marked(incremental, newMark, joined)
}

// sync answers a sync; handled is false to pass it through (without the
// relay's mark).
func (r *relay) sync(ctx context.Context, kind, target string, headers http.Header) (res result, handled bool, err error) {
	ownFilter := queryOf(target).Has("filter")
	if kind == "initial" {
		if r.mode == syncFull || ownFilter {
			res, err = r.background(ctx, target, headers, func() (result, error) { return r.fullInitialSync(target, headers) })
		} else {
			res, err = r.background(ctx, target, headers, func() (result, error) { return r.startRollout(target, headers) })
		}
		return res, err == nil, err
	}
	if ownFilter {
		return result{}, false, nil
	}
	ro := r.findRollout(headers)
	if ro == nil {
		return result{}, false, nil
	}
	// Keyed by the marked target: a retry repeats it, a new sync never does.
	upstream, mark := splitMark(target)
	res, err = r.background(ctx, target, headers, func() (result, error) { return r.continueRollout(ro, upstream, mark, headers) })
	return res, err == nil, err
}
