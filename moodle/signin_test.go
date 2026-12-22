package main

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// newSignInMoodle is an https Moodle site for the sign-in. Tokens "good",
// "pwtoken" and "ssotoken" belong to user 42.
func newSignInMoodle(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case "/lib/ajax/service-nologin.php":
			writeJSON(w, 200, []any{map[string]any{"error": false, "data": map[string]any{"typeoflogin": 2,
				"launchurl": srv.URL + "/admin/tool/mobile/launch.php", "httpswwwroot": srv.URL, "sitename": "Uni"}}})
		case "/login/token.php":
			_ = r.ParseForm()
			if r.PostForm.Get("username") == "stud" && r.PostForm.Get("password") == "pw" && r.PostForm.Get("service") == "moodle_mobile_app" {
				writeJSON(w, 200, map[string]any{"token": "pwtoken"})
				return
			}
			writeJSON(w, 200, map[string]any{"error": "Invalid login, please try again", "errorcode": "invalidlogin"})
		case "/webservice/rest/server.php":
			_ = r.ParseForm()
			switch r.PostForm.Get("wstoken") {
			case "good", "pwtoken", "ssotoken":
				writeJSON(w, 200, map[string]any{"userid": 42, "fullname": "Stu Dent", "sitename": "Uni"})
			default:
				writeJSON(w, 200, map[string]any{"exception": "moodle_exception", "errorcode": "invalidtoken", "message": "Invalid token"})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := httpClient
	httpClient = sameSiteClient(srv.Client())
	t.Cleanup(func() { httpClient = old })
	return srv
}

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

// startSignIn starts a sign-in and returns its state, passport and link.
func startSignIn(t *testing.T, dir string) (state, passport, link string) {
	t.Helper()
	raw, err := dispatch(t, pluginabi.MethodAuthLoginStart, map[string]any{"Host": map[string]any{"AuthDir": dir}})
	if err != nil {
		t.Fatal(err)
	}
	var resp pluginapi.AuthLoginStartResponse
	_ = json.Unmarshal(raw, &resp)
	_, fragment, _ := strings.Cut(resp.URL, "#")
	values, _ := url.ParseQuery(fragment)
	if values.Get("state") != resp.State {
		t.Fatalf("link %q, state %q", resp.URL, resp.State)
	}
	return resp.State, values.Get("passport"), resp.URL
}

func sendCode(t *testing.T, dir, state string, code any) {
	t.Helper()
	inner, _ := json.Marshal(code)
	raw, _ := json.Marshal(map[string]string{"code": string(inner), "state": state})
	if err := os.WriteFile(filepath.Join(dir, ".oauth-"+providerKey+"-"+state+".oauth"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func poll(t *testing.T, state string) (pluginapi.AuthLoginPollResponse, error) {
	t.Helper()
	raw, err := dispatch(t, pluginabi.MethodAuthLoginPoll, map[string]any{"State": state})
	var resp pluginapi.AuthLoginPollResponse
	if err == nil {
		_ = json.Unmarshal(raw, &resp)
	}
	return resp, err
}

func ssoLink(wwwroot, passport, token string) string {
	sum := md5.Sum([]byte(wwwroot + passport))
	return "moodlemobile://token=" + base64.StdEncoding.EncodeToString([]byte(hex.EncodeToString(sum[:])+":::"+token+":::private"))
}

func TestSignInWithSingleSignOn(t *testing.T) {
	srv := newSignInMoodle(t)
	host := installHost(t, nil)
	dir := t.TempDir()
	state, passport, link := startSignIn(t, dir)
	if !validState(state) || len(passport) != 32 || !strings.HasPrefix(link, "/v0/resource/plugins/"+pluginID+"/connect#") {
		t.Fatalf("state %q passport %q link %q", state, passport, link)
	}
	if resp, err := poll(t, state); err != nil || resp.Status != pluginapi.AuthLoginStatusPending {
		t.Fatalf("before the code: %+v, %v", resp, err)
	}
	sendCode(t, dir, state, map[string]string{"site": srv.URL + "/", "callback_url": ssoLink(srv.URL, passport, "ssotoken")})
	resp, err := poll(t, state)
	if err != nil || resp.Status != pluginapi.AuthLoginStatusSuccess {
		t.Fatalf("poll: %+v, %v", resp, err)
	}
	name := fileName(srv.URL, 42)
	if resp.Auth.ID != name || resp.Auth.Label != "Stu Dent ("+strings.TrimPrefix(srv.URL, "https://")+")" {
		t.Fatalf("auth = %+v", resp.Auth)
	}
	var saved map[string]any
	if err := json.Unmarshal(host.creds[name], &saved); err != nil {
		t.Fatalf("saved %v: %s", host.creds, err)
	}
	if len(saved) != 5 || saved["type"] != providerKey || saved["url"] != srv.URL || saved["token"] != "ssotoken" ||
		saved["full_name"] != "Stu Dent" || saved["linked_at"] == "" {
		t.Fatalf("credential = %v", saved)
	}
	// The callback file is gone and the state is used up.
	if _, err := os.Stat(filepath.Join(dir, ".oauth-"+providerKey+"-"+state+".oauth")); !os.IsNotExist(err) {
		t.Fatal("callback file kept")
	}
	if _, err := poll(t, state); err == nil {
		t.Fatal("state reused")
	}
	// The linked account serves the tools.
	if acc, err := linkedAccount(); err != nil || acc.Token != "ssotoken" {
		t.Fatalf("linked = %+v, %v", acc, err)
	}
}

func TestSignInWithPasswordOrToken(t *testing.T) {
	srv := newSignInMoodle(t)
	host := installHost(t, nil)
	dir := t.TempDir()
	host2 := strings.TrimPrefix(srv.URL, "https://")
	for code, token := range map[string]string{
		`{"site":"` + host2 + `","username":"stud","password":"pw"}`: "pwtoken",
		`{"site":"` + srv.URL + `","token":" good "}`:                "good",
	} {
		state, _, _ := startSignIn(t, dir)
		sendCode(t, dir, state, json.RawMessage(code))
		if resp, err := poll(t, state); err != nil || resp.Status != pluginapi.AuthLoginStatusSuccess {
			t.Fatalf("%s: %+v, %v", code, resp, err)
		}
		saved, _ := readStorage(host.creds[fileName(srv.URL, 42)])
		if saved.Token != token || saved.URL != srv.URL {
			t.Fatalf("%s: saved %+v", code, saved)
		}
		if strings.Contains(string(host.creds[fileName(srv.URL, 42)]), "pw\"") {
			t.Fatal("password stored")
		}
	}
}

func TestSignInFailures(t *testing.T) {
	srv := newSignInMoodle(t)
	host := installHost(t, nil)
	dir := t.TempDir()
	for want, code := range map[string]func(passport string) any{
		"does not belong to this sign-in": func(string) any {
			return map[string]string{"site": srv.URL, "callback_url": ssoLink(srv.URL, "otherpassport", "ssotoken")}
		},
		"Moodle refused the sign-in: Invalid login": func(string) any {
			return map[string]string{"site": srv.URL, "username": "stud", "password": "wrong"}
		},
		"Moodle rejected the token: Invalid token": func(string) any { return map[string]string{"site": srv.URL, "token": "bad"} },
		"must be an https URL":                     func(string) any { return map[string]string{"site": "http://moodle.example", "token": "good"} },
		"send the sign-in link":                    func(string) any { return map[string]string{"site": srv.URL} },
		"no usable Moodle sign-in":                 func(string) any { return "not an object" },
	} {
		state, passport, _ := startSignIn(t, dir)
		sendCode(t, dir, state, code(passport))
		if _, err := poll(t, state); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	if len(host.creds) != 0 {
		t.Fatalf("saved %v", host.creds)
	}
	if _, err := poll(t, strings.Repeat("a", 32)); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("unknown state: %v", err)
	}
	if _, err := poll(t, "../x"); err == nil {
		t.Fatal("invalid state accepted")
	}
}

func TestTokenFromCallback(t *testing.T) {
	link := ssoLink("https://m.example", "pp", "tok")
	encoded := strings.TrimPrefix(link, "moodlemobile://token=")
	// Plain, with a trailing slash, percent-encoded, and unpadded; signed
	// with or without the wwwroot's trailing slash.
	for _, variant := range []string{link, link + "/", "moodlemobile://token=" + url.QueryEscape(encoded), strings.TrimRight(link, "=")} {
		if token, err := tokenFromCallback(variant, "https://m.example/", "pp"); err != nil || token != "tok" {
			t.Errorf("%q: %q, %v", variant, token, err)
		}
	}
	for _, bad := range []string{"moodlemobile://nothing", "moodlemobile://token=!!!", "moodlemobile://token=" + base64.StdEncoding.EncodeToString([]byte("only"))} {
		if _, err := tokenFromCallback(bad, "https://m.example", "pp"); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestConnectPage(t *testing.T) {
	if err := configure([]byte("site_url: moodle.example.edu")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = configure(nil) })
	raw, err := dispatch(t, pluginabi.MethodManagementHandle, map[string]any{"Method": http.MethodGet, "Path": "/v0/resource/plugins/" + pluginID + "/connect"})
	if err != nil {
		t.Fatal(err)
	}
	var resp pluginapi.ManagementResponse
	_ = json.Unmarshal(raw, &resp)
	body := string(resp.Body)
	sum := sha256.Sum256([]byte(pageScript))
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Headers.Get("Content-Security-Policy"), "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") ||
		!strings.Contains(body, `value="https://moodle.example.edu"`) || !strings.Contains(body, `data-provider="mcp-moodle"`) ||
		!strings.Contains(body, "<script>"+pageScript+"</script>") {
		t.Fatalf("page %d %v\n%s", resp.StatusCode, resp.Headers, body)
	}
	raw, _ = dispatch(t, pluginabi.MethodManagementHandle, map[string]any{"Method": http.MethodPost, "Path": "/connect"})
	_ = json.Unmarshal(raw, &resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST status %d", resp.StatusCode)
	}
	raw, _ = dispatch(t, pluginabi.MethodManagementRegister, map[string]any{"ResourceBasePath": "/v0/resource/plugins/" + pluginID})
	if !strings.Contains(string(raw), `"Path":"/connect"`) {
		t.Fatalf("register = %s", raw)
	}
}

func TestParseAndRefresh(t *testing.T) {
	srv := newSignInMoodle(t)
	stored := encode(account{Type: providerKey, URL: srv.URL, Token: "good", FullName: "Old", LinkedAt: "2026-01-01T00:00:00Z"})
	raw, err := dispatch(t, pluginabi.MethodAuthParse, map[string]any{"RawJSON": stored, "FileName": "mcp-moodle-x-42.json"})
	var parsed pluginapi.AuthParseResponse
	if err != nil || json.Unmarshal(raw, &parsed) != nil || !parsed.Handled || parsed.Auth.ID != "mcp-moodle-x-42.json" {
		t.Fatalf("parse = %s, %v", raw, err)
	}
	raw, _ = dispatch(t, pluginabi.MethodAuthParse, map[string]any{"RawJSON": []byte(`{"type":"github-actions"}`)})
	if !strings.Contains(string(raw), `"Handled":false`) {
		t.Fatalf("foreign parse = %s", raw)
	}
	raw, err = dispatch(t, pluginabi.MethodAuthRefresh, map[string]any{"StorageJSON": stored, "AuthID": "mcp-moodle-x-42.json"})
	var refreshed pluginapi.AuthRefreshResponse
	if err != nil || json.Unmarshal(raw, &refreshed) != nil || !strings.Contains(string(refreshed.Auth.StorageJSON), `"full_name":"Stu Dent"`) {
		t.Fatalf("refresh = %s, %v", raw, err)
	}
	revoked := encode(account{Type: providerKey, URL: srv.URL, Token: "revoked"})
	if _, err := dispatch(t, pluginabi.MethodAuthRefresh, map[string]any{"StorageJSON": revoked}); err == nil || !strings.Contains(err.Error(), "rejected the token") {
		t.Fatalf("revoked refresh: %v", err)
	}
}
