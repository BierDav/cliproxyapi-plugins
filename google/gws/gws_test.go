package gws

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMain(m *testing.M) {
	retryDelay = func(int) time.Duration { return 0 }
	nowFunc = func() time.Time { return time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC) }
	os.Exit(m.Run())
}

type recorded struct {
	Method string
	Path   string
	Query  url.Values
	Body   []byte
}

// fakeGoogle answers Google API requests from canned handlers keyed by
// "METHOD /path" and records every request.
type fakeGoogle struct {
	t        *testing.T
	mu       sync.Mutex
	handlers map[string]http.HandlerFunc
	requests []recorded
	tokens   int
}

func (f *fakeGoogle) on(key string, h http.HandlerFunc) { f.handlers[key] = h }

func (f *fakeGoogle) json(key string, body string) {
	f.on(key, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	})
}

func (f *fakeGoogle) find(method, path string) []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recorded
	for _, r := range f.requests {
		if r.Method == method && r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	f.mu.Lock()
	f.requests = append(f.requests, recorded{r.Method, r.URL.Path, r.URL.Query(), body})
	h := f.handlers[r.Method+" "+r.URL.Path]
	f.mu.Unlock()
	if r.URL.Path == "/token" {
		if r.Method != http.MethodPost {
			http.Error(w, "bad", http.StatusMethodNotAllowed)
			return
		}
		form, _ := url.ParseQuery(string(body))
		if form.Get("refresh_token") == "revoked" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
			return
		}
		f.mu.Lock()
		f.tokens++
		f.mu.Unlock()
		_, _ = io.WriteString(w, `{"access_token":"at-1","expires_in":3600}`)
		return
	}
	if r.Header.Get("Authorization") != "Bearer at-1" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":401,"message":"no token"}}`)
		return
	}
	if h == nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":404,"message":"Requested entity was not found.","errors":[{"reason":"notFound"}]}}`)
		return
	}
	h(w, r)
}

type harness struct {
	fake    *fakeGoogle
	session *mcp.ClientSession
	dir     string
	creds   Credentials
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	f := &fakeGoogle{t: t, handlers: map[string]http.HandlerFunc{}}
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	h := &harness{fake: f, dir: t.TempDir(), creds: Credentials{Email: "me@example.com", RefreshToken: "rt", ClientID: "cid", ClientSecret: "cs"}}
	srv, err := NewServer(Options{
		Credentials: func(context.Context) (Credentials, error) { return h.creds, nil },
		HTTPClient:  ts.Client(), FetchClient: ts.Client(),
		Endpoints:     Endpoints{Gmail: ts.URL + "/gmail/v1/users/me", Calendar: ts.URL + "/calendar/v3", People: ts.URL + "/v1", Tasks: ts.URL + "/tasks/v1", Token: ts.URL + "/token"},
		AttachmentDir: h.dir, Version: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	h.session = session
	return h
}

func (h *harness) call(t *testing.T, name string, args any) (string, bool) {
	t.Helper()
	res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return text.String(), res.IsError
}

func (h *harness) ok(t *testing.T, name string, args any) string {
	t.Helper()
	text, isErr := h.call(t, name, args)
	if isErr {
		t.Fatalf("%s failed: %s", name, text)
	}
	return text
}

func TestToolsMatchTheLiveSchemas(t *testing.T) {
	h := newHarness(t)
	res, err := h.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var defs []toolDef
	if err := json.Unmarshal(toolsJSON, &defs); err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != 35 || len(defs) != 35 {
		t.Fatalf("tools = %d, definitions = %d, want 35", len(res.Tools), len(defs))
	}
	byName := map[string]*mcp.Tool{}
	for _, tool := range res.Tools {
		byName[tool.Name] = tool
	}
	for _, def := range defs {
		tool := byName[def.Name]
		if tool == nil {
			t.Fatalf("tool %s missing", def.Name)
		}
		var want, got any
		_ = json.Unmarshal(def.InputSchema, &want)
		raw, _ := json.Marshal(tool.InputSchema)
		_ = json.Unmarshal(raw, &got)
		if !reflect.DeepEqual(want, got) {
			t.Errorf("%s: input schema changed", def.Name)
		}
		if tool.Description != def.Description || tool.Title != def.Title {
			t.Errorf("%s: description or title changed", def.Name)
		}
		if strings.Contains(string(def.InputSchema), "user_google_email") {
			t.Errorf("%s still asks for user_google_email", def.Name)
		}
	}
	if byName["start_google_auth"] != nil {
		t.Error("start_google_auth must stay hidden")
	}
}

func TestListCalendars(t *testing.T) {
	h := newHarness(t)
	h.fake.json("GET /calendar/v3/users/me/calendarList", `{"items":[{"id":"me@example.com","summary":"Me","primary":true,"timeZone":"Europe/Vienna"},{"id":"team","summary":"Team"}],"nextPageToken":"n2"}`)
	got := h.ok(t, "list_calendars", map[string]any{"max_results": 2})
	want := "Successfully listed 2 calendars for me@example.com:\n" +
		`- "Me" (Primary) (ID: me@example.com) (Time zone: Europe/Vienna)` + "\n" +
		`- "Team" (ID: team)` + "\n\nNext page token: n2"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if q := h.fake.find("GET", "/calendar/v3/users/me/calendarList")[0].Query; q.Get("maxResults") != "2" {
		t.Fatalf("query = %v", q)
	}
}

func TestGetEventsRendersEachBoundaryInItsOwnZone(t *testing.T) {
	h := newHarness(t)
	h.fake.json("GET /calendar/v3/calendars/primary/events", `{"items":[
		{"id":"e1","summary":"Flight","htmlLink":"https://cal/e1","hangoutLink":"https://meet/x",
		 "start":{"dateTime":"2026-08-21T18:50:00+03:00","timeZone":"Europe/Amsterdam"},
		 "end":{"dateTime":"2026-08-21T20:00:00+03:00","timeZone":"Europe/Amsterdam"}},
		{"id":"e2","summary":"Holiday","status":"cancelled","start":{"date":"2026-08-24"},"end":{"date":"2026-08-25"}}],
		"nextPageToken":"p2"}`)
	got := h.ok(t, "get_events", map[string]any{})
	want := "Successfully retrieved 2 events from calendar 'primary' for me@example.com:\n" +
		`- "Flight" (Starts: 2026-08-21T17:50:00+02:00 [Europe/Amsterdam; weekday: Friday; ISO weekday: 5], ` +
		`Ends: 2026-08-21T19:00:00+02:00 [Europe/Amsterdam; weekday: Friday; ISO weekday: 5]) Meeting: https://meet/x ID: e1 | Link: https://cal/e1` + "\n" +
		`- "Holiday" (Starts: 2026-08-24 [weekday: Monday; ISO weekday: 1], Ends: 2026-08-25 [weekday: Tuesday; ISO weekday: 2; exclusive all-day end]) Status: cancelled ID: e2 | Link: No Link` +
		"\n\nNext page token: p2\nPagination time_min: 2026-12-22T10:00:00Z"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	q := h.fake.find("GET", "/calendar/v3/calendars/primary/events")[0].Query
	if q.Get("timeMin") != "2026-12-22T10:00:00Z" || q.Get("orderBy") != "startTime" || q.Get("singleEvents") != "true" || q.Get("maxResults") != "25" {
		t.Fatalf("query = %v", q)
	}
	text, isErr := h.call(t, "get_events", map[string]any{"page_token": "p2"})
	if !isErr || !strings.Contains(text, "page_token requires time_min") {
		t.Fatalf("page_token without time_min: %v %s", isErr, text)
	}
}

func TestManageEventCreateKeepsEachZone(t *testing.T) {
	h := newHarness(t)
	h.fake.on("POST /calendar/v3/calendars/primary/events", func(w http.ResponseWriter, r *http.Request) {
		// Google answers with offsets in the calendar's zone.
		_, _ = io.WriteString(w, `{"id":"new1","summary":"Flight","htmlLink":"https://cal/new1",
			"start":{"dateTime":"2026-09-17T12:45:00+02:00","timeZone":"Asia/Jerusalem"},
			"end":{"dateTime":"2026-09-17T17:50:00+02:00","timeZone":"Europe/Amsterdam"}}`)
	})
	got := h.ok(t, "manage_event", map[string]any{
		"action": "create", "summary": "Flight", "start_time": "2026-09-17T13:45:00", "end_time": "2026-09-17T17:50:00",
		"start_timezone": "Asia/Jerusalem", "end_timezone": "Europe/Amsterdam", "color_id": "tomato",
		"attendees": `["a@example.com", {"email": "b@example.com", "optional": true}]`, "reminders": `[{"method":"popup","minutes":10}]`,
	})
	req := h.fake.find("POST", "/calendar/v3/calendars/primary/events")[0]
	var body map[string]any
	_ = json.Unmarshal(req.Body, &body)
	if !reflect.DeepEqual(body["start"], map[string]any{"dateTime": "2026-09-17T13:45:00", "timeZone": "Asia/Jerusalem"}) ||
		!reflect.DeepEqual(body["end"], map[string]any{"dateTime": "2026-09-17T17:50:00", "timeZone": "Europe/Amsterdam"}) {
		t.Fatalf("boundaries = %v %v", body["start"], body["end"])
	}
	if body["colorId"] != "11" || len(body["attendees"].([]any)) != 2 {
		t.Fatalf("body = %v", body)
	}
	if !reflect.DeepEqual(body["reminders"], map[string]any{"useDefault": false, "overrides": []any{map[string]any{"method": "popup", "minutes": float64(10)}}}) {
		t.Fatalf("reminders = %v", body["reminders"])
	}
	if req.Query.Get("sendUpdates") != "all" || req.Query.Get("conferenceDataVersion") != "0" {
		t.Fatalf("query = %v", req.Query)
	}
	// 13:45 Jerusalem (UTC+3) to 17:50 Amsterdam (UTC+2) is 5h05m.
	want := "Successfully created event 'Flight' for me@example.com. Link: https://cal/new1\n" +
		"Saved start: 2026-09-17T13:45:00+03:00 [Asia/Jerusalem; weekday: Thursday; ISO weekday: 4]\n" +
		"Saved end: 2026-09-17T17:50:00+02:00 [Europe/Amsterdam; weekday: Thursday; ISO weekday: 4]\n" +
		"Elapsed duration: 305 minutes (18300 seconds)"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	text, isErr := h.call(t, "manage_event", map[string]any{"action": "create", "summary": "x", "start_time": "2026-09-17T13:45:00", "end_time": "2026-09-17T14:45:00", "timezone": "Mars/Base"})
	if !isErr || text != "Unrecognized IANA timezone 'Mars/Base'. Use a zone name such as 'America/New_York' or 'Europe/Amsterdam'." {
		t.Fatalf("bad zone: %v %q", isErr, text)
	}
}

func TestManageEventDeleteOfMissingEvent(t *testing.T) {
	h := newHarness(t)
	text, isErr := h.call(t, "manage_event", map[string]any{"action": "delete", "event_id": "gone"})
	want := "An unexpected error occurred in manage_event: Event not found during verification. The event with ID 'gone' could not be found in calendar 'primary'. " +
		"This may be due to incorrect ID format or the event no longer exists."
	if !isErr || text != want {
		t.Fatalf("got %v %q", isErr, text)
	}
}

func TestQueryFreebusyKeepsGoogleOrder(t *testing.T) {
	h := newHarness(t)
	h.fake.json("POST /calendar/v3/freeBusy", `{"timeMin":"2026-12-22T00:00:00.000Z","timeMax":"2026-12-23T00:00:00.000Z","calendars":{
		"zz@example.com":{"busy":[{"start":"2026-12-22T09:00:00Z","end":"2026-12-22T10:00:00Z"}]},
		"aa@example.com":{"errors":[{"domain":"global","reason":"notFound"}]}}}`)
	got := h.ok(t, "query_freebusy", map[string]any{"time_min": "2026-12-22", "time_max": "2026-12-23", "calendar_ids": []string{"zz@example.com", "aa@example.com"}})
	want := "Free/Busy information for me@example.com:\nTime range: 2026-12-22T00:00:00.000Z to 2026-12-23T00:00:00.000Z\n\n" +
		"Calendar: zz@example.com\n  Busy periods: 1\n    - 2026-12-22T09:00:00Z to 2026-12-22T10:00:00Z\n\n" +
		"Calendar: aa@example.com\n  Errors:\n    - global: notFound\n"
	if got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
	var body map[string]any
	_ = json.Unmarshal(h.fake.find("POST", "/calendar/v3/freeBusy")[0].Body, &body)
	if body["timeMin"] != "2026-12-22T00:00:00Z" {
		t.Fatalf("timeMin = %v", body["timeMin"])
	}
}

func TestSearchContactsWarmsTheCacheOnce(t *testing.T) {
	h := newHarness(t)
	h.fake.on("GET /v1/people:searchContacts", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("query") == "" {
			_, _ = io.WriteString(w, `{}`)
			return
		}
		_, _ = io.WriteString(w, `{"results":[{"person":{"resourceName":"people/c1","names":[{"displayName":"Ann Lee"}],
			"emailAddresses":[{"value":"ann@example.com","type":"work"}],"phoneNumbers":[{"value":"+431","type":"mobile","formattedType":"Mobile"},{"value":"250","type":"internal"}],
			"organizations":[{"title":"CTO","name":"Acme"}]}}]}`)
	})
	got := h.ok(t, "search_contacts", map[string]any{"query": "ann"})
	want := "Search Results for 'ann' (1 found):\n\nContact ID: c1\nName: Ann Lee\nEmail: ann@example.com (work)\nPhones:\n  - +431 (Mobile)\n  - 250 (Internal)\nOrganization: CTO at Acme\n\n"
	if got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
	h.ok(t, "search_contacts", map[string]any{"query": "ann"})
	warmups := 0
	for _, r := range h.fake.find("GET", "/v1/people:searchContacts") {
		if r.Query.Get("query") == "" {
			warmups++
		}
	}
	if warmups != 1 {
		t.Fatalf("warmups = %d", warmups)
	}
}

func TestManageContactUpdateMergesAndRetriesOnConflict(t *testing.T) {
	h := newHarness(t)
	h.fake.json("GET /v1/people/c1", `{"resourceName":"people/c1","etag":"e1","names":[{"givenName":"Ann","familyName":"Lee","displayName":"Ann Lee",
		"metadata":{"source":{"type":"CONTACT"}}}],"phoneNumbers":[{"value":"+43 1 234","canonicalForm":"+431234"}]}`)
	calls := 0
	h.fake.on("PATCH /v1/people/c1:updateContact", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = io.WriteString(w, `{"error":{"code":412,"message":"etag mismatch"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"resourceName":"people/c1","names":[{"displayName":"Anna Lee"}]}`)
	})
	got := h.ok(t, "manage_contact", map[string]any{"action": "update", "contact_id": "people/c1", "given_name": "Anna",
		"phones": []map[string]any{{"number": "+431234"}, {"number": "555", "type": "work"}}})
	if got != "Contact Updated for me@example.com:\n\nContact ID: c1\nName: Anna Lee" {
		t.Fatalf("got %q", got)
	}
	reqs := h.fake.find("PATCH", "/v1/people/c1:updateContact")
	if len(reqs) != 2 {
		t.Fatalf("updates = %d", len(reqs))
	}
	if q := reqs[1].Query.Get("updatePersonFields"); q != "names,phoneNumbers" {
		t.Fatalf("updatePersonFields = %q", q)
	}
	var body map[string]any
	_ = json.Unmarshal(reqs[1].Body, &body)
	names := body["names"].([]any)[0].(map[string]any)
	if names["givenName"] != "Anna" || names["familyName"] != "Lee" || names["displayName"] != nil {
		t.Fatalf("names = %v", names)
	}
	if phones := body["phoneNumbers"].([]any); len(phones) != 2 || body["etag"] != "e1" {
		t.Fatalf("body = %v", body)
	}
	text, isErr := h.call(t, "get_contact", map[string]any{"contact_id": "../x"})
	if !isErr || text != "Invalid contact_id '../x': expected only letters, digits, '.', '_' or '-'." {
		t.Fatalf("unsafe id: %v %q", isErr, text)
	}
}

func gmailMessageJSON(id string) string {
	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	return `{"id":"` + id + `","threadId":"t1","labelIds":["INBOX"],"sizeEstimate":1000,"payload":{"mimeType":"multipart/mixed","headers":[
		{"name":"Subject","value":"Hello"},{"name":"From","value":"Bob <bob@example.com>"},{"name":"To","value":"me@example.com"},
		{"name":"Date","value":"Mon, 21 Dec 2026 09:05:00 +0100"},{"name":"Message-ID","value":"<m1@example.com>"}],
		"parts":[{"mimeType":"multipart/alternative","parts":[
			{"mimeType":"text/plain","body":{"data":"` + b64("Hi there\nSecond line") + `"}},
			{"mimeType":"text/html","body":{"data":"` + b64("<div>Hi there</div><div>Second line</div>") + `"}}]},
		{"mimeType":"application/pdf","filename":"a.pdf","body":{"attachmentId":"att1","size":2048}}]}}`
}

func TestGmailSearchAndMessageContent(t *testing.T) {
	h := newHarness(t)
	h.fake.json("GET /gmail/v1/users/me/messages", `{"messages":[{"id":"m1","threadId":"t1"}],"nextPageToken":"np"}`)
	h.fake.json("GET /gmail/v1/users/me/messages/m1", gmailMessageJSON("m1"))
	got := h.ok(t, "search_gmail_messages", map[string]any{"query": "from:bob", "include_headers": true})
	for _, want := range []string{"Found 1 messages matching 'from:bob':", "  1. Message ID: m1", "     Subject: Hello", "     Labels: INBOX",
		"     Web Link: https://mail.google.com/mail/?authuser=me@example.com#all/m1", "     Thread Link: https://mail.google.com/mail/?authuser=me@example.com#all/t1",
		"📄 PAGINATION: To get the next page, call search_gmail_messages again with page_token='np'"} {
		if !strings.Contains(got, want) {
			t.Fatalf("search output lacks %q:\n%s", want, got)
		}
	}
	got = h.ok(t, "get_gmail_message_content", map[string]any{"message_id": "m1"})
	want := "Subject: Hello\nFrom: Bob <bob@example.com>\nDate: Mon, 21 Dec 2026 09:05:00 +0100\nMessage-ID: <m1@example.com>\nTo: me@example.com\n" +
		"Cc: [not present in Gmail response]\n\n--- BODY ---\nHi there\nSecond line\n\n--- ATTACHMENTS ---\n" +
		"1. a.pdf (application/pdf, 2.0 KB)\n   Attachment ID: att1\n   Use get_gmail_attachment_content(message_id='m1', attachment_id='att1', attachment_index=0) to download"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	got = h.ok(t, "get_gmail_message_content", map[string]any{"message_id": "m1", "page_offset": 3, "page_size": 5, "include_headers": false})
	var page map[string]any
	if err := json.Unmarshal([]byte(got), &page); err != nil {
		t.Fatalf("page is not JSON: %s", got)
	}
	if page["body"] != "there" || page["next_offset"] != float64(8) || page["total_chars"] != float64(20) || page["complete"] != false {
		t.Fatalf("page = %v", page)
	}
	if !strings.HasPrefix(got, `{"message_id": "m1", "body_format": "text", "body": "there", "page_offset": 3, "next_offset": 8,`) {
		t.Fatalf("page key order or separators: %s", got)
	}
}

func TestGmailAttachmentIsSavedInTheAttachmentDir(t *testing.T) {
	h := newHarness(t)
	h.fake.json("GET /gmail/v1/users/me/messages/m1", gmailMessageJSON("m1"))
	h.fake.json("GET /gmail/v1/users/me/messages/m1/attachments/att1", `{"size":5,"data":"`+base64.URLEncoding.EncodeToString([]byte("%PDF!"))+`"}`)
	got := h.ok(t, "get_gmail_attachment_content", map[string]any{"message_id": "m1", "attachment_id": "att1"})
	if !strings.Contains(got, "Filename: a.pdf") || !strings.Contains(got, "Size: 0.0 KB (5 bytes)") {
		t.Fatalf("got:\n%s", got)
	}
	i := strings.Index(got, "📎 Saved to: ")
	path := strings.SplitN(got[i+len("📎 Saved to: "):], "\n", 2)[0]
	if filepath.Dir(path) != h.dir || !strings.HasPrefix(filepath.Base(path), "a_") || filepath.Ext(path) != ".pdf" {
		t.Fatalf("saved to %s", path)
	}
	if data, _ := os.ReadFile(path); string(data) != "%PDF!" {
		t.Fatalf("saved %q", data)
	}
}

// sentMessage decodes the raw message the fake received.
func sentMessage(t *testing.T, body []byte) (*mail.Message, map[string]string) {
	t.Helper()
	var req struct {
		Raw     string `json:"raw"`
		Message struct {
			Raw string `json:"raw"`
		} `json:"message"`
		ThreadID string `json:"threadId"`
	}
	_ = json.Unmarshal(body, &req)
	raw := req.Raw + req.Message.Raw
	data, err := base64.URLEncoding.DecodeString(raw)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := mail.ReadMessage(strings.NewReader(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	parts := map[string]string{}
	var walk func(ctype string, r io.Reader)
	walk = func(ctype string, r io.Reader) {
		mt, params, _ := mime.ParseMediaType(ctype)
		if !strings.HasPrefix(mt, "multipart/") {
			data, _ := io.ReadAll(r)
			parts[mt] = string(data)
			return
		}
		mr := multipart.NewReader(r, params["boundary"])
		for {
			p, err := mr.NextPart()
			if err != nil {
				return
			}
			if fn := p.FileName(); fn != "" {
				data, _ := io.ReadAll(base64.NewDecoder(base64.StdEncoding, p))
				parts["file:"+fn] = string(data)
				continue
			}
			walk(p.Header.Get("Content-Type"), p)
		}
	}
	walk(msg.Header.Get("Content-Type"), msg.Body)
	return msg, parts
}

func TestSendGmailReplyDerivesThreadHeaders(t *testing.T) {
	h := newHarness(t)
	h.fake.json("GET /gmail/v1/users/me/settings/sendAs", `{"sendAs":[{"sendAsEmail":"me@example.com","displayName":"Me Myself","isDefault":true,"signature":"<b>Me</b>"}]}`)
	h.fake.json("GET /gmail/v1/users/me/threads/t1", `{"id":"t1","messages":[`+gmailMessageJSON("m1")+`]}`)
	h.fake.json("POST /gmail/v1/users/me/messages/send", `{"id":"sent1"}`)
	got := h.ok(t, "send_gmail_message", map[string]any{"to": "bob@example.com", "thread_id": "t1", "body": "Thanks!\nSee you"})
	if got != "Email sent! Message ID: sent1" {
		t.Fatalf("got %q", got)
	}
	req := h.fake.find("POST", "/gmail/v1/users/me/messages/send")[0]
	var envelope map[string]any
	_ = json.Unmarshal(req.Body, &envelope)
	if envelope["threadId"] != "t1" {
		t.Fatalf("threadId = %v", envelope["threadId"])
	}
	msg, parts := sentMessage(t, req.Body)
	if msg.Header.Get("Subject") != "Re: Hello" || msg.Header.Get("In-Reply-To") != "<m1@example.com>" || msg.Header.Get("References") != "<m1@example.com>" {
		t.Fatalf("headers = %v", msg.Header)
	}
	if msg.Header.Get("From") != "Me Myself <me@example.com>" || msg.Header.Get("To") != "bob@example.com" {
		t.Fatalf("from/to = %q %q", msg.Header.Get("From"), msg.Header.Get("To"))
	}
	if parts["text/plain"] != "Thanks!\r\nSee you\r\n\r\nMe" && parts["text/plain"] != "Thanks!\nSee you\n\nMe" {
		t.Fatalf("plain = %q", parts["text/plain"])
	}
	if want := `<div dir="ltr"><div>Thanks!</div><div>See you</div><br><div data-smartmail="gmail_signature"><div dir="ltr"><b>Me</b></div></div></div>`; !strings.Contains(parts["text/html"], `<div dir="ltr"><div>Thanks!</div><div>See you</div>`) {
		t.Fatalf("html = %q (want like %q)", parts["text/html"], want)
	}
}

func TestDraftWithAttachmentAndForward(t *testing.T) {
	h := newHarness(t)
	h.fake.json("GET /gmail/v1/users/me/settings/sendAs", `{"sendAs":[{"sendAsEmail":"me@example.com","isPrimary":true}]}`)
	h.fake.json("POST /gmail/v1/users/me/drafts", `{"id":"d1"}`)
	got := h.ok(t, "draft_gmail_message", map[string]any{"to": "Zoë <zoe@example.com>", "subject": "Grüße", "body": "<p>Hi</p>", "body_format": "html",
		"attachments": []map[string]any{{"filename": "notes.txt", "content": base64.StdEncoding.EncodeToString([]byte("hello")), "mime_type": "text/plain"}}})
	if got != "Draft created with 1 attachment(s)! Draft ID: d1" {
		t.Fatalf("got %q", got)
	}
	msg, parts := sentMessage(t, h.fake.find("POST", "/gmail/v1/users/me/drafts")[0].Body)
	dec := new(mime.WordDecoder)
	if subject, _ := dec.DecodeHeader(msg.Header.Get("Subject")); subject != "Grüße" {
		t.Fatalf("subject = %q", msg.Header.Get("Subject"))
	}
	if to, _ := dec.DecodeHeader(msg.Header.Get("To")); to != "Zoë <zoe@example.com>" {
		t.Fatalf("to = %q", msg.Header.Get("To"))
	}
	if parts["file:notes.txt"] != "hello" || !strings.Contains(parts["text/html"], "<p>Hi</p>") || strings.TrimSpace(parts["text/plain"]) != "Hi" {
		t.Fatalf("parts = %v", parts)
	}

	h.fake.json("GET /gmail/v1/users/me/messages/m1", gmailMessageJSON("m1"))
	h.fake.json("GET /gmail/v1/users/me/messages/m1/attachments/att1", `{"size":3,"data":"`+base64.RawURLEncoding.EncodeToString([]byte("pdf"))+`"}`)
	h.fake.json("POST /gmail/v1/users/me/messages/send", `{"id":"f1"}`)
	got = h.ok(t, "send_gmail_message", map[string]any{"to": "carol@example.com", "forward_message_id": "m1", "body": "FYI"})
	if got != "Email forwarded with 1 attachment(s)! Message ID: f1" {
		t.Fatalf("got %q", got)
	}
	msg, parts = sentMessage(t, h.fake.find("POST", "/gmail/v1/users/me/messages/send")[0].Body)
	if msg.Header.Get("Subject") != "Fwd: Hello" || parts["file:a.pdf"] != "pdf" {
		t.Fatalf("forward = %v %v", msg.Header, parts)
	}
	if !strings.Contains(parts["text/plain"], "---------- Forwarded message ---------") || !strings.Contains(parts["text/plain"], "Date: Mon, 21 Dec 2026 at 9:05") {
		t.Fatalf("forward plain = %q", parts["text/plain"])
	}

	text, isErr := h.call(t, "draft_gmail_message", map[string]any{"to": "x@example.com", "subject": "s", "body": "b",
		"attachments": []map[string]any{{"path": "/etc/passwd"}}})
	if !isErr || !strings.Contains(text, "No valid attachments were added.") || !strings.Contains(text, "attachment directory") {
		t.Fatalf("path outside dir: %v %s", isErr, text)
	}
}

func TestBatchModifyVerifiesEachMessage(t *testing.T) {
	h := newHarness(t)
	h.fake.json("POST /gmail/v1/users/me/messages/batchModify", `{}`)
	h.fake.json("GET /gmail/v1/users/me/messages/m1", `{"id":"m1","labelIds":["Label_1"]}`)
	h.fake.json("GET /gmail/v1/users/me/messages/m2", `{"id":"m2","labelIds":["INBOX"]}`)
	got := h.ok(t, "batch_modify_gmail_message_labels", map[string]any{"message_ids": []string{"m1", "m2", "m3"}, "add_label_ids": []string{"Label_1"}})
	want := "Label changes for 3 message ID(s): Added labels: Label_1\nApplied: 1/3\n" +
		"No such message (1): m3\n  These IDs do not currently resolve to messages in this mailbox, so the requested change could not be verified. " +
		"One possible cause is passing a THREAD id where a MESSAGE id is required.\n" +
		"Unchanged (1): m2\n  These messages exist but their labels do not match the request."
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestLabelsAndFilters(t *testing.T) {
	h := newHarness(t)
	h.fake.json("GET /gmail/v1/users/me/labels", `{"labels":[{"id":"INBOX","name":"INBOX","type":"system"},{"id":"Label_2","name":"Work/B","type":"user"},{"id":"Label_1","name":"Work/A","type":"user"}]}`)
	if got := h.ok(t, "list_gmail_labels", map[string]any{"compact": true, "prefix": "Work/"}); got != `{"count": 2, "labels": [{"id": "Label_1", "name": "Work/A"}, {"id": "Label_2", "name": "Work/B"}]}` {
		t.Fatalf("compact = %s", got)
	}
	if got := h.ok(t, "list_gmail_labels", map[string]any{"include_system": false, "prefix": "None/"}); got != "No user labels found with prefix 'None/'." {
		t.Fatalf("empty = %s", got)
	}
	text, isErr := h.call(t, "manage_gmail_label", map[string]any{"action": "create", "name": "X", "background_color": "#123456", "text_color": "#ffffff"})
	if !isErr || !strings.HasPrefix(text, "background_color '#123456' is not a Gmail label color.") {
		t.Fatalf("color: %v %s", isErr, text)
	}
	h.fake.json("GET /gmail/v1/users/me/settings/filters", `{"filter":[{"id":"f1","criteria":{"from":"boss@example.com","size":1000,"sizeComparison":"larger"},"action":{"addLabelIds":["Label_1"]}}]}`)
	want := "Found 1 filters:\n\n🔹 Filter ID: f1\n  Criteria:\n    • From: boss@example.com\n    • Size larger 1000 bytes\n  Actions:\n    • Add labels: Label_1"
	if got := h.ok(t, "list_gmail_filters", map[string]any{}); got != want {
		t.Fatalf("filters:\n%s", got)
	}
	h.fake.json("GET /gmail/v1/users/me/settings/filters/f1", `{"id":"f1","criteria":{"from":"boss@example.com","subject":"q 1"},"action":{"addLabelIds":["Label_1"]}}`)
	h.fake.json("GET /gmail/v1/users/me/messages", `{"messages":[{"id":"a"},{"id":"b"}]}`)
	got := h.ok(t, "manage_gmail_filter", map[string]any{"action": "apply", "filter_id": "f1", "dry_run": true})
	if got != "DRY RUN: nothing changed.\nQuery: from:boss@example.com subject:(q 1)\nMatching messages: 2\nAdd labels: Label_1" {
		t.Fatalf("apply:\n%s", got)
	}
	if len(h.fake.find("POST", "/gmail/v1/users/me/messages/batchModify")) != 0 {
		t.Fatal("dry run modified messages")
	}
}

func TestThreadAnalysis(t *testing.T) {
	h := newHarness(t)
	reply := strings.Replace(strings.Replace(gmailMessageJSON("m2"), `"Bob <bob@example.com>"`, `"Me <me+x@example.com>"`, 1), `"labelIds":["INBOX"]`, `"internalDate":"1798281600000","labelIds":["SENT"]`, 1)
	h.fake.json("GET /gmail/v1/users/me/threads/t1", `{"id":"t1","messages":[`+gmailMessageJSON("m1")+`,`+reply+`]}`)
	res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_gmail_thread_content", Arguments: map[string]any{"thread_id": "t1", "include_analysis": true}})
	if err != nil || res.IsError {
		t.Fatalf("thread: %v %v", err, res)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var out struct {
		Content  string         `json:"content"`
		Analysis map[string]any `json:"analysis"`
	}
	_ = json.Unmarshal(raw, &out)
	if !strings.HasPrefix(out.Content, "Thread ID: t1\nSubject: Hello\nMessages: 2\n\n=== Message 1 ===\nFrom: Bob <bob@example.com>") {
		t.Fatalf("content = %s", out.Content)
	}
	if out.Analysis["ball_in_court_of"] != "them" || out.Analysis["last_sender"] != "Me <me+x@example.com>" || out.Analysis["message_count"] != float64(2) {
		t.Fatalf("analysis = %v", out.Analysis)
	}
	if out.Analysis["last_timestamp"] != "2026-12-26T10:40:00+00:00" {
		t.Fatalf("last_timestamp = %v", out.Analysis["last_timestamp"])
	}
}

func TestErrorsLookLikeWorkspaceMCP(t *testing.T) {
	h := newHarness(t)
	h.fake.on("GET /gmail/v1/users/me/labels", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":403,"message":"Insufficient Permission","errors":[{"reason":"insufficientPermissions"}]}}`)
	})
	text, isErr := h.call(t, "list_gmail_labels", map[string]any{})
	want := "API error in list_gmail_labels: HTTP 403: Insufficient Permission. You might need to re-authenticate for user 'me@example.com'. " +
		"LLM: Ask the user to link the Google account again from the CLIProxyAPI dashboard."
	if !isErr || text != want {
		t.Fatalf("got %v %q", isErr, text)
	}
	text, isErr = h.call(t, "modify_gmail_message_labels", map[string]any{"message_id": "m1"})
	if !isErr || text != "At least one of add_label_ids or remove_label_ids must be provided." {
		t.Fatalf("user error: %v %q", isErr, text)
	}
	h.creds.RefreshToken = "revoked"
	text, isErr = h.call(t, "list_calendars", map[string]any{})
	if !isErr || !strings.Contains(text, "link the Google account again") {
		t.Fatalf("revoked: %v %q", isErr, text)
	}
}

func TestDecodeCoercesStringArguments(t *testing.T) {
	var in struct {
		IDs   []string `json:"ids"`
		Limit int      `json:"limit"`
		On    bool     `json:"on"`
		Name  string   `json:"name"`
	}
	if err := decode(json.RawMessage(`{"ids":"[\"a\",\"b\"]","limit":"7","on":"true","name":"[x]"}`), &in); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in.IDs, []string{"a", "b"}) || in.Limit != 7 || !in.On || in.Name != "[x]" {
		t.Fatalf("decoded %+v", in)
	}
}

func TestFormatBodyPrefersHTMLWhenPlainIsAPlaceholder(t *testing.T) {
	html := "<p>" + strings.Repeat("Real newsletter content. ", 10) + "</p>"
	got := formatBodyContent("Your client does not support HTML", html, "text", false, htmlBodyTruncateLimit)
	if !strings.HasPrefix(got, "Real newsletter content.") {
		t.Fatalf("got %q", got)
	}
}
