package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// fakeGitHub answers host.http.do as GitHub's /user would for the tokens in
// users, and records saved credentials.
type fakeGitHub struct {
	users  map[string]string
	saved  map[string][]byte
	tokens []string
}

func installFake(t *testing.T, users map[string]string) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{users: users, saved: map[string][]byte{}}
	old := hostCall
	hostCall = func(method string, payload any) (json.RawMessage, error) {
		p := payload.(map[string]any)
		switch method {
		case pluginabi.MethodHostHTTPDo:
			if p["url"] != githubAPI+"/user" || p["method"] != http.MethodGet {
				return nil, errors.New("unexpected request")
			}
			token := strings.TrimPrefix(p["headers"].(http.Header).Get("Authorization"), "Bearer ")
			f.tokens = append(f.tokens, token)
			login, ok := f.users[token]
			if !ok {
				return json.Marshal(pluginapi.HTTPResponse{StatusCode: 401, Body: []byte(`{"message":"Bad credentials"}`)})
			}
			return json.Marshal(pluginapi.HTTPResponse{StatusCode: 200,
				Headers: http.Header{"Github-Authentication-Token-Expiration": {"2027-12-11 09:30:00 UTC"}},
				Body:    []byte(`{"login":"` + login + `","id":42}`)})
		case pluginabi.MethodHostAuthSave:
			f.saved[p["name"].(string)] = p["json"].(json.RawMessage)
			return json.RawMessage(`{}`), nil
		}
		return nil, errors.New("host refused " + method)
	}
	t.Cleanup(func() { hostCall = old })
	return f
}

func call(t *testing.T, method string, request any) (json.RawMessage, error) {
	t.Helper()
	raw, _ := json.Marshal(request)
	result, err := plugin.Dispatch(method, raw)
	if err != nil {
		return nil, err
	}
	out, _ := json.Marshal(result)
	return out, nil
}

func start(t *testing.T, dir string) (state, link string) {
	t.Helper()
	raw, err := call(t, pluginabi.MethodAuthLoginStart, map[string]any{"Provider": providerKey, "Host": map[string]any{"AuthDir": dir}})
	if err != nil {
		t.Fatal(err)
	}
	var resp pluginapi.AuthLoginStartResponse
	_ = json.Unmarshal(raw, &resp)
	return resp.State, resp.URL
}

func writeCallback(t *testing.T, dir, state, code string) string {
	t.Helper()
	path := filepath.Join(dir, ".oauth-"+providerKey+"-"+state+".oauth")
	raw, _ := json.Marshal(map[string]string{"code": code, "state": state})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func poll(t *testing.T, state string) (pluginapi.AuthLoginPollResponse, error) {
	t.Helper()
	raw, err := call(t, pluginabi.MethodAuthLoginPoll, map[string]any{"State": state, "host_callback_id": "cb"})
	var resp pluginapi.AuthLoginPollResponse
	if err == nil {
		_ = json.Unmarshal(raw, &resp)
	}
	return resp, err
}

func TestSignInSavesTheTokenUnderItsAccount(t *testing.T) {
	dir := t.TempDir()
	fake := installFake(t, map[string]string{"github_pat_good": "Octo-Cat"})
	state, link := start(t, dir)
	if !validState(state) {
		t.Fatalf("state %q", state)
	}
	// The state travels in the fragment, never in a query a server logs.
	if link != "/v0/resource/plugins/"+pluginID+"/connect#state="+state {
		t.Fatalf("link %q", link)
	}
	if resp, err := poll(t, state); err != nil || resp.Status != pluginapi.AuthLoginStatusPending {
		t.Fatalf("before the token: %+v, %v", resp, err)
	}
	callback := writeCallback(t, dir, state, " github_pat_good ")
	resp, err := poll(t, state)
	if err != nil || resp.Status != pluginapi.AuthLoginStatusSuccess {
		t.Fatalf("poll: %+v, %v", resp, err)
	}
	if resp.Auth.ID != "github-actions-octo-cat.json" || resp.Auth.Label != "Octo-Cat" || resp.Auth.Provider != providerKey {
		t.Fatalf("auth %+v", resp.Auth)
	}
	var s storage
	_ = json.Unmarshal(fake.saved["github-actions-octo-cat.json"], &s)
	if s.Token != "github_pat_good" || s.Login != "Octo-Cat" || s.Email != "Octo-Cat" || s.UserID != 42 ||
		s.ExpiresAt != "2027-12-11T09:30:00Z" || s.Type != providerKey {
		t.Fatalf("saved %+v", s)
	}
	if _, err := os.Stat(callback); !os.IsNotExist(err) {
		t.Fatal("the callback file with the token was kept")
	}
	// A sign-in completes once.
	if _, err := poll(t, state); err == nil {
		t.Fatal("a finished sign-in polled again")
	}
}

func TestRefusedTokensFailTheSignIn(t *testing.T) {
	dir := t.TempDir()
	fake := installFake(t, map[string]string{})
	for _, code := range []string{"github_pat_bad", "two words", ""} {
		state, _ := start(t, dir)
		path := writeCallback(t, dir, state, code)
		if _, err := poll(t, state); err == nil {
			t.Fatalf("token %q was accepted", code)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("the callback file was kept")
		}
	}
	if len(fake.saved) != 0 || len(fake.tokens) != 1 {
		t.Fatalf("saved %v, asked GitHub with %v", fake.saved, fake.tokens)
	}
	if _, err := poll(t, "0123456789abcdef0123456789abcdef"); err == nil {
		t.Fatal("an unknown sign-in was pending")
	}
	if _, err := poll(t, "../../etc/passwd"); err == nil {
		t.Fatal("an invalid state was accepted")
	}
}

func TestExpiredSignIn(t *testing.T) {
	installFake(t, map[string]string{"github_pat_good": "octocat"})
	dir := t.TempDir()
	state, _ := start(t, dir)
	sessionsMu.Lock()
	s := sessions[state]
	s.Expires = time.Now().Add(-time.Second)
	sessions[state] = s
	sessionsMu.Unlock()
	writeCallback(t, dir, state, "github_pat_good")
	if _, err := poll(t, state); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired sign-in: %v", err)
	}
}

func TestParseAndRefresh(t *testing.T) {
	fake := installFake(t, map[string]string{"github_pat_good": "octocat", "github_pat_other": "someone"})
	good := encode(storage{Type: providerKey, Login: "octocat", Token: "github_pat_good"})
	raw, err := call(t, pluginabi.MethodAuthParse, map[string]any{"FileName": "github-actions-octocat.json", "RawJSON": good})
	var parsed pluginapi.AuthParseResponse
	_ = json.Unmarshal(raw, &parsed)
	if err != nil || !parsed.Handled || parsed.Auth.Label != "octocat" || parsed.Auth.ID != "github-actions-octocat.json" {
		t.Fatalf("parse: %+v, %v", parsed, err)
	}
	raw, _ = call(t, pluginabi.MethodAuthParse, map[string]any{"RawJSON": []byte(`{"type":"copilot","token":"x"}`)})
	_ = json.Unmarshal(raw, &parsed)
	if parsed.Handled {
		t.Fatal("parsed another provider's credential")
	}
	if _, err := call(t, pluginabi.MethodAuthParse, map[string]any{"RawJSON": []byte(`{"type":"github-actions"}`)}); err == nil {
		t.Fatal("parsed a credential without a token")
	}

	raw, err = call(t, pluginabi.MethodAuthRefresh, map[string]any{"AuthID": "github-actions-octocat.json", "StorageJSON": good})
	var refreshed pluginapi.AuthRefreshResponse
	_ = json.Unmarshal(raw, &refreshed)
	if err != nil || refreshed.Auth.Metadata["expires_at"] != "2027-12-11T09:30:00Z" || refreshed.NextRefreshAfter.Before(time.Now().Add(time.Hour)) {
		t.Fatalf("refresh: %+v, %v", refreshed, err)
	}
	for _, s := range []storage{
		{Type: providerKey, Login: "octocat", Token: "github_pat_revoked"},
		{Type: providerKey, Login: "octocat", Token: "github_pat_other"},
	} {
		if _, err := call(t, pluginabi.MethodAuthRefresh, map[string]any{"StorageJSON": encode(s)}); err == nil {
			t.Fatalf("refresh accepted %+v", s)
		}
	}
	if len(fake.saved) != 0 {
		t.Fatal("refresh saved a file itself")
	}
}

func TestConfigAndTokenLink(t *testing.T) {
	cfg, err := parseConfig([]byte("token_name: Runner\ntoken_expires_in: 30\ntoken_permissions: actions=write, metadata=read\npublic_base_url: https://ai.example.com/\n"))
	if err != nil {
		t.Fatal(err)
	}
	link, _ := url.Parse(tokenLink(cfg))
	q := link.Query()
	if link.Host != "github.com" || q.Get("name") != "Runner" || q.Get("expires_in") != "30" || q.Get("actions") != "write" ||
		q.Get("metadata") != "read" || q.Get("contents") != "" || cfg.PublicBaseURL != "https://ai.example.com" {
		t.Fatalf("link %s, config %+v", link, cfg)
	}
	q = mustParse(t, tokenLink(defaultConfig())).Query()
	for _, p := range defaultPermissions {
		name, level, _ := strings.Cut(p, "=")
		if q.Get(name) != level {
			t.Fatalf("default link lacks %s", p)
		}
	}
	for _, bad := range []string{"token_permissions: actions=admin", "token_permissions: Actions=write", "token_expires_in: 400",
		"public_base_url: ftp://x", "token_name: " + strings.Repeat("x", 41), "token_expires_in: soon"} {
		if _, err := parseConfig([]byte(bad)); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if cfg, err := parseConfig([]byte("token_expires_in: none")); err != nil || cfg.ExpiresIn != "none" {
		t.Fatalf("none: %+v, %v", cfg, err)
	}
	if err := configure([]byte("public_base_url: https://ai.example.com")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = configure(nil) })
	if _, link := start(t, t.TempDir()); !strings.HasPrefix(link, "https://ai.example.com/v0/resource/plugins/") {
		t.Fatalf("link %q", link)
	}
}

func mustParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestConnectPage(t *testing.T) {
	raw, err := call(t, pluginabi.MethodManagementRegister, map[string]any{"ResourceBasePath": "/v0/resource/plugins/" + pluginID})
	if err != nil || !strings.Contains(string(raw), `"Path":"/connect"`) || strings.Contains(string(raw), `"Menu":"`+"G") {
		t.Fatalf("register: %s, %v", raw, err)
	}
	raw, err = call(t, pluginabi.MethodManagementHandle, map[string]any{"Method": "GET", "Path": "/v0/resource/plugins/" + pluginID + "/connect"})
	var resp pluginapi.ManagementResponse
	_ = json.Unmarshal(raw, &resp)
	if err != nil || resp.StatusCode != 200 || !strings.HasPrefix(resp.Headers.Get("Content-Type"), "text/html") {
		t.Fatalf("page: %+v, %v", resp, err)
	}
	body := string(resp.Body)
	// The CSP admits exactly the inline script the page carries.
	script := regexp.MustCompile(`(?s)<script>(.*)</script>`).FindStringSubmatch(body)
	if script == nil {
		t.Fatal("no script")
	}
	sum := sha256.Sum256([]byte(script[1]))
	csp := resp.Headers.Get("Content-Security-Policy")
	if !strings.Contains(csp, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") || !strings.Contains(csp, "connect-src 'self'") {
		t.Fatalf("csp %q does not match the script", csp)
	}
	href := regexp.MustCompile(`href="([^"]*)"`).FindStringSubmatch(body)
	if href == nil || html.UnescapeString(href[1]) != tokenLink(currentConfig()) || !strings.Contains(body, `data-provider="github-actions"`) ||
		!strings.Contains(body, `fetch("/v0/management/oauth-callback"`) || strings.Contains(body, "{{") {
		t.Fatalf("page body:\n%s", body)
	}
	raw, _ = call(t, pluginabi.MethodManagementHandle, map[string]any{"Method": "POST", "Path": "/v0/resource/plugins/" + pluginID + "/connect"})
	_ = json.Unmarshal(raw, &resp)
	if resp.StatusCode != 404 {
		t.Fatalf("POST answered %d", resp.StatusCode)
	}
}

func TestRegistrationDeclaresAuthManagementAndQuota(t *testing.T) {
	raw, _ := json.Marshal(plugin.Registration())
	var reg struct {
		Capabilities map[string]any `json:"capabilities"`
	}
	_ = json.Unmarshal(raw, &reg)
	if reg.Capabilities["auth_provider"] != true || reg.Capabilities["management_api"] != true || reg.Capabilities["quota_provider"] != true ||
		reg.Capabilities["executor"] == true || reg.Capabilities["model_provider"] == true {
		t.Fatalf("capabilities %v", reg.Capabilities)
	}
	raw, err := call(t, pluginabi.MethodAuthIdentifier, nil)
	if err != nil || !strings.Contains(string(raw), providerKey) {
		t.Fatalf("identifier %s, %v", raw, err)
	}
}
