package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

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

// signIn runs a whole sign-in with the code a page would send.
func signIn(t *testing.T, code any) (pluginapi.AuthLoginPollResponse, error) {
	t.Helper()
	dir := t.TempDir()
	raw, err := dispatch(t, pluginabi.MethodAuthLoginStart, map[string]any{"Host": map[string]any{"AuthDir": dir}})
	if err != nil {
		t.Fatal(err)
	}
	var start pluginapi.AuthLoginStartResponse
	_ = json.Unmarshal(raw, &start)
	if !validState(start.State) || !strings.HasSuffix(start.URL, "/v0/resource/plugins/"+pluginID+"/connect#state="+start.State) {
		t.Fatalf("start = %+v", start)
	}
	poll := func() (resp pluginapi.AuthLoginPollResponse, err error) {
		raw, err := dispatch(t, pluginabi.MethodAuthLoginPoll, map[string]any{"State": start.State})
		if err == nil {
			_ = json.Unmarshal(raw, &resp)
		}
		return resp, err
	}
	if resp, err := poll(); err != nil || resp.Status != pluginapi.AuthLoginStatusPending {
		t.Fatalf("before the code: %+v, %v", resp, err)
	}
	inner, _ := json.Marshal(code)
	file := filepath.Join(dir, ".oauth-"+providerKey+"-"+start.State+".oauth")
	callback, _ := json.Marshal(map[string]string{"code": string(inner), "state": start.State})
	if err := os.WriteFile(file, callback, 0o600); err != nil {
		t.Fatal(err)
	}
	resp, err := poll()
	if _, errStat := os.Stat(file); !os.IsNotExist(errStat) {
		t.Fatal("callback file with the token kept")
	}
	if _, errAgain := poll(); errAgain == nil {
		t.Fatal("sign-in used twice")
	}
	return resp, err
}

func TestSignInAddsAccounts(t *testing.T) {
	one, two := newSentry(t, nil), newSentry(t, nil)
	trust(t, one)
	host := installHost(t)
	// A link copied from Sentry is as good as the address.
	resp, err := signIn(t, linkRequest{Site: one.URL + "/organizations/acme/issues/?x=1", Token: " t1 ", Name: "Work"})
	if err != nil || resp.Status != pluginapi.AuthLoginStatusSuccess || resp.Auth.Label != "Work: dev@example.com ("+one.host()+")" {
		t.Fatalf("%+v, %v", resp, err)
	}
	if _, err := signIn(t, linkRequest{Site: two.host(), Token: "t2"}); err != nil {
		t.Fatal(err)
	}
	accounts, err := linkedAccounts()
	if err != nil || len(accounts) != 2 {
		t.Fatalf("accounts = %+v, %v", accounts, err)
	}
	// Another user of the same server is another account; the same user
	// replaces theirs.
	one.answers["GET /api/0/"] = strings.NewReplacer(`"id":"7"`, `"id":"8"`, "dev@", "ops@").Replace(indexAnswer)
	for _, token := range []string{"t3", "t4"} {
		if _, err := signIn(t, linkRequest{Site: one.URL, Token: token}); err != nil {
			t.Fatal(err)
		}
	}
	if accounts, _ = linkedAccounts(); len(accounts) != 3 {
		t.Fatalf("accounts = %+v", accounts)
	}
	saved, _ := readStorage(host.creds[fileName(account{URL: one.URL, UserID: "8"})])
	if saved.Token != "t4" || saved.URL != one.URL || saved.User != "ops@example.com" || saved.LinkedAt == "" {
		t.Fatalf("saved = %+v", saved)
	}
}

func TestSignInFailures(t *testing.T) {
	s := newSentry(t, nil)
	trust(t, s)
	host := installHost(t)
	refuse := func(want string, code any) {
		t.Helper()
		if _, err := signIn(t, code); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		} else if strings.Contains(err.Error(), "bad-token") {
			t.Errorf("token in the error: %v", err)
		}
	}
	refuse("rejected the token: Invalid token", linkRequest{Site: s.URL, Token: "bad-token"})
	refuse("must be a URL", linkRequest{Site: "ftp://s.example", Token: "t"})
	refuse("missing or malformed", linkRequest{Site: s.URL})
	refuse("missing or malformed", linkRequest{Site: s.URL, Token: "a\nb"})
	refuse("no usable Sentry sign-in", "text")
	s.answers["GET /api/0/"] = `{"version":"0","auth":{"scopes":["org:ci"]},"user":null}`
	refuse("organization token", linkRequest{Site: s.URL, Token: "t"})
	s.answers["GET /api/0/"] = `{"version":"0","auth":{"scopes":["org:read","event:admin"]},"user":{"id":"7"}}`
	refuse("lacks the permissions project:read", linkRequest{Site: s.URL, Token: "t"})
	s.answers["GET /api/0/"] = `<html>`
	refuse("not JSON", linkRequest{Site: s.URL, Token: "t"})
	if len(host.creds) != 1 {
		t.Fatalf("saved %v", host.creds)
	}
}

func TestTokenStaysOnItsHost(t *testing.T) {
	other := newSentry(t, nil)
	redirect := httptest.NewTLSServer(http.RedirectHandler(other.URL+"/api/0/", http.StatusFound))
	defer redirect.Close()
	trust(t, other)
	installHost(t)
	if _, err := signIn(t, linkRequest{Site: redirect.URL, Token: "t"}); err == nil || !strings.Contains(err.Error(), "refused a redirect") {
		t.Fatal(err)
	}
	if len(other.requests) != 0 {
		t.Fatalf("followed: %v", other.requests)
	}
}

func TestNormalizeSite(t *testing.T) {
	for raw, want := range map[string]string{
		"sentry.example.com":              "https://sentry.example.com",
		" https://Sentry.example.com/x?y": "https://sentry.example.com",
		"http://localhost:9000/":          "http://localhost:9000",
		"http://acme.sentry.io":           saasURL,
		"https://de.sentry.io/":           saasURL,
		"https://sentry.io.example.com":   "https://sentry.io.example.com",
	} {
		if got, err := normalizeSite(raw); err != nil || got != want {
			t.Errorf("%q = %q, %v", raw, got, err)
		}
	}
	for _, bad := range []string{"", "https://", "ftp://x", "https://u:p@s.example"} {
		if got, err := normalizeSite(bad); err == nil {
			t.Errorf("accepted %q as %q", bad, got)
		}
	}
}

func TestParseAndRefresh(t *testing.T) {
	s := newSentry(t, nil)
	trust(t, s)
	stored := encode(account{Type: providerKey, URL: s.URL, Token: "good", Name: "Work", User: "old", UserID: "7", LinkedAt: "2026-01-01T00:00:00Z"})
	raw, err := dispatch(t, pluginabi.MethodAuthParse, map[string]any{"RawJSON": stored, "FileName": "x.json"})
	if err != nil || !strings.Contains(string(raw), `"Handled":true`) {
		t.Fatalf("parse = %s, %v", raw, err)
	}
	if raw, _ = dispatch(t, pluginabi.MethodAuthParse, map[string]any{"RawJSON": []byte(`{"type":"mcp-moodle"}`)}); !strings.Contains(string(raw), `"Handled":false`) {
		t.Fatalf("foreign parse = %s", raw)
	}
	raw, err = dispatch(t, pluginabi.MethodAuthRefresh, map[string]any{"StorageJSON": stored, "AuthID": "x.json"})
	var refreshed pluginapi.AuthRefreshResponse
	if err != nil || json.Unmarshal(raw, &refreshed) != nil {
		t.Fatalf("refresh = %s, %v", raw, err)
	}
	if a, _ := readStorage(refreshed.Auth.StorageJSON); a.User != "dev@example.com" || a.Name != "Work" || a.Token != "good" || a.LinkedAt == "" {
		t.Fatalf("refreshed = %+v", a)
	}
	revoked := encode(account{Type: providerKey, URL: s.URL, Token: "bad"})
	if _, err := dispatch(t, pluginabi.MethodAuthRefresh, map[string]any{"StorageJSON": revoked}); err == nil || !strings.Contains(err.Error(), "rejected the token") {
		t.Fatalf("revoked refresh: %v", err)
	}
}

func TestRegisterAndPage(t *testing.T) {
	yaml := []byte("public_base_url: https://ai.example.com/\nsite_url: sentry.example.com\n")
	request, _ := json.Marshal(map[string][]byte{"config_yaml": yaml})
	raw, failed := plugin.Call("plugin.register", request)
	if failed {
		t.Fatalf("register = %s", raw)
	}
	t.Cleanup(func() { _ = configure(nil) })
	wantAll(t, string(raw), `"mcp_servers":[{"name":"sentry"`, `"auth_provider":true`, `"management_api":true`)

	installHost(t)
	raw, failed = plugin.Call(mcpserver.MethodToolsCall, []byte(`{"server":"sentry","name":"list_accounts","arguments":{}}`))
	if failed {
		t.Fatalf("call = %s", raw)
	}
	wantAll(t, string(raw), `"isError":true`, "no Sentry account is linked")

	start, _ := dispatch(t, pluginabi.MethodAuthLoginStart, map[string]any{"Host": map[string]any{"AuthDir": t.TempDir()}})
	wantAll(t, string(start), "https://ai.example.com/v0/resource/plugins/"+pluginID+"/connect#state=")

	get, err := dispatch(t, pluginabi.MethodManagementHandle, map[string]any{"Method": http.MethodGet, "Path": "/v0/resource/plugins/" + pluginID + "/connect"})
	if err != nil {
		t.Fatal(err)
	}
	var page pluginapi.ManagementResponse
	_ = json.Unmarshal(get, &page)
	sum := sha256.Sum256([]byte(pageScript))
	wantAll(t, page.Headers.Get("Content-Security-Policy"), "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'")
	wantAll(t, string(page.Body), `value="https://sentry.example.com"`, `data-provider="mcp-sentry"`, "<script>"+pageScript+"</script>")

	for _, bad := range []string{"public_base_url: ftp://x", "site_url: ftp://x", "site_url: ["} {
		if _, err := parseConfig([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestNextCursor(t *testing.T) {
	link := `<https://s/?a=1,2&cursor=0:0:1>; rel="previous"; results="false"; cursor="0:0:1", <https://s/?cursor=0:100:0>; rel="next"; results="%"; cursor="0:100:0"`
	if got := nextCursor(strings.Replace(link, "%", "true", 1)); got != "0:100:0" {
		t.Error(got)
	}
	if got := nextCursor(strings.Replace(link, "%", "false", 1)); got != "" {
		t.Error(got)
	}
}

func TestErrorTexts(t *testing.T) {
	for body, want := range map[string]string{
		`{"detail":"No"}`:                         "No",
		`{"detail":{"code":"x","message":"Msg"}}`: "Msg",
		`{"platform":["Invalid platform"]}`:       `{"platform":["Invalid platform"]}`,
		`<html>oops</html>`:                       "",
	} {
		if got := errorDetail([]byte(body)); got != want {
			t.Errorf("%s = %q", body, got)
		}
	}
}
