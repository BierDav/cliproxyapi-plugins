package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// liveTools are the tools the gateway's matrix connector exposed (the
// mcp__cliproxy__matrix__* tools), the compatibility reference.
var liveTools = []string{"admin_get_power_levels", "admin_set_power_level", "bootstrap_cross_signing", "download_attachment",
	"get_account_data", "get_event_receipts", "get_presence", "get_room_state", "get_space_hierarchy", "get_unread_summary",
	"get_user_receipts", "ignore_user", "invite_user", "invites_accept", "invites_list", "invites_reject", "join_room",
	"leave_room", "list_ignored_users", "list_joined_rooms", "list_recent_activity", "list_threads_in_room", "mark_read",
	"me_set_avatar", "me_set_displayname", "message_edit", "message_forward", "read_reactions", "read_recent_messages",
	"read_thread", "redact_message", "request_room_keys", "room_ban", "room_create", "room_create_dm", "room_info",
	"room_kick", "room_members", "room_pin_message", "room_unban", "room_unpin_message", "search_messages", "send_audio",
	"send_broadcast", "send_bulk", "send_contact", "send_file", "send_file_bytes", "send_image_from_url", "send_reaction",
	"send_text_message", "send_tts_voice_message", "send_video", "send_voice_message", "set_account_data",
	"set_audit_room", "set_presence", "set_room_name", "set_room_topic", "unignore_user", "upload_media_from_url",
	"users_get_profile", "verify_status", "whoami"}

// minimalHomeserver answers what matrix-sdk asks a fresh device for, with
// an account in no rooms.
type minimalHomeserver struct {
	mu       sync.Mutex
	requests []string
}

func (m *minimalHomeserver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.requests = append(m.requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	m.mu.Unlock()
	_, _ = io.Copy(io.Discard, r.Body)
	w.Header().Set("Content-Type", "application/json")
	switch p := r.URL.Path; {
	case p == "/_matrix/client/versions":
		_, _ = io.WriteString(w, `{"versions":["v1.1","v1.11"]}`)
	case r.Header.Get("Authorization") != "Bearer secret-token":
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"errcode":"M_UNKNOWN_TOKEN","error":"unknown token"}`)
	case p == "/_matrix/client/v3/account/whoami":
		_, _ = io.WriteString(w, `{"user_id":"@alice:example.org","device_id":"MATRIXMCP-TEST"}`)
	case p == "/_matrix/client/v3/joined_rooms":
		_, _ = io.WriteString(w, `{"joined_rooms":[]}`)
	case strings.HasSuffix(p, "/filter"):
		_, _ = io.WriteString(w, `{"filter_id":"1"}`)
	case p == "/_matrix/client/v3/sync":
		if r.URL.Query().Has("since") {
			time.Sleep(200 * time.Millisecond)
		}
		_, _ = io.WriteString(w, `{"next_batch":"s1"}`)
	case p == "/_matrix/client/v3/keys/upload":
		_, _ = io.WriteString(w, `{"one_time_key_counts":{"signed_curve25519":50}}`)
	case p == "/_matrix/client/v3/keys/query":
		_, _ = io.WriteString(w, `{"device_keys":{}}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"errcode":"M_NOT_FOUND","error":"not here"}`)
	}
}

func (m *minimalHomeserver) saw(prefix string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.ContainsFunc(m.requests, func(r string) bool { return strings.HasPrefix(r, prefix) })
}

func toolResult(t *testing.T, raw json.RawMessage) (map[string]any, bool) {
	t.Helper()
	var res struct {
		IsError           bool           `json:"isError"`
		StructuredContent map[string]any `json:"structuredContent"`
		Content           []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("result %s: %v", raw, err)
	}
	return res.StructuredContent, res.IsError
}

// TestRustEngineEndToEnd drives matrix-mcp's tools through the C API against
// a fake homeserver behind the sync relay.
func TestRustEngineEndToEnd(t *testing.T) {
	e := rustEngine{}
	if err := e.Init("warn"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Shutdown)

	raw, err := e.ListTools()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range raw {
		var meta struct {
			Name        string         `json:"name"`
			InputSchema map[string]any `json:"inputSchema"`
		}
		if err := json.Unmarshal(tool, &meta); err != nil || meta.InputSchema["type"] != "object" {
			t.Fatalf("tool %s: %v", tool, err)
		}
		names = append(names, meta.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, liveTools) {
		t.Fatalf("tools differ from the live gateway:\n got %v\nwant %v", names, liveTools)
	}
	if _, err := buildServer(raw); err != nil {
		t.Fatalf("go-sdk refuses the tools: %v", err)
	}

	hs := &minimalHomeserver{}
	upstream := httptest.NewServer(hs)
	defer upstream.Close()
	stateDir := t.TempDir()
	r, err := newRelay(upstream.URL, filepath.Join(stateDir, "sync-relay"), syncWindow)
	if err != nil {
		t.Fatal(err)
	}
	r.logf = t.Logf
	relayURL, err := r.start()
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()

	account := engineAccount{UserID: "@alice:example.org", DeviceID: "MATRIXMCP-TEST", AccessToken: "secret-token", HomeserverURL: relayURL}
	settings := engineSettings{StateDir: stateDir, StorePepper: strings.Repeat("p", 64), SetupURL: "https://ai.example.com/connect",
		RateLimitReadsPerMin: 1000, RateLimitWritesPerMin: 1000, DownloadMaxBytes: 1 << 20, UploadMaxBytes: 1 << 20}

	// whoami answers from the account alone.
	out, err := e.CallTool(account, settings, "whoami", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, isErr := toolResult(t, out); isErr || got["mxid"] != "@alice:example.org" || got["device_id"] != "MATRIXMCP-TEST" {
		t.Fatalf("whoami = %s", out)
	}

	// list_joined_rooms builds the client: encrypted store under state_dir,
	// sync through the relay.
	out, err = e.CallTool(account, settings, "list_joined_rooms", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, isErr := toolResult(t, out); isErr || got["rooms"] == nil {
		t.Fatalf("list_joined_rooms = %s", out)
	}
	stores, _ := filepath.Glob(filepath.Join(stateDir, "store", "*", "matrix-sdk-crypto.sqlite3"))
	if len(stores) != 1 {
		t.Fatalf("crypto store not created: %v", stores)
	}
	if marker, _ := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(stores[0])), filepath.Base(filepath.Dir(stores[0]))+".device")); string(marker) != "MATRIXMCP-TEST" {
		t.Fatalf("device marker = %q", marker)
	}
	deadline := time.Now().Add(20 * time.Second)
	for !(hs.saw("GET /_matrix/client/v3/joined_rooms") && hs.saw("GET /_matrix/client/v3/sync?filter=1") && hs.saw("POST /_matrix/client/v3/keys/upload")) {
		if time.Now().After(deadline) {
			t.Fatalf("no relayed initial sync and key upload; homeserver saw %v", hs.requests)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Invalid arguments come back as a tool error, not a failed call.
	out, err = e.CallTool(account, settings, "read_recent_messages", json.RawMessage(`{"room_id":"not a room"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, isErr := toolResult(t, out); !isErr {
		t.Fatalf("bad room id = %s", out)
	}

	// A revoked token surfaces as matrix-mcp's auth-expired tool error.
	revoked := account
	revoked.AccessToken = "revoked"
	out, err = e.CallTool(revoked, settings, "get_presence", json.RawMessage(`{"user_id":"@bob:example.org"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, isErr := toolResult(t, out); !isErr {
		t.Fatalf("revoked token = %s", out)
	}

	// Another device for the same account keeps the old store aside.
	if err := e.Stop(account.UserID); err != nil {
		t.Fatal(err)
	}
	moved := account
	moved.DeviceID = "MATRIXMCP-OTHER"
	if _, err := e.CallTool(moved, settings, "whoami", nil); err != nil {
		t.Fatal(err)
	}
	if aside, _ := filepath.Glob(filepath.Join(stateDir, "store", "*.device-MATRIXMCP-TEST")); len(aside) != 1 {
		t.Fatalf("old store not kept aside: %v", aside)
	}

	if _, err := e.Recover(account, settings, " "); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty recovery key: %v", err)
	}
}
