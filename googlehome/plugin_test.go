package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// fakeHost answers the host callbacks the plugin makes: it lists and serves
// the credentials in files and records what is saved.
type fakeHost struct {
	mu    sync.Mutex
	files map[string]json.RawMessage
	saved map[string]json.RawMessage
}

func newFakeHost(t *testing.T) *fakeHost {
	h := &fakeHost{files: map[string]json.RawMessage{}, saved: map[string]json.RawMessage{}}
	old := hostCall
	hostCall = h.call
	t.Cleanup(func() { hostCall = old })
	return h
}

func (h *fakeHost) add(name string, credential any) {
	raw, _ := json.Marshal(credential)
	h.mu.Lock()
	h.files[name] = raw
	h.mu.Unlock()
}

func (h *fakeHost) call(method string, payload any) (json.RawMessage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	req, _ := json.Marshal(payload)
	switch method {
	case pluginabi.MethodHostAuthList:
		var files []map[string]any
		for name, raw := range h.files {
			var typed struct{ Type string }
			_ = json.Unmarshal(raw, &typed)
			files = append(files, map[string]any{"auth_index": name, "name": name, "type": typed.Type})
		}
		return json.Marshal(map[string]any{"files": files})
	case pluginabi.MethodHostAuthGet:
		var r struct {
			AuthIndex string `json:"auth_index"`
		}
		_ = json.Unmarshal(req, &r)
		return json.Marshal(map[string]any{"json": h.files[r.AuthIndex]})
	case pluginabi.MethodHostAuthSave:
		var r struct {
			Name string          `json:"name"`
			JSON json.RawMessage `json:"json"`
		}
		_ = json.Unmarshal(req, &r)
		h.saved[r.Name] = r.JSON
		return json.RawMessage(`{}`), nil
	case pluginabi.MethodHostLog:
		return json.RawMessage(`{}`), nil
	}
	return nil, fmt.Errorf("unexpected host call %s", method)
}

// stubGoogle serves Google's auth endpoint at /auth and Foyer under /foyer/,
// and points the plugin at it.
type stubGoogle struct {
	mu   sync.Mutex
	seen []string
}

func (s *stubGoogle) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen...)
}

func newStubGoogle(t *testing.T) *stubGoogle {
	t.Helper()
	fixture := func(name string) []byte {
		raw, err := os.ReadFile(filepath.Join("ghome", "tests", "fixtures", name))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	graph, traits := fixture("mcp-home-graph.json"), fixture("get-traits.json")
	s := &stubGoogle{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, r.URL.Path+" "+string(body))
		s.mu.Unlock()
		switch {
		case r.URL.Path == "/auth" && strings.Contains(string(body), "Token=oauth2_4%2Fbad"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "Error=BadAuthentication\n")
		case r.URL.Path == "/auth" && strings.Contains(string(body), "service=ac2dm"):
			_, _ = io.WriteString(w, "Token=aas_et/dummy-exchanged-master\n")
		case r.URL.Path == "/auth":
			_, _ = fmt.Fprintf(w, "Auth=dummy-bearer\nExpiry=%d\n", time.Now().Add(time.Hour).Unix())
		case strings.HasSuffix(r.URL.Path, "/GetHomeGraph"):
			_, _ = w.Write(graph)
		case strings.HasSuffix(r.URL.Path, "/GetTraits"):
			_, _ = w.Write(traits)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := endpoints
	endpoints.AuthURL, endpoints.FoyerBase = srv.URL+"/auth", srv.URL+"/foyer/"
	t.Cleanup(func() { endpoints = old })
	return s
}

func call(t *testing.T, method string, request any) string {
	t.Helper()
	raw, _ := json.Marshal(request)
	out, failed := plugin.Call(method, raw)
	if failed {
		t.Fatalf("%s failed: %s", method, out)
	}
	return string(out)
}

func register(t *testing.T) string {
	t.Helper()
	return call(t, "plugin.register", map[string][]byte{"config_yaml": []byte("public_base_url: https://ai.example.com\n")})
}

// toolCall runs a tool through the host's MCP method and returns its result.
func toolCall(t *testing.T, name string, arguments any) map[string]any {
	t.Helper()
	out := call(t, mcpserver.MethodToolsCall, map[string]any{"server": serverName, "name": name, "arguments": arguments})
	var env struct {
		Result struct {
			Result map[string]any `json:"result"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatal(err)
	}
	return env.Result.Result
}

func resultText(result map[string]any) string {
	content, _ := result["content"].([]any)
	if len(content) == 0 {
		return ""
	}
	first, _ := content[0].(map[string]any)
	text, _ := first["text"].(string)
	return text
}

func TestParseConfig(t *testing.T) {
	cfg, err := parseConfig([]byte("public_base_url: https://ai.example.com/\n"))
	if err != nil || cfg.PublicBaseURL != "https://ai.example.com" {
		t.Fatalf("cfg = %+v, %v", cfg, err)
	}
	if _, err := parseConfig([]byte("public_base_url: ftp://x\n")); err == nil {
		t.Fatal("accepted a public_base_url that is not http(s)")
	}
}

func TestRegisterServesTheGoogleHomeTools(t *testing.T) {
	newFakeHost(t)
	reg := register(t)
	for _, want := range []string{`"mcp_servers":[{"name":"googlehome"`, `"auth_provider":true`, `"management_api":true`} {
		if !strings.Contains(reg, want) {
			t.Fatalf("registration lacks %s: %s", want, reg)
		}
	}
	out := call(t, mcpserver.MethodToolsList, map[string]string{"server": serverName})
	var env struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				InputSchema map[string]any `json:"inputSchema"`
				Annotations map[string]any `json:"annotations"`
				Meta        map[string]any `json:"_meta"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range env.Result.Tools {
		names = append(names, tool.Name)
		write := tool.Annotations["readOnlyHint"] == false
		if asks := tool.Meta["anthropic/requiresUserInteraction"] == true; asks != write {
			t.Fatalf("%s: write %v, asks the user %v", tool.Name, write, asks)
		}
		if tool.InputSchema["type"] != "object" {
			t.Fatalf("%s: input schema %v", tool.Name, tool.InputSchema)
		}
	}
	if strings.Join(names, ",") != "ghome_device_set,ghome_device_state,ghome_devices,ghome_room_lights" {
		t.Fatalf("tools = %v", names)
	}
}

func TestToolsWithoutAnAccountAskForALink(t *testing.T) {
	newFakeHost(t)
	register(t)
	result := toolCall(t, "ghome_devices", map[string]any{})
	if result["isError"] != true || !strings.HasPrefix(resultText(result), "auth:") || !strings.Contains(resultText(result), "dashboard") {
		t.Fatalf("result = %v", result)
	}
	// The library checks arguments before any account is needed.
	result = toolCall(t, "ghome_device_set", map[string]any{"device": "Office Lamp", "brightness": 500})
	if result["isError"] != true || !strings.HasPrefix(resultText(result), "usage:") {
		t.Fatalf("result = %v", result)
	}
}

func TestToolsActAsTheLastLinkedAccount(t *testing.T) {
	h := newFakeHost(t)
	stub := newStubGoogle(t)
	register(t)
	h.add("mcp-googlehome-old.json", account{Type: providerKey, Email: "old@example.com", MasterToken: "aas_et/dummy-old",
		AndroidID: "0000000000000001", LinkedAt: "2026-01-01T00:00:00Z"})
	h.add("mcp-googlehome-new.json", account{Type: providerKey, Email: "new@example.com", MasterToken: "aas_et/dummy-new",
		AndroidID: "0000000000000002", LinkedAt: "2026-06-01T00:00:00Z"})
	h.add("other.json", map[string]string{"type": "mcp-moodle", "token": "x"})

	result := toolCall(t, "ghome_devices", map[string]any{"name": "lamp"})
	if result["isError"] == true {
		t.Fatalf("result = %v", result)
	}
	items, _ := result["structuredContent"].(map[string]any)["items"].([]any)
	if len(items) == 0 {
		t.Fatalf("no devices: %v", result)
	}
	seen := stub.requests()
	if len(seen) < 2 || !strings.HasPrefix(seen[0], "/auth ") || !strings.Contains(seen[0], "Email=new%40example.com") ||
		!strings.Contains(seen[0], "androidId=0000000000000002") || !strings.HasSuffix(strings.Fields(seen[1])[0], "/GetHomeGraph") {
		t.Fatalf("requests = %v", seen)
	}
	for _, request := range seen {
		if strings.Contains(request, "dummy-old") {
			t.Fatalf("the older account was used: %v", seen)
		}
	}
}

// The library takes an empty endpoint literally, so an unset one must be left
// out for it to use Google's.
func TestLinkedAccountLeavesOutUnsetFields(t *testing.T) {
	h := newFakeHost(t)
	h.add("mcp-googlehome-a.json", account{Type: providerKey, Email: "a@example.com", MasterToken: "aas_et/dummy", AndroidID: "0000000000000001"})
	raw, err := linkedAccount()
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"email": "a@example.com", "master_token": "aas_et/dummy", "android_id": "0000000000000001"}
	if !maps.Equal(got, want) {
		t.Fatalf("account = %v, want %v", got, want)
	}
}

func startSignIn(t *testing.T, authDir string) string {
	t.Helper()
	out := call(t, pluginabi.MethodAuthLoginStart, map[string]any{"Host": pluginapi.HostConfigSummary{AuthDir: authDir}})
	var env struct {
		Result pluginapi.AuthLoginStartResponse `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(env.Result.URL, "https://ai.example.com/v0/resource/plugins/"+pluginID+"/connect#state=") ||
		!strings.HasSuffix(env.Result.URL, env.Result.State) {
		t.Fatalf("start = %+v", env.Result)
	}
	return env.Result.State
}

// answer writes the callback file the host writes for the page's code.
func answer(t *testing.T, authDir, state string, code any) {
	t.Helper()
	raw, _ := json.Marshal(code)
	file, _ := json.Marshal(map[string]string{"code": string(raw), "state": state})
	if err := os.WriteFile(filepath.Join(authDir, ".oauth-"+providerKey+"-"+state+".oauth"), file, 0o600); err != nil {
		t.Fatal(err)
	}
}

func poll(state string) (string, bool) {
	raw, _ := json.Marshal(map[string]string{"State": state})
	out, failed := plugin.Call(pluginabi.MethodAuthLoginPoll, raw)
	return string(out), failed
}

func TestSignInExchangesAnOAuthTokenAndSavesTheAccount(t *testing.T) {
	h := newFakeHost(t)
	stub := newStubGoogle(t)
	register(t)
	authDir := t.TempDir()
	state := startSignIn(t, authDir)
	if out, failed := poll(state); failed || !strings.Contains(out, `"Status":"pending"`) {
		t.Fatalf("poll before the code = %s", out)
	}
	answer(t, authDir, state, signInCode{Email: " User@Example.com ", Token: "oauth2_4/dummy"})
	out, failed := poll(state)
	if failed || !strings.Contains(out, `"Status":"success"`) {
		t.Fatalf("poll = %s", out)
	}
	if _, err := os.Stat(filepath.Join(authDir, ".oauth-"+providerKey+"-"+state+".oauth")); !os.IsNotExist(err) {
		t.Fatal("the callback file with the token was kept")
	}
	saved := h.saved["mcp-googlehome-user-example.com.json"]
	var a account
	if err := json.Unmarshal(saved, &a); err != nil {
		t.Fatalf("saved = %v", h.saved)
	}
	if a.Type != providerKey || a.Email != "User@Example.com" || a.MasterToken != "aas_et/dummy-exchanged-master" ||
		len(a.AndroidID) != 16 || a.LinkedAt == "" {
		t.Fatalf("account = %+v", a)
	}
	seen := stub.requests()
	if len(seen) != 3 || !strings.Contains(seen[0], "service=ac2dm") || !strings.Contains(seen[1], "androidId="+a.AndroidID) {
		t.Fatalf("requests = %v", seen)
	}
	// The sign-in is used up.
	if _, failed := poll(state); !failed {
		t.Fatal("a finished sign-in polled again")
	}
}

func TestSignInTakesAMasterTokenWithItsAndroidID(t *testing.T) {
	h := newFakeHost(t)
	newStubGoogle(t)
	register(t)
	authDir := t.TempDir()
	state := startSignIn(t, authDir)
	answer(t, authDir, state, signInCode{Email: "user@example.com", Token: "aas_et/dummy-moved", AndroidID: "0123456789abcdef"})
	if out, failed := poll(state); failed {
		t.Fatalf("poll = %s", out)
	}
	var a account
	_ = json.Unmarshal(h.saved["mcp-googlehome-user-example.com.json"], &a)
	if a.MasterToken != "aas_et/dummy-moved" || a.AndroidID != "0123456789abcdef" {
		t.Fatalf("account = %+v", a)
	}
}

func TestSignInFailuresSaveNothing(t *testing.T) {
	h := newFakeHost(t)
	newStubGoogle(t)
	register(t)
	authDir := t.TempDir()
	for _, tc := range []struct {
		code any
		want string
	}{
		{signInCode{Email: "user@example.com", Token: "oauth2_4/bad"}, "BadAuthentication"},
		{signInCode{Email: "user@example.com", Token: "aas_et/dummy"}, "android_id"},
		{signInCode{Email: "user@example.com", Token: "nonsense"}, "expected an oauth_token"},
		{"not an object", "no usable"},
	} {
		state := startSignIn(t, authDir)
		answer(t, authDir, state, tc.code)
		out, failed := poll(state)
		if !failed || !strings.Contains(out, tc.want) {
			t.Fatalf("code %v: poll = %s", tc.code, out)
		}
		if strings.Contains(out, "dummy") {
			t.Fatalf("the error repeats the token: %s", out)
		}
	}
	if len(h.saved) != 0 {
		t.Fatalf("saved = %v", h.saved)
	}
	if _, failed := poll("not-a-state"); !failed {
		t.Fatal("accepted an invalid state")
	}
}

func TestCredentialsParseAndRefresh(t *testing.T) {
	newFakeHost(t)
	newStubGoogle(t)
	register(t)
	stored := account{Type: providerKey, Email: "user@example.com", MasterToken: "aas_et/dummy-refresh", AndroidID: "0123456789abcdef"}
	raw, _ := json.Marshal(stored)
	out := call(t, pluginabi.MethodAuthParse, map[string]any{"RawJSON": raw, "FileName": "mcp-googlehome-user-example.com.json"})
	if !strings.Contains(out, `"Handled":true`) || !strings.Contains(out, `"Label":"user@example.com"`) {
		t.Fatalf("parse = %s", out)
	}
	out = call(t, pluginabi.MethodAuthParse, map[string]any{"RawJSON": []byte(`{"type":"github-actions"}`)})
	if !strings.Contains(out, `"Handled":false`) {
		t.Fatalf("parse of another type = %s", out)
	}
	out = call(t, pluginabi.MethodAuthRefresh, map[string]any{"StorageJSON": raw, "AuthID": "mcp-googlehome-user-example.com.json"})
	if !strings.Contains(out, `"NextRefreshAfter"`) {
		t.Fatalf("refresh = %s", out)
	}
	bad, _ := json.Marshal(account{Type: providerKey, Email: "user@example.com", MasterToken: "aas_et/x"})
	if out, failed := plugin.Call(pluginabi.MethodAuthRefresh, encode(map[string]any{"StorageJSON": bad})); !failed {
		t.Fatalf("refresh without android_id = %s", out)
	}
}

func TestTheSignInPageIsServedWithItsScriptOnly(t *testing.T) {
	newFakeHost(t)
	register(t)
	call(t, pluginabi.MethodManagementRegister, map[string]string{"ResourceBasePath": "/v0/resource/plugins/" + pluginID})
	out := call(t, pluginabi.MethodManagementHandle, map[string]string{"Method": "GET", "Path": "/v0/resource/plugins/" + pluginID + "/connect"})
	var env struct {
		Result pluginapi.ManagementResponse `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatal(err)
	}
	body := string(env.Result.Body)
	if env.Result.StatusCode != http.StatusOK || !strings.Contains(body, "accounts.google.com/EmbeddedSetup") ||
		!strings.Contains(body, `data-provider="mcp-googlehome"`) {
		t.Fatalf("page = %d %s", env.Result.StatusCode, body)
	}
	if csp := env.Result.Headers.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'sha256-") {
		t.Fatalf("CSP = %q", csp)
	}
	out = call(t, pluginabi.MethodManagementHandle, map[string]string{"Method": "GET", "Path": "/elsewhere"})
	if !strings.Contains(out, `"StatusCode":404`) {
		t.Fatalf("other path = %s", out)
	}
}
