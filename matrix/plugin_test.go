package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// fakeHost answers the host callbacks: credentials in memory, host.http.do
// served by homeserver.
type fakeHost struct {
	mu         sync.Mutex
	files      map[string]json.RawMessage
	saved      []string
	homeserver http.Handler
	requests   []string
}

func (h *fakeHost) call(method string, payload any) (json.RawMessage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch method {
	case pluginabi.MethodHostAuthList:
		var files []map[string]any
		for name, raw := range h.files {
			var meta struct{ Type string }
			_ = json.Unmarshal(raw, &meta)
			files = append(files, map[string]any{"auth_index": name, "name": name, "type": meta.Type})
		}
		return json.Marshal(map[string]any{"files": files})
	case pluginabi.MethodHostAuthGet:
		index := payload.(map[string]string)["auth_index"]
		return json.Marshal(map[string]any{"json": h.files[index]})
	case pluginabi.MethodHostAuthSave:
		p := payload.(map[string]any)
		name := p["name"].(string)
		h.files[name] = p["json"].(json.RawMessage)
		h.saved = append(h.saved, name)
		return json.RawMessage(`{}`), nil
	case pluginabi.MethodHostHTTPDo:
		p := payload.(map[string]any)
		req := httptest.NewRequest(p["method"].(string), p["url"].(string), bytes.NewReader(p["body"].([]byte)))
		req.Header = p["headers"].(http.Header)
		rec := httptest.NewRecorder()
		h.requests = append(h.requests, req.Method+" "+req.URL.Path)
		h.homeserver.ServeHTTP(rec, req)
		return json.Marshal(pluginapi.HTTPResponse{StatusCode: rec.Code, Headers: rec.Header(), Body: rec.Body.Bytes()})
	case pluginabi.MethodHostLog:
		return json.RawMessage(`{}`), nil
	}
	return nil, &json.UnsupportedValueError{Str: method}
}

// fakeEngine stands in for the Rust library.
type fakeEngine struct {
	mu        sync.Mutex
	calls     []string
	accounts  []engineAccount
	settings  []engineSettings
	recovered []string
	arguments []string
}

func (e *fakeEngine) record(op string, a engineAccount, s engineSettings) {
	e.calls = append(e.calls, op)
	e.accounts = append(e.accounts, a)
	e.settings = append(e.settings, s)
}

func (e *fakeEngine) Init(string) error { return nil }
func (e *fakeEngine) ListTools() ([]json.RawMessage, error) {
	return []json.RawMessage{
		json.RawMessage(`{"name":"whoami","description":"Return the authenticated Matrix user id and device id.","inputSchema":{"type":"object","properties":{}},"annotations":{"title":"Who am I","readOnlyHint":true}}`),
		json.RawMessage(`{"name":"send_text_message","description":"Send.","inputSchema":{"type":"object","properties":{"room_id":{"type":"string"},"body":{"type":"string"}},"required":["room_id","body"]}}`),
	}, nil
}
func (e *fakeEngine) CallTool(a engineAccount, s engineSettings, name string, args json.RawMessage) (json.RawMessage, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.record("call:"+name, a, s)
	e.arguments = append(e.arguments, string(args))
	return json.RawMessage(`{"content":[{"type":"text","text":"{\"mxid\":\"` + a.UserID + `\"}"}],"structuredContent":{"mxid":"` + a.UserID + `"}}`), nil
}
func (e *fakeEngine) Warm(a engineAccount, s engineSettings) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.record("warm", a, s)
	return nil
}
func (e *fakeEngine) Recover(a engineAccount, s engineSettings, key string) (json.RawMessage, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.record("recover", a, s)
	e.recovered = append(e.recovered, key)
	return json.RawMessage(`{"cross_signed":true,"key_backup_enabled":true}`), nil
}
func (e *fakeEngine) Stop(string) error { return nil }
func (e *fakeEngine) Shutdown()         {}

func (e *fakeEngine) snapshot() ([]string, []engineAccount, []engineSettings) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...), append([]engineAccount(nil), e.accounts...), append([]engineSettings(nil), e.settings...)
}

// setup installs a fake host and engine and configures the plugin.
func setup(t *testing.T, configYAML string, files map[string]string, homeserver http.Handler) (*fakeHost, *fakeEngine) {
	t.Helper()
	h := &fakeHost{files: map[string]json.RawMessage{}, homeserver: homeserver}
	for name, raw := range files {
		h.files[name] = json.RawMessage(raw)
	}
	e := &fakeEngine{}
	oldCall, oldEng := hostCall, eng
	hostCall, eng = h.call, e
	toolsOnce = sync.Once{}
	if err := configure([]byte(configYAML)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		shutdown()
		hostCall, eng = oldCall, oldEng
		toolsOnce = sync.Once{}
		current.mu.Lock()
		current.cfg = defaultConfig()
		current.mu.Unlock()
	})
	return h, e
}

func call(t *testing.T, method string, request any) (json.RawMessage, bool) {
	t.Helper()
	raw, _ := json.Marshal(request)
	envelope, failed := plugin.Call(method, raw)
	var env struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(envelope, &env); err != nil {
		t.Fatalf("envelope %s: %v", envelope, err)
	}
	if failed {
		return envelope, false
	}
	return env.Result, true
}

const aliceJSON = `{"type":"mcp-matrix","homeserver":"https://matrix.example.org","user_id":"@alice:example.org","device_id":"MATRIXMCP-OLD","access_token":"old-token","linked_at":"2026-01-01T00:00:00Z"}`
const bobJSON = `{"type":"mcp-matrix","homeserver":"https://matrix.example.org","user_id":"@bob:example.org","device_id":"BOBDEV","access_token":"bob-token"}`

func TestParseConfig(t *testing.T) {
	cfg, err := parseConfig(nil)
	if err != nil || cfg.InitialSync != syncWindow || cfg.RateReads != 180 || cfg.RateWrites != 30 ||
		cfg.DownloadMaxBytes != 5<<20 || cfg.UploadMaxBytes != 10<<20 || !strings.HasSuffix(cfg.StateDir, "matrix") {
		t.Fatalf("defaults = %+v (%v)", cfg, err)
	}
	cfg, err = parseConfig([]byte("homeserver: https://m.example.org/\npublic_base_url: https://ai.example.com/\ninitial_sync: pause\nrate_limit_reads_per_min: 5\nupload_max_mb: 1\n"))
	if err != nil || cfg.Homeserver != "https://m.example.org" || cfg.PublicBaseURL != "https://ai.example.com" ||
		cfg.InitialSync != syncPause || cfg.RateReads != 5 || cfg.UploadMaxBytes != 1<<20 {
		t.Fatalf("parsed = %+v (%v)", cfg, err)
	}
	for _, bad := range []string{"initial_sync: some", "homeserver: matrix.example.org", "store_pepper: short", "rate_limit_writes_per_min: 0", "download_max_mb: -1"} {
		if _, err := parseConfig([]byte(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestToolsActAsTheLinkedAccount(t *testing.T) {
	stateDir := t.TempDir()
	_, e := setup(t, "state_dir: "+stateDir+"\npublic_base_url: https://ai.example.com\n",
		map[string]string{"mcp-matrix-bob.json": bobJSON, "mcp-matrix-alice.json": aliceJSON, "other.json": `{"type":"codex"}`}, nil)

	list, ok := call(t, "mcp.tools.list", map[string]any{"server": "matrix"})
	if !ok || !strings.Contains(string(list), `"name":"whoami"`) || !strings.Contains(string(list), `"readOnlyHint":true`) ||
		!strings.Contains(string(list), `"required":["room_id","body"]`) {
		t.Fatalf("tools = %s", list)
	}

	res, ok := call(t, "mcp.tools.call", map[string]any{"server": "matrix", "name": "send_text_message",
		"arguments": map[string]any{"room_id": "!r:example.org", "body": "hi"}})
	if !ok || !strings.Contains(string(res), `"structuredContent":{"mxid":"@alice:example.org"}`) {
		t.Fatalf("call = %s", res)
	}
	calls, accounts, settings := e.snapshot()
	if calls[0] != "call:send_text_message" || accounts[0].UserID != "@alice:example.org" || accounts[0].AccessToken != "old-token" ||
		accounts[0].DeviceID != "MATRIXMCP-OLD" || !strings.HasPrefix(accounts[0].HomeserverURL, "http://127.0.0.1:") {
		t.Fatalf("engine got %v %+v", calls, accounts)
	}
	if e.arguments[0] != `{"body":"hi","room_id":"!r:example.org"}` {
		t.Fatalf("arguments = %s", e.arguments[0])
	}
	s := settings[0]
	if s.StateDir != stateDir || len(s.StorePepper) != 64 || s.RateLimitReadsPerMin != 180 ||
		s.SetupURL != "https://ai.example.com/v0/resource/plugins/cliproxyapi-matrix/connect" {
		t.Fatalf("settings = %+v", s)
	}
	info, err := os.Stat(filepath.Join(stateDir, "store-pepper"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("pepper file: %v %v", info, err)
	}

	// The pepper is generated once and kept.
	shutdown()
	if err := configure([]byte("state_dir: " + stateDir + "\nuser_id: '@bob:example.org'\n")); err != nil {
		t.Fatal(err)
	}
	call(t, "mcp.tools.call", map[string]any{"server": "matrix", "name": "whoami"})
	_, accounts, settings = e.snapshot()
	if accounts[1].UserID != "@bob:example.org" || settings[1].StorePepper != s.StorePepper {
		t.Fatalf("second call: %+v %+v", accounts[1], settings[1])
	}
}

// Without a configured user_id the tools act as the most recently linked
// account, not the alphabetically first; user_id still overrides it.
func TestServingAccountIsTheMostRecentlyLinked(t *testing.T) {
	carol := `{"type":"mcp-matrix","homeserver":"https://matrix.example.org","user_id":"@carol:example.org","device_id":"CAROLDEV","access_token":"carol-token","linked_at":"2026-06-01T00:00:00Z"}`
	setup(t, "state_dir: "+t.TempDir()+"\n",
		map[string]string{"mcp-matrix-alice.json": aliceJSON, "mcp-matrix-bob.json": bobJSON, "mcp-matrix-carol.json": carol}, nil)
	if a, err := servingAccount(); err != nil || a.UserID != "@carol:example.org" {
		t.Fatalf("serving account = %+v (%v)", a, err)
	}
	shutdown()
	if err := configure([]byte("state_dir: " + t.TempDir() + "\nuser_id: '@alice:example.org'\n")); err != nil {
		t.Fatal(err)
	}
	if a, err := servingAccount(); err != nil || a.UserID != "@alice:example.org" {
		t.Fatalf("configured account = %+v (%v)", a, err)
	}
}

func TestToolsWithoutAccountReportIt(t *testing.T) {
	setup(t, "state_dir: "+t.TempDir()+"\n", nil, nil)
	res, ok := call(t, "mcp.tools.call", map[string]any{"server": "matrix", "name": "whoami"})
	if !ok || !strings.Contains(string(res), `"isError":true`) || !strings.Contains(string(res), "no Matrix account is linked") {
		t.Fatalf("call = %s", res)
	}
}

func TestStateDirHasOneWriter(t *testing.T) {
	stateDir := t.TempDir()
	setup(t, "state_dir: "+stateDir+"\n", map[string]string{"a.json": aliceJSON}, nil)
	lock, err := os.OpenFile(filepath.Join(stateDir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	res, _ := call(t, "mcp.tools.call", map[string]any{"server": "matrix", "name": "whoami"})
	if !strings.Contains(string(res), "in use by another process") {
		t.Fatalf("call = %s", res)
	}
}

// fakeLogin is a homeserver's /login and /logout.
type fakeLogin struct {
	mu      sync.Mutex
	logins  []map[string]any
	logouts []string
}

func (f *fakeLogin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/_matrix/client/v3/login":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.logins = append(f.logins, body)
		if body["token"] != "login-token" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"errcode":"M_FORBIDDEN","error":"invalid login token"}`)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"new-token","user_id":"@alice:example.org","device_id":"`+body["device_id"].(string)+`"}`)
	case "/_matrix/client/v3/logout":
		f.logouts = append(f.logouts, r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, `{}`)
	case "/_matrix/client/v3/account/whoami":
		if r.Header.Get("Authorization") != "Bearer old-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"errcode":"M_UNKNOWN_TOKEN"}`)
			return
		}
		_, _ = io.WriteString(w, `{"user_id":"@alice:example.org","device_id":"MATRIXMCP-OLD"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func startSignIn(t *testing.T, authDir string) string {
	t.Helper()
	res, ok := call(t, pluginabi.MethodAuthLoginStart, map[string]any{"Host": map[string]any{"AuthDir": authDir}})
	if !ok {
		t.Fatalf("start: %s", res)
	}
	var start pluginapi.AuthLoginStartResponse
	_ = json.Unmarshal(res, &start)
	if start.URL != "https://ai.example.com/v0/resource/plugins/cliproxyapi-matrix/connect#state="+start.State || !validState(start.State) {
		t.Fatalf("start = %+v", start)
	}
	return start.State
}

func poll(t *testing.T, state string) (pluginapi.AuthLoginPollResponse, json.RawMessage, bool) {
	t.Helper()
	res, ok := call(t, pluginabi.MethodAuthLoginPoll, map[string]any{"State": state, "host_callback_id": "cb"})
	var out pluginapi.AuthLoginPollResponse
	if ok {
		_ = json.Unmarshal(res, &out)
	}
	return out, res, ok
}

func writeCallback(t *testing.T, authDir, state, code string) {
	t.Helper()
	data, _ := json.Marshal(map[string]string{"Code": code, "State": state})
	if err := os.WriteFile(filepath.Join(authDir, ".oauth-mcp-matrix-"+state+".oauth"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func waitSetup(t *testing.T, state string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		res, ok := call(t, pluginabi.MethodManagementHandle, map[string]any{"Method": "GET", "Path": "/v0/resource/plugins/cliproxyapi-matrix/connect/status",
			"Query": url.Values{"state": {state}}})
		var resp pluginapi.ManagementResponse
		_ = json.Unmarshal(res, &resp)
		var status map[string]any
		_ = json.Unmarshal(resp.Body, &status)
		if !ok || resp.StatusCode != http.StatusOK {
			t.Fatalf("status: %s", res)
		}
		if status["setup"] == "done" || status["setup"] == "failed" || time.Now().After(deadline) {
			return status
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSignInKeepsTheDeviceAndUnlocksE2EE(t *testing.T) {
	authDir := t.TempDir()
	hs := &fakeLogin{}
	h, e := setup(t, "state_dir: "+t.TempDir()+"\nhomeserver: https://matrix.example.org\npublic_base_url: https://ai.example.com\n",
		map[string]string{"mcp-matrix-alice-example.org.json": aliceJSON}, hs)

	state := startSignIn(t, authDir)
	if out, res, ok := poll(t, state); !ok || out.Status != pluginapi.AuthLoginStatusPending {
		t.Fatalf("first poll = %s", res)
	}
	writeCallback(t, authDir, state, `{"login_token":"login-token","recovery_key":"EsTx recovery"}`)
	out, res, ok := poll(t, state)
	if !ok || out.Status != pluginapi.AuthLoginStatusSuccess || out.Auth.FileName != "mcp-matrix-alice-example.org.json" || out.Auth.Label != "@alice:example.org" {
		t.Fatalf("poll = %s", res)
	}
	if _, err := os.Stat(filepath.Join(authDir, ".oauth-mcp-matrix-"+state+".oauth")); !os.IsNotExist(err) {
		t.Fatalf("callback file kept: %v", err)
	}

	// The login is bound to the linked account's device, which stays: no
	// logout of the previous session.
	hs.mu.Lock()
	login, logouts := hs.logins[0], hs.logouts
	hs.mu.Unlock()
	if login["type"] != "m.login.token" || login["device_id"] != "MATRIXMCP-OLD" || login["initial_device_display_name"] != deviceDisplayName || len(logouts) != 0 {
		t.Fatalf("login %v, logouts %v", login, logouts)
	}
	h.mu.Lock()
	saved := h.files["mcp-matrix-alice-example.org.json"]
	h.mu.Unlock()
	var account map[string]any
	_ = json.Unmarshal(saved, &account)
	if account["type"] != "mcp-matrix" || account["homeserver"] != "https://matrix.example.org" || account["user_id"] != "@alice:example.org" ||
		account["device_id"] != "MATRIXMCP-OLD" || account["access_token"] != "new-token" || account["linked_at"] == "" {
		t.Fatalf("saved = %s", saved)
	}

	status := waitSetup(t, state)
	if status["setup"] != "done" || status["user_id"] != "@alice:example.org" || !strings.Contains(status["message"].(string), "cross-signed") {
		t.Fatalf("status = %v", status)
	}
	calls, accounts, _ := e.snapshot()
	if strings.Join(calls, ",") != "warm,recover" || accounts[1].AccessToken != "new-token" || e.recovered[0] != "EsTx recovery" {
		t.Fatalf("engine: %v %+v %v", calls, accounts, e.recovered)
	}
	if _, res, ok := poll(t, state); ok {
		t.Fatalf("second poll of a finished sign-in = %s", res)
	}
}

func TestSignInOnNewDeviceLogsOutTheOldSession(t *testing.T) {
	authDir := t.TempDir()
	hs := &fakeLogin{}
	_, e := setup(t, "state_dir: "+t.TempDir()+"\nhomeserver: https://matrix.example.org\npublic_base_url: https://ai.example.com\ndevice_id: MATRIXMCP-NEW\n",
		map[string]string{"mcp-matrix-alice-example.org.json": aliceJSON}, hs)
	state := startSignIn(t, authDir)
	writeCallback(t, authDir, state, "login-token")
	if out, res, ok := poll(t, state); !ok || out.Status != pluginapi.AuthLoginStatusSuccess {
		t.Fatalf("poll = %s", res)
	}
	hs.mu.Lock()
	login, logouts := hs.logins[0], hs.logouts
	hs.mu.Unlock()
	if login["device_id"] != "MATRIXMCP-NEW" || len(logouts) != 1 || logouts[0] != "Bearer old-token" {
		t.Fatalf("login %v, logouts %v", login, logouts)
	}
	if status := waitSetup(t, state); status["setup"] != "done" || status["message"] != "" {
		t.Fatalf("status = %v", status)
	}
	if calls, _, _ := e.snapshot(); strings.Join(calls, ",") != "warm" {
		t.Fatalf("engine: %v", calls)
	}
}

func TestSignInFailures(t *testing.T) {
	authDir := t.TempDir()
	setup(t, "state_dir: "+t.TempDir()+"\npublic_base_url: https://ai.example.com\n", nil, &fakeLogin{})
	if res, ok := call(t, pluginabi.MethodAuthLoginStart, map[string]any{}); ok || !strings.Contains(string(res), "homeserver") {
		t.Fatalf("start without homeserver = %s", res)
	}
	if err := configure([]byte("state_dir: " + t.TempDir() + "\nhomeserver: https://matrix.example.org\npublic_base_url: https://ai.example.com\n")); err != nil {
		t.Fatal(err)
	}
	state := startSignIn(t, authDir)
	if !strings.HasPrefix(sessions[state].DeviceID, "MATRIXMCP-") || len(sessions[state].DeviceID) != 18 {
		t.Fatalf("new device id = %q", sessions[state].DeviceID)
	}
	writeCallback(t, authDir, state, "wrong-token")
	if _, res, ok := poll(t, state); ok || !strings.Contains(string(res), "M_FORBIDDEN") {
		t.Fatalf("poll with a bad token = %s", res)
	}
	if _, res, ok := poll(t, strings.Repeat("0", 32)); ok || !strings.Contains(string(res), "expired") {
		t.Fatalf("poll of an unknown state = %s", res)
	}
}

func TestAuthParseAndRefresh(t *testing.T) {
	setup(t, "state_dir: "+t.TempDir()+"\n", nil, &fakeLogin{})
	res, ok := call(t, pluginabi.MethodAuthParse, map[string]any{"RawJSON": []byte(aliceJSON), "FileName": "mcp-matrix-alice.json"})
	var parsed pluginapi.AuthParseResponse
	_ = json.Unmarshal(res, &parsed)
	if !ok || !parsed.Handled || parsed.Auth.Provider != "mcp-matrix" || parsed.Auth.Metadata["email"] != "@alice:example.org" {
		t.Fatalf("parse = %s", res)
	}
	res, _ = call(t, pluginabi.MethodAuthParse, map[string]any{"RawJSON": []byte(`{"type":"codex"}`)})
	if !strings.Contains(string(res), `"Handled":false`) {
		t.Fatalf("foreign credential = %s", res)
	}
	if res, ok := call(t, pluginabi.MethodAuthRefresh, map[string]any{"StorageJSON": []byte(aliceJSON), "AuthID": "a"}); !ok {
		t.Fatalf("refresh = %s", res)
	}
	revoked := strings.Replace(aliceJSON, "old-token", "revoked", 1)
	if res, ok := call(t, pluginabi.MethodAuthRefresh, map[string]any{"StorageJSON": []byte(revoked)}); ok || !strings.Contains(string(res), "M_UNKNOWN_TOKEN") {
		t.Fatalf("refresh of a revoked token = %s", res)
	}
}

func TestConnectPage(t *testing.T) {
	setup(t, "state_dir: "+t.TempDir()+"\nhomeserver: https://matrix.example.org\n", nil, nil)
	res, ok := call(t, pluginabi.MethodManagementRegister, map[string]any{"ResourceBasePath": "/v0/resource/plugins/cliproxyapi-matrix"})
	if !ok || !strings.Contains(string(res), `"Path":"/connect"`) || !strings.Contains(string(res), `"Path":"/connect/status"`) {
		t.Fatalf("register = %s", res)
	}
	res, _ = call(t, pluginabi.MethodManagementHandle, map[string]any{"Method": "GET", "Path": "/v0/resource/plugins/cliproxyapi-matrix/connect"})
	var page pluginapi.ManagementResponse
	_ = json.Unmarshal(res, &page)
	sum := sha256.Sum256([]byte(pageScript))
	if page.StatusCode != http.StatusOK || !strings.Contains(page.Headers.Get("Content-Security-Policy"), "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") ||
		!bytes.Contains(page.Body, []byte(`data-homeserver="https://matrix.example.org"`)) || !bytes.Contains(page.Body, []byte(pageScript)) {
		t.Fatalf("page = %d %v", page.StatusCode, page.Headers)
	}
	for _, req := range []map[string]any{
		{"Method": "POST", "Path": "/v0/resource/plugins/cliproxyapi-matrix/connect"},
		{"Method": "GET", "Path": "/v0/resource/plugins/cliproxyapi-matrix/other"},
		{"Method": "GET", "Path": "/v0/resource/plugins/cliproxyapi-matrix/connect/status", "Query": url.Values{"state": {strings.Repeat("a", 32)}}},
	} {
		res, _ := call(t, pluginabi.MethodManagementHandle, req)
		var resp pluginapi.ManagementResponse
		_ = json.Unmarshal(res, &resp)
		if resp.StatusCode < 400 {
			t.Errorf("%v answered %d", req, resp.StatusCode)
		}
	}
}
