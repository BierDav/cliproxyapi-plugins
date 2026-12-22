package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/BierDav/cliproxyapi-plugins/hub/hubmcp"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

// fakeHost answers the credential callbacks from creds (file name to JSON).
// disabled names are listed as disabled; fail makes every listing fail.
type fakeHost struct {
	mu       sync.Mutex
	creds    map[string]json.RawMessage
	disabled map[string]bool
	fail     bool
	logs     []string
}

func installHost(t *testing.T, creds map[string]any) *fakeHost {
	t.Helper()
	h := &fakeHost{creds: map[string]json.RawMessage{}, disabled: map[string]bool{}}
	for name, c := range creds {
		if raw, ok := c.(string); ok {
			h.creds[name] = json.RawMessage(raw)
			continue
		}
		h.creds[name], _ = json.Marshal(c)
	}
	old := hostCall
	hostCall = func(method string, payload any) (json.RawMessage, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		switch method {
		case pluginabi.MethodHostAuthList:
			if h.fail {
				return nil, errors.New("host is down")
			}
			files := []map[string]any{}
			for name, raw := range h.creds {
				var head struct{ Type string }
				_ = json.Unmarshal(raw, &head)
				files = append(files, map[string]any{"auth_index": name, "name": name, "type": head.Type, "disabled": h.disabled[name]})
			}
			sort.Slice(files, func(i, j int) bool { return files[i]["name"].(string) < files[j]["name"].(string) })
			return json.Marshal(map[string]any{"files": files})
		case pluginabi.MethodHostAuthGet:
			raw, ok := h.creds[payload.(map[string]string)["auth_index"]]
			if !ok {
				return nil, errors.New("unknown credential")
			}
			return json.Marshal(map[string]any{"json": raw})
		case pluginabi.MethodHostLog:
			p := payload.(map[string]any)
			h.logs = append(h.logs, p["message"].(string))
			return json.RawMessage(`{}`), nil
		}
		return nil, errors.New("host refused " + method)
	}
	t.Cleanup(func() { hostCall = old })
	return h
}

func TestLoadAccountsMapsCredentials(t *testing.T) {
	h := installHost(t, map[string]any{
		"mcp-google-old.json": map[string]any{"type": "mcp-google", "email": "old@example.com", "refresh_token": "r-old", "client_id": "cid", "client_secret": "cs", "scopes": []string{"gmail.readonly"}, "linked_at": "2026-01-01T00:00:00Z"},
		"mcp-google-new.json": map[string]any{"type": "mcp-google", "email": "new@example.com", "refresh_token": "r-new", "client_id": " cid ", "client_secret": "cs", "scopes": "a b", "linked_at": "2026-06-01T00:00:00Z"},
		"mcp-google-bad.json": map[string]any{"type": "mcp-google", "email": "bad@example.com"},
		"mcp-mailbox-b.json": map[string]any{"type": "mcp-mailbox", "alias": "uni", "provider": "imap", "email": "u@example.net", "host": "imap.example.net", "port": 993,
			"smtp_host": "smtp.example.net", "smtp_port": 587, "username": "user", "password": "pw", "read_only": true, "allowed_recipients": []string{"x@example.com"}, "daily_send_limit": 5},
		"mcp-mailbox-a.json":    map[string]any{"type": "mcp-mailbox", "alias": "work", "provider": "jmap", "email": "w@example.com", "host": "jmap.example.com", "session_url": "https://jmap.example.com/s", "password": "pw2"},
		"mcp-mailbox-c.json":    map[string]any{"type": "mcp-mailbox", "alias": "bad alias", "provider": "imap", "email": "x", "host": "h", "smtp_host": "s", "password": "p"},
		"mcp-mailbox-d.json":    map[string]any{"type": "mcp-mailbox", "alias": "nosmtp", "provider": "imap", "email": "x", "host": "h", "password": "p"},
		"mcp-mailbox-off.json":  map[string]any{"type": "mcp-mailbox", "alias": "off", "provider": "jmap", "email": "x", "host": "h", "password": "p"},
		"mcp-mailbox-junk.json": `{"type":"mcp-mailbox","port":"not a number"}`,
		"mcp-moodle-a.json":     map[string]any{"type": "mcp-moodle", "url": "https://a.example", "token": "ta", "full_name": "A", "linked_at": "2026-01-01T00:00:00Z"},
		"mcp-moodle-b.json":     map[string]any{"type": "mcp-moodle", "url": "https://b.example", "token": "tb", "linked_at": "2026-06-01T00:00:00Z"},
		"mcp-moodle-c.json":     map[string]any{"type": "mcp-moodle", "url": "https://c.example", "linked_at": "2026-12-01T00:00:00Z"},
		"codex-1.json":          map[string]any{"type": "codex", "email": "m@example.com"},
	})
	h.disabled["mcp-mailbox-off.json"] = true

	got, err := loadAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := hubmcp.Accounts{
		Google: []hubmcp.GoogleAccount{
			{Email: "new@example.com", RefreshToken: "r-new", ClientID: "cid", ClientSecret: "cs"},
			{Email: "old@example.com", RefreshToken: "r-old", ClientID: "cid", ClientSecret: "cs"},
		},
		Mailboxes: []hubmcp.MailboxAccount{
			{Alias: "work", Provider: "jmap", Email: "w@example.com", Host: "jmap.example.com", SessionURL: "https://jmap.example.com/s", Password: "pw2"},
			{Alias: "uni", Provider: "imap", Email: "u@example.net", Host: "imap.example.net", Port: 993, Username: "user", Password: "pw"},
		},
		Moodle: &hubmcp.MoodleAccount{URL: "https://b.example", Token: "tb"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("accounts =\n%+v\nwant\n%+v", got, want)
	}
	// The bad Google account, the two invalid mailboxes and the undecodable
	// one are logged; the logs never carry secrets.
	if len(h.logs) != 4 {
		t.Fatalf("logs = %q", h.logs)
	}

	h.fail = true
	if _, err := loadAccounts(context.Background()); err == nil || !strings.Contains(err.Error(), "host is down") {
		t.Fatalf("listing failure err = %v", err)
	}
}

func call(t *testing.T, method, request string) string {
	t.Helper()
	raw, failed := plugin.Call(method, []byte(request))
	if failed {
		t.Fatalf("%s failed: %s", method, raw)
	}
	return string(raw)
}

func TestRegisterServesHubTools(t *testing.T) {
	h := installHost(t, map[string]any{})
	request, _ := json.Marshal(map[string][]byte{"config_yaml": nil})
	reg := call(t, "plugin.register", string(request))
	if !strings.Contains(reg, `"mcp_servers":[{"name":"hub"`) {
		t.Fatalf("registration = %s", reg)
	}
	// A reconfiguration keeps the running server.
	call(t, "plugin.register", string(request))

	list := call(t, mcpserver.MethodToolsList, `{"server":"hub"}`)
	var env struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(list), &env); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range env.Result.Tools {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "contacts_create,contacts_get,contacts_list,contacts_update,mail_changes,moodle_assignments,moodle_submit_files,moodle_submit_text" {
		t.Fatalf("tools = %v", names)
	}

	// No account linked: Moodle tools fail, mail_changes baselines nothing.
	res := call(t, mcpserver.MethodToolsCall, `{"server":"hub","name":"moodle_assignments","arguments":{}}`)
	if !strings.Contains(res, `"isError":true`) || !strings.Contains(res, "no Moodle account is linked") {
		t.Fatalf("moodle_assignments = %s", res)
	}
	res = call(t, mcpserver.MethodToolsCall, `{"server":"hub","name":"mail_changes","arguments":{}}`)
	if strings.Contains(res, `"isError":true`) || !strings.Contains(res, `"accounts":[]`) || !strings.Contains(res, `"cursor":"`) {
		t.Fatalf("mail_changes = %s", res)
	}

	// A host that cannot list credentials fails the call, not the plugin.
	h.mu.Lock()
	h.fail = true
	h.mu.Unlock()
	res = call(t, mcpserver.MethodToolsCall, `{"server":"hub","name":"mail_changes","arguments":{}}`)
	if !strings.Contains(res, `"isError":true`) || !strings.Contains(res, "read the linked accounts") {
		t.Fatalf("mail_changes with failing host = %s", res)
	}
}

// A JMAP mailbox may give a session URL instead of a host, as the mail plugin
// accepts; IMAP still needs a host.
func TestValidateMailboxAcceptsJMAPSessionURLWithoutHost(t *testing.T) {
	jmap := mailboxCredential{Alias: "work", Provider: "jmap", Email: "w@example.com", SessionURL: "https://jmap.example.com/s", Password: "pw"}
	if err := validateMailbox(jmap); err != nil {
		t.Fatalf("JMAP with session_url only: %v", err)
	}
	jmap.SessionURL = "http://jmap.example.com/s"
	if err := validateMailbox(jmap); err == nil {
		t.Fatal("JMAP with an http session_url was accepted")
	}
	imap := mailboxCredential{Alias: "home", Provider: "imap", Email: "h@example.com", SMTPHost: "smtp.example.com", SessionURL: "https://x", Password: "pw"}
	if err := validateMailbox(imap); err == nil {
		t.Fatal("IMAP without host was accepted")
	}
}
