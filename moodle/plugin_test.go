package main

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
)

func TestMain(m *testing.M) {
	// ts2s formats in local time, as Moodle-MCP did.
	time.Local = time.UTC
	os.Exit(m.Run())
}

// liveSchemas are the input schemas the gateway exposed for these tools
// before the move (mcp__cliproxy__moodle__*).
var liveSchemas = map[string]string{
	"moodle_site_info":           `{"additionalProperties":false,"properties":{},"type":"object"}`,
	"moodle_list_courses":        `{"additionalProperties":false,"properties":{},"type":"object"}`,
	"moodle_pending_assignments": `{"properties":{"ahead_days":{"default":14,"description":"Due-soon window in days (default 14)","type":"integer"},"course_ids":{"description":"Restrict to these course ids; omit for all courses","items":{"type":"integer"},"type":"array"}},"type":"object"}`,
	"moodle_quiz_status":         `{"properties":{"course_ids":{"description":"Restrict to these course ids; omit for all courses","items":{"type":"integer"},"type":"array"},"only_pending":{"default":false,"description":"Return only quizzes without a finished attempt (default false)","type":"boolean"}},"type":"object"}`,
	"moodle_recent_updates":      `{"properties":{"course_ids":{"description":"Restrict to these course ids; omit for all courses","items":{"type":"integer"},"type":"array"},"days":{"default":7,"description":"How many days to look back (default 7)","type":"integer"}},"type":"object"}`,
	"moodle_weekly_digest":       `{"properties":{"ahead_days":{"default":14,"description":"Due-soon window in days (default 14)","type":"integer"},"days":{"default":7,"description":"How many days of additions to look back (default 7)","type":"integer"}},"type":"object"}`,
}

func TestToolsMatchTheLiveGateway(t *testing.T) {
	cs := session(t)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, tool := range res.Tools {
		want, ok := liveSchemas[tool.Name]
		if !ok {
			t.Errorf("unexpected tool %s", tool.Name)
			continue
		}
		seen[tool.Name] = true
		raw, _ := json.Marshal(tool.InputSchema)
		var got, exp any
		_ = json.Unmarshal(raw, &got)
		_ = json.Unmarshal([]byte(want), &exp)
		if !reflect.DeepEqual(got, exp) {
			t.Errorf("%s schema\n got %s\nwant %s", tool.Name, raw, want)
		}
	}
	if len(seen) != len(liveSchemas) {
		t.Fatalf("tools = %v", seen)
	}
}

func TestParseConfig(t *testing.T) {
	cfg, err := parseConfig([]byte("public_base_url: https://ai.example.com/\nsite_url: moodle.example.edu/\n"))
	if err != nil || cfg.PublicBaseURL != "https://ai.example.com" || cfg.SiteURL != "https://moodle.example.edu" {
		t.Fatalf("cfg = %+v, %v", cfg, err)
	}
	for _, bad := range []string{"public_base_url: ftp://x", "site_url: http://moodle.example.edu", "site_url: [", "site_url: https://u:p@m.example"} {
		if _, err := parseConfig([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestRegisterServesMoodleTools(t *testing.T) {
	request, _ := json.Marshal(map[string][]byte{"config_yaml": nil})
	raw, failed := plugin.Call("plugin.register", request)
	reg := string(raw)
	if failed || !strings.Contains(reg, `"mcp_servers":[{"name":"moodle"`) || !strings.Contains(reg, `"auth_provider":true`) || !strings.Contains(reg, `"management_api":true`) {
		t.Fatalf("registration = %s", reg)
	}
	installHost(t, nil)
	raw, failed = plugin.Call(mcpserver.MethodToolsCall, []byte(`{"server":"moodle","name":"moodle_list_courses","arguments":{}}`))
	if failed || !strings.Contains(string(raw), `"isError":true`) || !strings.Contains(string(raw), "no Moodle account is linked") {
		t.Fatalf("unlinked call = %s", raw)
	}
}

func TestLinkedAccountPicksTheNewest(t *testing.T) {
	installHost(t, map[string]any{
		"mcp-moodle-a-1.json": account{Type: providerKey, URL: "https://a.example", Token: "ta", LinkedAt: "2026-01-01T00:00:00Z"},
		"mcp-moodle-b-1.json": account{Type: providerKey, URL: "https://b.example", Token: "tb", LinkedAt: "2026-06-01T00:00:00Z"},
		"mcp-moodle-c-1.json": account{Type: providerKey, URL: "https://c.example", LinkedAt: "2026-12-01T00:00:00Z"},
		"other.json":          map[string]any{"type": "mcp-google", "url": "https://d.example", "token": "td"},
	})
	acc, err := linkedAccount()
	if err != nil || acc.URL != "https://b.example" || acc.Token != "tb" {
		t.Fatalf("account = %+v, %v", acc, err)
	}
}

// An unlinked account is a tool error, not a protocol error.
func TestToolsWithoutAccount(t *testing.T) {
	installHost(t, nil)
	cs := session(t)
	for _, name := range []string{"moodle_site_info", "moodle_quiz_status"} {
		text, isErr := callText(t, cs, name, map[string]any{})
		if !isErr || !strings.Contains(text, "no Moodle account is linked") {
			t.Fatalf("%s = %q, %v", name, text, isErr)
		}
	}
}
