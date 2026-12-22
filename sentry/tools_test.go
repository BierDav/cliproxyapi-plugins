package main

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const issueAnswer = `{"id":"42","shortId":"APP-1A","title":"IllegalStateException: boom <x>","culprit":"com.acme.Main","permalink":"https://s/organizations/acme/issues/42/",
"level":"fatal","status":"unresolved","substatus":"new","priority":"high","issueCategory":"error","count":"12","userCount":3,"firstSeen":"2026-12-01T00:00:00Z","lastSeen":"2026-12-20T00:00:00Z",
"isUnhandled":true,"assignedTo":{"id":"7","type":"user","name":"Dev","email":"dev@example.com"},"project":{"id":"1","slug":"app"},"firstRelease":{"version":"1.0"},"lastRelease":null,
"activity":[{"type":"note","dateCreated":"2026-12-02T00:00:00Z","user":{"name":"Dev"},"data":{"text":"looking"}},{"type":"first_seen","dateCreated":"2026-12-01T00:00:00Z","user":null,"data":{}}]}`

const eventAnswer = `{"id":"e1","eventID":"e1","groupID":"42","title":"IllegalStateException: boom","platform":"java","dateCreated":"2026-12-20T00:00:00Z","previousEventID":"e0","nextEventID":null,
"tags":[{"key":"release","value":"1.2"},{"key":"odd","value":null}],"user":{"id":"u1","email":"a@example.com","data":{}},
"contexts":{"device":{"type":"device","model":"Pixel 9","simulator":false},"custom":"plain text"},"context":{"attempt":3},
"errors":[{"type":"native_missing_dsym","message":"missing"},{"type":"native_missing_dsym","message":"missing"}],
"entries":[
 {"type":"exception","data":{"values":[
   {"type":"IOException","value":"disk","module":"java.io","stacktrace":{"frames":[{"function":"read","module":"java.io.File","filename":"File.java","lineNo":10,"inApp":false}]}},
   {"type":"IllegalStateException","value":"boom","module":"java.lang","mechanism":{"type":"UncaughtExceptionHandler","handled":false},"stacktrace":{"frames":[
     {"function":"main","module":"android.os.Looper","filename":"Looper.java","lineNo":1,"inApp":false},
     {"function":"onCreate","module":"com.acme.Main","filename":"Main.kt","lineNo":20,"colNo":null,"inApp":true,"context":[[19,"val a = 1\n"],[20,"  error(\"boom\")"]],"vars":{"a":1}}]}}]}},
 {"type":"threads","data":{"values":[{"id":1,"name":"main","crashed":true,"stacktrace":null},{"id":2,"name":"worker","crashed":false,"stacktrace":{"frames":[{"inApp":false,"instructionAddr":"0x1"}]}}]}},
 {"type":"breadcrumbs","data":{"values":[{"timestamp":"t1","category":"nav","message":"old","level":"info"},{"timestamp":"t2","category":"http","message":"GET /","level":"error","data":{"status_code":500}}]}},
 {"type":"request","data":{"method":"GET","url":"https://app.example/x"}}]}`

func TestEveryToolHasASchema(t *testing.T) {
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := newMCPServer().Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	res, err := cs.ListTools(ctx, nil)
	if err != nil || len(res.Tools) != 22 {
		t.Fatalf("%d tools, %v", len(res.Tools), err)
	}
	writes := map[string]bool{"update_issue": true, "add_issue_note": true, "create_team": true, "create_project": true, "create_dsn": true}
	for _, tool := range res.Tools {
		raw, _ := json.Marshal(tool.InputSchema)
		var schema struct {
			Properties map[string]struct{ Description string }
		}
		_ = json.Unmarshal(raw, &schema)
		if tool.Name != "list_accounts" && schema.Properties["account"].Description == "" {
			t.Errorf("%s has no account argument: %s", tool.Name, raw)
		}
		for name, p := range schema.Properties {
			if p.Description == "" {
				t.Errorf("%s.%s has no description", tool.Name, name)
			}
		}
		if tool.Annotations.ReadOnlyHint == writes[tool.Name] {
			t.Errorf("%s: read-only = %v", tool.Name, tool.Annotations.ReadOnlyHint)
		}
	}
}

func TestSeveralAccountsOnSeveralServers(t *testing.T) {
	answers := map[string]string{"GET /api/0/organizations/acme/projects/": `[{"id":"1","slug":"app","name":"App","platform":"android","teams":[{"slug":"core"}]}]`}
	one, two := newSentry(t, answers), newSentry(t, answers)
	trust(t, one)
	work := one.account("work@example.com", "t-work")
	work.Name = "Work"
	installHost(t, work, one.account("me@example.com", "t-me"), two.account("me@example.com", "t-two"), two.account("gone@example.com", "bad"))

	res, text := callTool(t, "find_projects", nil)
	if !res.IsError {
		t.Fatalf("picked an account by itself: %s", text)
	}
	wantAll(t, text, "Work", one.host()+"/me@example.com", two.host()+"/me@example.com")

	for selector, want := range map[string]struct {
		server *fakeSentry
		token  string
	}{
		"work":                         {one, "t-work"},
		"work@example.com":             {one, "t-work"},
		one.host() + "/me@example.com": {one, "t-me"},
		two.host() + "/me@example.com": {two, "t-two"},
	} {
		wantAll(t, mustCall(t, "find_projects", map[string]any{"account": selector}), `"slug":"app"`, `"teams":["core"]`)
		if got := want.server.last(); got.Token != want.token || got.Path != "/api/0/organizations/acme/projects/" {
			t.Errorf("%s: %+v", selector, got)
		}
	}
	for _, ambiguous := range []string{"me@example.com", one.host(), "nobody"} {
		if res, text := callTool(t, "find_projects", map[string]any{"account": ambiguous}); !res.IsError || !strings.Contains(text, "set account to one of") {
			t.Errorf("%s: %s", ambiguous, text)
		}
	}

	// One broken account does not hide the others.
	text = mustCall(t, "list_accounts", nil)
	wantAll(t, text, `"account":"Work"`, `"organizations":[{"slug":"acme","name":"Acme"}]`, "event:write", "Invalid token")
}

// A link only ever goes to an account of its own server.
func TestLinksSelectTheServer(t *testing.T) {
	answers := map[string]string{"GET /api/0/organizations/other/issues/42/tags/": `[]`}
	one, two := newSentry(t, answers), newSentry(t, answers)
	trust(t, one)
	installHost(t, one.account("a", "t-one"), two.account("b", "t-two"))
	mustCall(t, "get_issue_tag_values", map[string]any{"issue": two.URL + "/organizations/other/issues/42/events/e1/?project=1"})
	if two.last().Token != "t-two" || len(one.requests) != 0 {
		t.Fatalf("one %v, two %v", one.requests, two.requests)
	}
	res, text := callTool(t, "get_issue_tag_values", map[string]any{"issue": "https://elsewhere.example/organizations/x/issues/1/"})
	if !res.IsError || !strings.Contains(text, "no account is linked for https://elsewhere.example") {
		t.Fatal(text)
	}
	if res, _ := callTool(t, "get_issue_tag_values", map[string]any{"account": "a", "issue": two.URL + "/organizations/other/issues/42/"}); !res.IsError || len(one.requests) != 0 {
		t.Fatal("account of another server used for a link")
	}
}

func TestParseLink(t *testing.T) {
	for raw, want := range map[string]link{
		"https://s.example/organizations/acme/issues/42/":                   {"https://s.example", "acme", "42", ""},
		"http://S.example:9000/organizations/acme/issues/42/events/e1/?x=1": {"http://s.example:9000", "acme", "42", "e1"},
		"https://acme.sentry.io/issues/42/events/latest/":                   {saasURL, "acme", "42", "latest"},
		"https://de.sentry.io/organizations/acme/issues/42/":                {saasURL, "acme", "42", ""},
		"https://sentry.io/issues/42/":                                      {saasURL, "", "42", ""},
	} {
		if got, err := parseLink(raw); err != nil || got != want {
			t.Errorf("%s = %+v, %v", raw, got, err)
		}
	}
	if _, err := parseLink("https://s.example/settings/"); err == nil {
		t.Error("accepted a link without an issue")
	}
}

func TestSearchIssues(t *testing.T) {
	s := setup(t, map[string]string{"GET /api/0/organizations/acme/issues/": "[" + issueAnswer + "]"})
	s.next = "0:25:0"
	text := mustCall(t, "search_issues", map[string]any{"project": "app"})
	wantAll(t, text, `"short_id":"APP-1A"`, `"events":"12"`, `"assigned_to":"Dev <dev@example.com>"`, "boom <x>", `"next_cursor":"0:25:0"`)
	q, _ := url.ParseQuery(s.last().Query)
	if q.Get("query") != "is:unresolved" || q.Get("projectSlug") != "app" || q.Has("project") || q.Get("limit") != "25" || q.Get("statsPeriod") != "14d" {
		t.Fatalf("query = %v", q)
	}
	mustCall(t, "search_issues", map[string]any{"query": "", "limit": 500, "cursor": "c"})
	q, _ = url.ParseQuery(s.last().Query)
	if !q.Has("query") || q.Get("query") != "" || q.Get("project") != "-1" || q.Get("limit") != "100" || q.Get("cursor") != "c" {
		t.Fatalf("query = %v", q)
	}
}

func TestGetIssue(t *testing.T) {
	s := setup(t, map[string]string{
		"GET /api/0/organizations/acme/issues/APP-1A/":           issueAnswer,
		"GET /api/0/organizations/acme/issues/42/events/latest/": eventAnswer,
	})
	text := mustCall(t, "get_issue", map[string]any{"issue": "APP-1A"})
	wantAll(t, text, "# APP-1A: IllegalStateException", "Status: unresolved (new)", "First release: 1.0", "Older event: e0",
		"java.lang.IllegalStateException: boom [unhandled, UncaughtExceptionHandler]\n    at onCreate in com.acme.Main (Main.kt:20) [app]\n        19 | val a = 1\n      > 20 |   error(\"boom\")\n      variables: a=1\n    at main in android.os.Looper",
		"Caused by: java.io.IOException: disk", "2 threads not shown", "t2 [http] GET / (error) {status_code=500}", "User: email=a@example.com, id=u1",
		"release=1.2", "device: model=Pixel 9, simulator=false", "custom: plain text", "attempt: 3", "GET https://app.example/x")
	if strings.Count(text, "native_missing_dsym") != 1 {
		t.Errorf("processing problems repeated:\n%s", text)
	}
	text = mustCall(t, "get_issue", map[string]any{"issue": "APP-1A", "all_threads": true, "breadcrumbs": 1})
	wantAll(t, text, `Thread 2 "worker"`, "at 0x1", "last 1 of 2")
	if strings.Contains(text, "[nav] old") {
		t.Error("breadcrumb limit ignored")
	}
	// The issue is still shown when its events have expired.
	delete(s.answers, "GET /api/0/organizations/acme/issues/42/events/latest/")
	wantAll(t, mustCall(t, "get_issue", map[string]any{"issue": "APP-1A"}), "# APP-1A", "The event could not be read")
	wantAll(t, mustCall(t, "get_issue_activity", map[string]any{"issue": "APP-1A"}), `"text":"looking"`, `"type":"first_seen"`)
}

func TestLongStackTracesKeepAppFrames(t *testing.T) {
	frames := make([]frame, 100) // oldest first
	for i := range frames {
		frames[i] = frame{Function: "lib"}
	}
	frames[10] = frame{Function: "mine", InApp: true}
	var b strings.Builder
	writeFrames(&b, frames, false)
	if text := b.String(); strings.Count(text, "at lib") != topFrames || !strings.Contains(text, "at mine [app]") ||
		!strings.Contains(text, "... 81 library frames") || !strings.Contains(text, "... 10 library frames") {
		t.Fatal(text)
	}
	b.Reset()
	writeFrames(&b, frames, true)
	if strings.Count(b.String(), "    at ") != 100 {
		t.Fatal(b.String())
	}
}

func TestUpdateIssue(t *testing.T) {
	s := setup(t, map[string]string{"PUT /api/0/organizations/acme/issues/42/": `{}`, "GET /api/0/organizations/acme/issues/42/": issueAnswer})
	for _, c := range []struct {
		args map[string]any
		body string
	}{
		{map[string]any{"status": "resolved", "assigned_to": "me"}, `{"assignedTo":"user:dev@example.com","status":"resolved"}`},
		{map[string]any{"status": "resolved_in_next_release"}, `{"status":"resolved","statusDetails":{"inNextRelease":true}}`},
		{map[string]any{"resolved_in_release": "1.2"}, `{"status":"resolved","statusDetails":{"inRelease":"1.2"}}`},
		{map[string]any{"status": "ignored"}, `{"status":"ignored","substatus":"archived_until_escalating"}`},
		{map[string]any{"status": "ignored", "ignore_minutes": 60}, `{"status":"ignored","statusDetails":{"ignoreDuration":60},"substatus":"archived_until_condition_met"}`},
		{map[string]any{"assigned_to": "none", "priority": "low"}, `{"assignedTo":"","priority":"low"}`},
	} {
		c.args["issue"] = "42"
		mustCall(t, "update_issue", c.args)
		if put := s.requests[len(s.requests)-2]; put.Method != "PUT" || put.Body != c.body {
			t.Errorf("%v sent %s", c.args, put.Body)
		}
	}
	before := len(s.requests)
	for _, args := range []map[string]any{{}, {"status": "deleted"}, {"priority": "urgent"}, {"ignore_minutes": 5}, {"status": "unresolved", "resolved_in_release": "1"}} {
		args["issue"], args["organization"] = "42", "acme"
		if res, text := callTool(t, "update_issue", args); !res.IsError {
			t.Errorf("%v accepted: %s", args, text)
		}
	}
	if len(s.requests) != before {
		t.Error("an invalid update reached Sentry")
	}
}

func TestSetupTools(t *testing.T) {
	key := `{"id":"k","name":"Default","isActive":true,"dsn":{"public":"https://k@s/1","secret":"https://k:s@s/1"}}`
	s := setup(t, map[string]string{
		"POST /api/0/teams/acme/core/projects/":              `{"id":"9","slug":"new-app","name":"New app"}`,
		"GET /api/0/projects/acme/new-app/keys/":             "[" + key + "]",
		"POST /api/0/projects/acme/app/keys/":                key,
		"POST /api/0/organizations/acme/teams/":              `{"id":"3","slug":"ops","name":"Ops"}`,
		"POST /api/0/organizations/acme/issues/42/comments/": `{"id":"77"}`,
	})
	wantAll(t, mustCall(t, "create_project", map[string]any{"team": "core", "name": "New app", "platform": "android"}), `"slug":"new-app"`, `"dsn":"https://k@s/1"`)
	if text := mustCall(t, "create_dsn", map[string]any{"project": "app", "name": "Default"}); strings.Contains(text, "k:s@") {
		t.Fatal("secret DSN returned")
	}
	wantAll(t, mustCall(t, "create_team", map[string]any{"name": "Ops"}), `"slug":"ops"`)
	wantAll(t, mustCall(t, "add_issue_note", map[string]any{"issue": "42", "text": "hi"}), "77")
	if s.last().Body != `{"text":"hi"}` {
		t.Fatalf("note = %+v", s.last())
	}
}

func TestSearchEventsAndReplays(t *testing.T) {
	s := setup(t, map[string]string{
		"GET /api/0/organizations/acme/events/":     `{"data":[{"title":"x","count()":5}],"meta":{}}`,
		"GET /api/0/organizations/acme/replays/":    `{"data":[{"id":"r1","duration":5,"count_errors":0,"urls":["a"],"environment":null}]}`,
		"GET /api/0/organizations/acme/replays/r1/": `{"data":{"id":"r1","urls":["a"],"tags":{}}}`,
	})
	wantAll(t, mustCall(t, "search_events", map[string]any{"fields": []string{"title", "count()"}, "sort": "-count()"}), `"count()":5`)
	if q, _ := url.ParseQuery(s.last().Query); len(q["field"]) != 2 || q.Get("dataset") != "errors" || q.Get("sort") != "-count()" {
		t.Fatalf("query = %v", q)
	}
	text := mustCall(t, "search_replays", nil)
	wantAll(t, text, `"count_errors":0`, "/organizations/acme/replays/r1/")
	if strings.Contains(text, "urls") || strings.Contains(text, "environment") {
		t.Fatal(text)
	}
	wantAll(t, mustCall(t, "get_replay", map[string]any{"replay_id": "r1"}), `"urls":["a"]`)
}

func TestAttachments(t *testing.T) {
	item := `{"id":"5","event_id":"e1","name":"log'; rm -rf ~ #.txt","type":"event.attachment","mimetype":"text/plain","size":12,"dateCreated":"2026-12-20T00:00:00Z"}`
	s := setup(t, map[string]string{
		"GET /api/0/organizations/acme/issues/42/":              issueAnswer,
		"GET /api/0/organizations/acme/issues/42/attachments/":  "[" + item + "]",
		"GET /api/0/projects/acme/app/events/e1/attachments/5/": item,
	})
	wantAll(t, mustCall(t, "find_attachments", map[string]any{"issue": "42"}), `"project":"app"`, `"event_id":"e1"`)
	res, text := callTool(t, "download_attachment", map[string]any{"project": "app", "event_id": "e1", "attachment_id": "5"})
	wantAll(t, text, "--output 'log_rm_-rf_.txt' 'cliproxy-download-url'")
	if strings.Contains(text, "good") {
		t.Fatal("token in the result text")
	}
	raw, _ := json.Marshal(res.Meta)
	wantAll(t, string(raw), s.URL+"/api/0/projects/acme/app/events/e1/attachments/5/?download=1", "Bearer good")
}

func TestAPIGet(t *testing.T) {
	s := setup(t, map[string]string{"GET /api/0/organizations/acme/monitors/": `[{"slug":"nightly"}]`})
	for _, p := range []string{"organizations/acme/monitors/?per_page=5", "/api/0/organizations/acme/monitors"} {
		wantAll(t, mustCall(t, "api_get", map[string]any{"path": p}), "nightly")
	}
	before := len(s.requests)
	for _, p := range []string{"https://evil.example/api/0/", "//evil.example/x/", "../../auth/", "organizations/%2e%2e/%2e%2e/%2e%2e/auth/", "a//b/"} {
		if res, text := callTool(t, "api_get", map[string]any{"path": p}); !res.IsError {
			t.Errorf("%s accepted: %s", p, text)
		}
	}
	if len(s.requests) != before {
		t.Fatalf("requests = %v", s.requests[before:])
	}
}

func TestSlugsCannotLeaveTheirPlace(t *testing.T) {
	setup(t, nil)
	for _, project := range []string{"..", "."} {
		if res, text := callTool(t, "find_dsns", map[string]any{"project": project}); !res.IsError || !strings.Contains(text, "invalid name") {
			t.Errorf("%q: %s", project, text)
		}
	}
	if p, _ := apiPath("projects", "a/b?c"); p != "/api/0/projects/a%2Fb%3Fc/" {
		t.Error(p)
	}
}
