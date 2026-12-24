package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// fakeHost keeps credentials the way host.auth.* would.
type fakeHost struct {
	mu    sync.Mutex
	files []framework.AuthFile
	json  map[string]json.RawMessage
	saved map[string]json.RawMessage
}

func installHost(t *testing.T, creds map[string]string) *fakeHost {
	t.Helper()
	f := &fakeHost{json: map[string]json.RawMessage{}, saved: map[string]json.RawMessage{}}
	for name, raw := range creds {
		var typ struct{ Type string }
		_ = json.Unmarshal([]byte(raw), &typ)
		f.files = append(f.files, framework.AuthFile{AuthIndex: name, Name: name, Type: typ.Type})
		f.json[name] = json.RawMessage(raw)
	}
	old := hostCall
	hostCall = func(method string, payload any) (json.RawMessage, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch method {
		case pluginabi.MethodHostAuthList:
			return json.Marshal(map[string]any{"files": f.files})
		case pluginabi.MethodHostAuthGet:
			return json.Marshal(map[string]any{"json": f.json[payload.(map[string]string)["auth_index"]]})
		case pluginabi.MethodHostAuthSave:
			p := payload.(map[string]any)
			f.saved[p["name"].(string)] = p["json"].(json.RawMessage)
			return json.RawMessage(`{}`), nil
		}
		return nil, errors.New("host refused " + method)
	}
	t.Cleanup(func() { hostCall = old })
	return f
}

// fakeGoogle is Google's token, userinfo and Calendar endpoints.
type fakeGoogle struct {
	mu           sync.Mutex
	forms        []url.Values
	noRefresh    bool
	calendarAuth []string
}

func installGoogle(t *testing.T) *fakeGoogle {
	t.Helper()
	g := &fakeGoogle{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			body, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(body))
			g.mu.Lock()
			g.forms = append(g.forms, form)
			g.mu.Unlock()
			switch form.Get("grant_type") {
			case "authorization_code":
				if form.Get("code") != "good-code" || form.Get("client_secret") != "secret" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
					return
				}
				refresh := `"refresh_token":"rt-1",`
				if g.noRefresh {
					refresh = ""
				}
				_, _ = io.WriteString(w, `{"access_token":"at-1",`+refresh+`"expires_in":3599,"scope":"openid https://www.googleapis.com/auth/gmail.modify"}`)
			case "refresh_token":
				if !strings.HasPrefix(form.Get("refresh_token"), "rt-") {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
					return
				}
				_, _ = io.WriteString(w, `{"access_token":"at-`+form.Get("refresh_token")+`","expires_in":3599}`)
			}
		case "/userinfo":
			if r.Header.Get("Authorization") != "Bearer at-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"email":"Ann.Lee@example.com"}`)
		case "/calendar/v3/users/me/calendarList":
			g.mu.Lock()
			g.calendarAuth = append(g.calendarAuth, r.Header.Get("Authorization"))
			g.mu.Unlock()
			_, _ = io.WriteString(w, `{"items":[{"id":"primary-id","summary":"Mine","primary":true}]}`)
		case "/tasks/v1/users/@me/lists":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"code":403,"message":"Request had insufficient authentication scopes.","status":"PERMISSION_DENIED","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	oldEndpoints, oldUserinfo, oldClient, oldSignIn := endpoints, googleUserinfoURL, httpClient, signInClient
	endpoints.Token = ts.URL + "/token"
	endpoints.Calendar = ts.URL + "/calendar/v3"
	endpoints.Tasks = ts.URL + "/tasks/v1"
	googleUserinfoURL = ts.URL + "/userinfo"
	httpClient, signInClient = ts.Client(), ts.Client()
	t.Cleanup(func() {
		endpoints, googleUserinfoURL, httpClient, signInClient = oldEndpoints, oldUserinfo, oldClient, oldSignIn
		_ = configure(nil)
	})
	return g
}

func setConfig(t *testing.T, yaml string) {
	t.Helper()
	if err := configure([]byte(yaml)); err != nil {
		t.Fatal(err)
	}
}

const goodConfig = "client_id: cid\nclient_secret: secret\npublic_base_url: https://ai.example.com/\n"

func dispatch(t *testing.T, method string, request any) (json.RawMessage, error) {
	t.Helper()
	raw, _ := json.Marshal(request)
	result, err := plugin.Dispatch(method, raw)
	if err != nil {
		return nil, err
	}
	out, _ := json.Marshal(result)
	return out, nil
}

func TestSignInLinksTheAccount(t *testing.T) {
	g := installGoogle(t)
	h := installHost(t, nil)
	setConfig(t, goodConfig)
	dir := t.TempDir()
	raw, err := dispatch(t, pluginabi.MethodAuthLoginStart, map[string]any{"Provider": providerKey, "Host": map[string]any{"AuthDir": dir}})
	if err != nil {
		t.Fatal(err)
	}
	var start pluginapi.AuthLoginStartResponse
	_ = json.Unmarshal(raw, &start)
	link, _ := url.Parse(start.URL)
	q := link.Query()
	if link.Host != "accounts.google.com" || q.Get("state") != start.State || q.Get("client_id") != "cid" ||
		q.Get("redirect_uri") != "https://ai.example.com/v0/resource/plugins/cliproxyapi-google/callback" ||
		q.Get("access_type") != "offline" || q.Get("prompt") != "consent" || q.Get("code_challenge_method") != "S256" {
		t.Fatalf("sign-in link = %s", start.URL)
	}
	if scopes := strings.Fields(q.Get("scope")); len(scopes) != 16 || scopes[0] != "openid" || !slices.Contains(scopes, "https://www.googleapis.com/auth/tasks") {
		t.Fatalf("scopes = %v", scopes)
	}

	raw, err = dispatch(t, pluginabi.MethodAuthLoginPoll, map[string]any{"State": start.State})
	if err != nil || !strings.Contains(string(raw), string(pluginapi.AuthLoginStatusPending)) {
		t.Fatalf("poll before callback = %s %v", raw, err)
	}
	callback := filepath.Join(dir, ".oauth-"+providerKey+"-"+start.State+".oauth")
	_ = os.WriteFile(callback, []byte(`{"code":"good-code","state":"`+start.State+`"}`), 0o600)
	raw, err = dispatch(t, pluginabi.MethodAuthLoginPoll, map[string]any{"State": start.State})
	if err != nil {
		t.Fatal(err)
	}
	var poll pluginapi.AuthLoginPollResponse
	_ = json.Unmarshal(raw, &poll)
	if poll.Status != pluginapi.AuthLoginStatusSuccess || poll.Auth.Label != "Ann.Lee@example.com" || poll.Auth.ID != "mcp-google-ann.lee-example.com.json" {
		t.Fatalf("poll = %s", raw)
	}
	if _, err := os.Stat(callback); !os.IsNotExist(err) {
		t.Fatal("callback file was not removed")
	}
	var saved map[string]any
	_ = json.Unmarshal(h.saved["mcp-google-ann.lee-example.com.json"], &saved)
	if saved["type"] != providerKey || saved["email"] != "Ann.Lee@example.com" || saved["refresh_token"] != "rt-1" ||
		saved["client_id"] != "cid" || saved["client_secret"] != "secret" || saved["linked_at"] == "" {
		t.Fatalf("saved = %v", saved)
	}
	if scopes, _ := saved["scopes"].([]any); len(scopes) != 2 {
		t.Fatalf("scopes = %v", saved["scopes"])
	}
	// The exchange proves the verifier behind the link's challenge.
	form := g.forms[0]
	sum := sha256.Sum256([]byte(form.Get("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != q.Get("code_challenge") || form.Get("redirect_uri") != q.Get("redirect_uri") {
		t.Fatalf("token request = %v", form)
	}
	if _, err := dispatch(t, pluginabi.MethodAuthLoginPoll, map[string]any{"State": start.State}); err == nil {
		t.Fatal("a finished sign-in must not poll again")
	}
}

func TestSignInFailures(t *testing.T) {
	g := installGoogle(t)
	installHost(t, nil)
	setConfig(t, "client_id: cid\nclient_secret: secret\n")
	if _, err := dispatch(t, pluginabi.MethodAuthLoginStart, map[string]any{}); err == nil || !strings.Contains(err.Error(), "public_base_url") {
		t.Fatalf("without public_base_url: %v", err)
	}
	setConfig(t, "public_base_url: https://ai.example.com\n")
	if _, err := dispatch(t, pluginabi.MethodAuthLoginStart, map[string]any{}); err == nil || !strings.Contains(err.Error(), "client_id") {
		t.Fatalf("without client: %v", err)
	}
	setConfig(t, goodConfig)
	for _, tc := range []struct {
		callback, want string
		noRefresh      bool
	}{
		{`{"error":"access_denied"}`, "Google refused the link: access_denied", false},
		{`{"code":"bad-code"}`, "Cannot exchange the Google code", false},
		{`{"code":"good-code"}`, "Google returned no refresh token", true},
	} {
		g.noRefresh = tc.noRefresh
		dir := t.TempDir()
		raw, _ := dispatch(t, pluginabi.MethodAuthLoginStart, map[string]any{"Host": map[string]any{"AuthDir": dir}})
		var start pluginapi.AuthLoginStartResponse
		_ = json.Unmarshal(raw, &start)
		var cb map[string]any
		_ = json.Unmarshal([]byte(tc.callback), &cb)
		cb["state"] = start.State
		data, _ := json.Marshal(cb)
		_ = os.WriteFile(filepath.Join(dir, ".oauth-"+providerKey+"-"+start.State+".oauth"), data, 0o600)
		if _, err := dispatch(t, pluginabi.MethodAuthLoginPoll, map[string]any{"State": start.State}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %v", tc.callback, err)
		}
	}
	if _, err := dispatch(t, pluginabi.MethodAuthLoginPoll, map[string]any{"State": "not-a-state"}); err == nil {
		t.Fatal("invalid state accepted")
	}
}

func TestParseAndRefresh(t *testing.T) {
	installGoogle(t)
	installHost(t, nil)
	setConfig(t, goodConfig)
	stored := `{"type":"mcp-google","email":"ann@example.com","refresh_token":"rt-1","scopes":["openid"],"linked_at":"2026-01-01T00:00:00Z"}`
	raw, err := dispatch(t, pluginabi.MethodAuthParse, map[string]any{"RawJSON": []byte(stored), "FileName": "mcp-google-ann-example.com.json"})
	if err != nil || !strings.Contains(string(raw), `"Handled":true`) {
		t.Fatalf("parse = %s %v", raw, err)
	}
	raw, _ = dispatch(t, pluginabi.MethodAuthParse, map[string]any{"RawJSON": []byte(`{"type":"github-actions"}`)})
	if !strings.Contains(string(raw), `"Handled":false`) {
		t.Fatalf("foreign parse = %s", raw)
	}
	// The credential has no client of its own, so the configured one is used.
	if _, err := dispatch(t, pluginabi.MethodAuthRefresh, map[string]any{"AuthID": "a", "StorageJSON": []byte(stored)}); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	revoked := strings.Replace(stored, "rt-1", "revoked", 1)
	_, err = dispatch(t, pluginabi.MethodAuthRefresh, map[string]any{"AuthID": "a", "StorageJSON": []byte(revoked)})
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("revoked refresh: %v", err)
	}
}

func callTool(t *testing.T, name string, args string) (string, bool) {
	t.Helper()
	raw, err := dispatch(t, mcpserver.MethodToolsCall, map[string]any{"server": "google", "name": name, "arguments": json.RawMessage(args)})
	if err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	_ = json.Unmarshal(raw, &resp)
	var text strings.Builder
	for _, c := range resp.Result.Content {
		text.WriteString(c.Text)
	}
	return text.String(), resp.Result.IsError
}

func TestToolCallsUseTheLinkedAccount(t *testing.T) {
	g := installGoogle(t)
	installHost(t, map[string]string{
		// zed sorts first by name, but ann was linked last and wins.
		"mcp-google-a-zed-example.com.json": `{"type":"mcp-google","email":"zed@example.com","refresh_token":"rt-zed","linked_at":"2026-01-01T00:00:00Z"}`,
		"mcp-google-b-ann-example.com.json": `{"type":"mcp-google","email":"ann@example.com","refresh_token":"rt-ann","client_id":"own","client_secret":"own-secret","linked_at":"2026-02-01T00:00:00Z"}`,
		"github-actions-x.json":             `{"type":"github-actions","login":"x","token":"t"}`,
	})
	setConfig(t, goodConfig)
	text, isErr := callTool(t, "list_calendars", `{}`)
	if isErr || text != "Successfully listed 1 calendars for ann@example.com:\n- \"Mine\" (Primary) (ID: primary-id)" {
		t.Fatalf("list_calendars = %v %q", isErr, text)
	}
	if g.calendarAuth[0] != "Bearer at-rt-ann" || g.forms[0].Get("client_id") != "own" {
		t.Fatalf("auth = %v, form = %v", g.calendarAuth, g.forms[0])
	}
	raw, err := dispatch(t, mcpserver.MethodToolsList, map[string]any{"server": "google"})
	if err != nil || strings.Count(string(raw), `"inputSchema"`) != 35 {
		t.Fatalf("tools/list: %v (%d tools)", err, strings.Count(string(raw), `"inputSchema"`))
	}
}

// An account linked before the plugin had Google Tasks keeps its other tools.
func TestAccountLinkedWithoutTasks(t *testing.T) {
	installGoogle(t)
	installHost(t, map[string]string{
		"mcp-google-ann.json": `{"type":"mcp-google","email":"ann@example.com","refresh_token":"rt-ann","scopes":["openid","https://www.googleapis.com/auth/calendar"],"linked_at":"2026-02-01T00:00:00Z"}`,
	})
	setConfig(t, goodConfig)
	if text, isErr := callTool(t, "list_calendars", `{}`); isErr {
		t.Fatalf("list_calendars = %q", text)
	}
	text, isErr := callTool(t, "list_task_lists", `{}`)
	if !isErr || !strings.Contains(text, "ann@example.com is linked without access to Google Tasks") || !strings.Contains(text, "link it again") {
		t.Fatalf("list_task_lists = %v %q", isErr, text)
	}
}

func TestToolCallWithoutAccount(t *testing.T) {
	installGoogle(t)
	installHost(t, nil)
	setConfig(t, goodConfig)
	text, isErr := callTool(t, "list_calendars", `{}`)
	if !isErr || !strings.Contains(text, "no Google account is linked") {
		t.Fatalf("got %v %q", isErr, text)
	}
}

func TestCallbackPageAndRegistration(t *testing.T) {
	raw, err := dispatch(t, pluginabi.MethodManagementRegister, map[string]any{"ResourceBasePath": "/v0/resource/plugins/cliproxyapi-google"})
	if err != nil || !strings.Contains(string(raw), `"Path":"/callback"`) {
		t.Fatalf("register = %s %v", raw, err)
	}
	raw, err = dispatch(t, pluginabi.MethodManagementHandle, map[string]any{"Method": "GET", "Path": "/v0/resource/plugins/cliproxyapi-google/callback"})
	if err != nil {
		t.Fatal(err)
	}
	var resp pluginapi.ManagementResponse
	_ = json.Unmarshal(raw, &resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	page := string(resp.Body)
	script := regexp.MustCompile(`(?s)<script>(.*)</script>`).FindStringSubmatch(page)[1]
	sum := sha256.Sum256([]byte(script))
	if !strings.Contains(resp.Headers.Get("Content-Security-Policy"), "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") {
		t.Fatalf("CSP does not allow the page's script: %s", resp.Headers.Get("Content-Security-Policy"))
	}
	if !strings.Contains(page, `data-provider="mcp-google"`) || !strings.Contains(page, "/v0/management/oauth-callback") {
		t.Fatal("page does not hand the code to the host callback")
	}
	raw, _ = dispatch(t, pluginabi.MethodManagementHandle, map[string]any{"Method": "GET", "Path": "/other"})
	_ = json.Unmarshal(raw, &resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("other path = %d", resp.StatusCode)
	}
}

func TestRegistrationDeclaresAuthManagementAndServer(t *testing.T) {
	if !plugin.Capabilities.AuthProvider || !plugin.Capabilities.ManagementAPI || len(plugin.Capabilities.MCPServers) != 1 ||
		plugin.Capabilities.MCPServers[0].Name != "google" || plugin.Identifier != providerKey {
		t.Fatalf("capabilities = %+v", plugin.Capabilities)
	}
	if _, err := parseConfig([]byte("public_base_url: ftp://x\n")); err == nil {
		t.Fatal("bad public_base_url accepted")
	}
}
