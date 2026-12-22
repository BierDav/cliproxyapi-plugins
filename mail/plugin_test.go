package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/BierDav/cliproxyapi-plugins/mail/mailbox"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// fakeHost keeps credential files like the host's auth store.
type fakeHost struct {
	files map[string]json.RawMessage
}

func installHost(t *testing.T) *fakeHost {
	t.Helper()
	h := &fakeHost{files: map[string]json.RawMessage{}}
	old := hostCall
	hostCall = func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostAuthSave:
			p := payload.(map[string]any)
			h.files[p["name"].(string)] = p["json"].(json.RawMessage)
			return json.RawMessage(`{}`), nil
		case pluginabi.MethodHostAuthList:
			var files []map[string]any
			for name, raw := range h.files {
				var head struct{ Type string }
				_ = json.Unmarshal(raw, &head)
				files = append(files, map[string]any{"auth_index": name, "name": name, "type": head.Type})
			}
			return json.Marshal(map[string]any{"files": files})
		case pluginabi.MethodHostAuthGet:
			raw, ok := h.files[payload.(map[string]string)["auth_index"]]
			if !ok {
				return nil, errors.New("not found")
			}
			return json.Marshal(map[string]any{"json": raw})
		}
		return nil, errors.New("host refused " + method)
	}
	t.Cleanup(func() { hostCall = old })
	return h
}

// stubCheck replaces the credential check and records the checked accounts.
func stubCheck(t *testing.T, fail error) *[]mailbox.Account {
	t.Helper()
	var checked []mailbox.Account
	old := checkAccount
	checkAccount = func(a mailbox.Account) error {
		checked = append(checked, a)
		return fail
	}
	t.Cleanup(func() { checkAccount = old })
	return &checked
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

func start(t *testing.T, dir string) (state, link string) {
	t.Helper()
	raw, err := dispatch(t, pluginabi.MethodAuthLoginStart, map[string]any{"Provider": providerKey, "Host": map[string]any{"AuthDir": dir}})
	if err != nil {
		t.Fatal(err)
	}
	var resp pluginapi.AuthLoginStartResponse
	_ = json.Unmarshal(raw, &resp)
	return resp.State, resp.URL
}

func submit(t *testing.T, dir, state string, form map[string]any) string {
	t.Helper()
	code, _ := json.Marshal(form)
	raw, _ := json.Marshal(map[string]string{"code": string(code), "state": state})
	path := filepath.Join(dir, ".oauth-"+providerKey+"-"+state+".oauth")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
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

func imapForm(password string) map[string]any {
	return map[string]any{"alias": "Uni", "provider": "imap", "email": "Me@Example.net", "host": "imap.example.net", "port": 0,
		"smtp_host": "smtp.example.net", "smtp_port": 0, "username": "", "password": password, "read_only": false, "drafts_only": true,
		"allowed_recipients": []string{"@example.org"}, "daily_send_limit": 20}
}

func TestSignInChecksAndSavesTheMailbox(t *testing.T) {
	h := installHost(t)
	checked := stubCheck(t, nil)
	dir := t.TempDir()
	state, link := start(t, dir)
	if !validState(state) || link != "/v0/resource/plugins/"+pluginID+"/connect#state="+state {
		t.Fatalf("start: %q %q", state, link)
	}
	if resp, err := poll(t, state); err != nil || resp.Status != pluginapi.AuthLoginStatusPending {
		t.Fatalf("pending: %+v %v", resp, err)
	}
	path := submit(t, dir, state, imapForm("secret"))
	resp, err := poll(t, state)
	if err != nil || resp.Status != pluginapi.AuthLoginStatusSuccess || resp.Auth.ID != "mcp-mailbox-uni.json" || resp.Auth.Label != "Uni (Me@Example.net)" {
		t.Fatalf("poll: %+v %v", resp, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("the form with the password was kept")
	}
	if len(*checked) != 1 || (*checked)[0].Password != "secret" || (*checked)[0].Port != 993 {
		t.Fatalf("checked %+v", *checked)
	}
	var saved map[string]any
	_ = json.Unmarshal(h.files["mcp-mailbox-uni.json"], &saved)
	if saved["type"] != "mcp-mailbox" || saved["alias"] != "Uni" || saved["email"] != "Me@Example.net" || saved["password"] != "secret" ||
		saved["port"] != 993.0 || saved["smtp_port"] != 587.0 || saved["drafts_only"] != true || saved["daily_send_limit"] != 20.0 ||
		saved["allowed_recipients"].([]any)[0] != "@example.org" || saved["linked_at"] == nil {
		t.Fatalf("saved %v", saved)
	}
	if _, err := poll(t, state); err == nil {
		t.Fatal("a finished sign-in polled again")
	}

	// Editing without a password keeps the stored one.
	state, _ = start(t, dir)
	form := imapForm("")
	form["drafts_only"] = false
	submit(t, dir, state, form)
	if _, err := poll(t, state); err != nil {
		t.Fatal(err)
	}
	saved = nil
	_ = json.Unmarshal(h.files["mcp-mailbox-uni.json"], &saved)
	if saved["password"] != "secret" || saved["drafts_only"] != nil {
		t.Fatalf("edited %v", saved)
	}

	// The server sees the linked mailbox.
	if err := configure([]byte("state_dir: " + t.TempDir() + "\ndownload_dir: " + t.TempDir())); err != nil {
		t.Fatal(err)
	}
	res := call(t, mcpserver.MethodToolsCall, `{"server":"mail","name":"list_accounts","arguments":{}}`)
	if !strings.Contains(res, "Uni") || !strings.Contains(res, "Me@Example.net") || strings.Contains(res, "secret") {
		t.Fatalf("list_accounts = %s", res)
	}
}

func TestSignInRefusals(t *testing.T) {
	h := installHost(t)
	dir := t.TempDir()
	stubCheck(t, errors.New("login failed"))
	for name, form := range map[string]map[string]any{
		"bad check":    imapForm("pw"),
		"no smtp":      {"alias": "a", "provider": "imap", "email": "a@example.net", "host": "imap.example.net", "password": "pw"},
		"bad alias":    {"alias": "a b", "provider": "imap", "email": "a@example.net", "host": "h", "smtp_host": "s", "password": "pw"},
		"http jmap":    {"alias": "j", "provider": "jmap", "email": "a@example.net", "session_url": "http://jmap.example.net/", "password": "pw"},
		"no password":  {"alias": "new", "provider": "imap", "email": "a@example.net", "host": "h", "smtp_host": "s"},
		"bad provider": {"alias": "p", "provider": "pop3", "email": "a@example.net", "host": "h", "password": "pw"},
	} {
		state, _ := start(t, dir)
		path := submit(t, dir, state, form)
		if _, err := poll(t, state); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s: the form was kept", name)
		}
	}
	if len(h.files) != 0 {
		t.Fatalf("saved %v", h.files)
	}
	if _, err := poll(t, "../../etc/passwd"); err == nil {
		t.Fatal("an invalid state was accepted")
	}
}

func TestParseConfig(t *testing.T) {
	cfg, err := parseConfig([]byte("state_dir: /data/mail\ndownload_dir: /data/dl\nattachment_dirs: ' /a , /b '\nmax_inline_mb: 1\npublic_base_url: https://ai.example.com/\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StateDir != "/data/mail" || cfg.DownloadDir != "/data/dl" || strings.Join(cfg.AttachmentDirs, ",") != "/a,/b" ||
		cfg.MaxInlineBytes != 1<<20 || cfg.PublicBaseURL != "https://ai.example.com" {
		t.Fatalf("cfg = %+v", cfg)
	}
	cfg, err = parseConfig(nil)
	if err != nil || cfg.StateDir != defaultStateDir() || cfg.DownloadDir != defaultDownloadDir() || cfg.MaxInlineBytes != 8<<20 {
		t.Fatalf("defaults = %+v %v", cfg, err)
	}
	if cfg, _ = parseConfig([]byte("max_inline_mb: -1")); cfg.MaxInlineBytes != -1 {
		t.Fatalf("negative = %d", cfg.MaxInlineBytes)
	}
	for _, bad := range []string{"state_dir: rel", "download_dir: rel", "attachment_dirs: /a, rel", "public_base_url: ftp://x", "state_dir: [1"} {
		if _, err := parseConfig([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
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

func TestRegisterServesMailTools(t *testing.T) {
	installHost(t)
	request, _ := json.Marshal(map[string][]byte{"config_yaml": []byte("state_dir: " + t.TempDir() + "\ndownload_dir: " + t.TempDir())})
	reg := call(t, "plugin.register", string(request))
	if !strings.Contains(reg, `"mcp_servers":[{"name":"mail"`) || !strings.Contains(reg, `"auth_provider":true`) || !strings.Contains(reg, `"management_api":true`) {
		t.Fatalf("registration = %s", reg)
	}
	var env struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(call(t, mcpserver.MethodToolsList, `{"server":"mail"}`)), &env); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range env.Result.Tools {
		names = append(names, tool.Name)
	}
	if len(names) != 43 || !strings.Contains(strings.Join(names, ","), "send_email") || strings.Contains(strings.Join(names, ","), "mail_changes") {
		t.Fatalf("tools = %v", names)
	}
	res := call(t, mcpserver.MethodToolsCall, `{"server":"mail","name":"read_email","arguments":{"account":"nope","message_id":"x"}}`)
	if !strings.Contains(res, `"isError":true`) || !strings.Contains(res, "nope") {
		t.Fatalf("read_email = %s", res)
	}
}

func TestParseAndRefresh(t *testing.T) {
	stored := encode(map[string]any{"type": "mcp-mailbox", "alias": "uni", "provider": "imap", "email": "me@example.net",
		"host": "imap.example.net", "smtp_host": "smtp.example.net", "password": "pw"})
	raw, err := dispatch(t, pluginabi.MethodAuthParse, map[string]any{"FileName": "mcp-mailbox-uni.json", "RawJSON": stored})
	var parsed pluginapi.AuthParseResponse
	_ = json.Unmarshal(raw, &parsed)
	if err != nil || !parsed.Handled || parsed.Auth.ID != "mcp-mailbox-uni.json" || parsed.Auth.Label != "uni (me@example.net)" {
		t.Fatalf("parse: %+v %v", parsed, err)
	}
	raw, _ = dispatch(t, pluginabi.MethodAuthParse, map[string]any{"RawJSON": []byte(`{"type":"mcp-google"}`)})
	_ = json.Unmarshal(raw, &parsed)
	if parsed.Handled {
		t.Fatal("parsed another type")
	}
	if _, err := dispatch(t, pluginabi.MethodAuthParse, map[string]any{"RawJSON": []byte(`{"type":"mcp-mailbox","alias":"x"}`)}); err == nil {
		t.Fatal("parsed an incomplete mailbox")
	}
	raw, err = dispatch(t, pluginabi.MethodAuthRefresh, map[string]any{"AuthID": "mcp-mailbox-uni.json", "StorageJSON": stored})
	var refreshed pluginapi.AuthRefreshResponse
	_ = json.Unmarshal(raw, &refreshed)
	if err != nil || refreshed.Auth.ID != "mcp-mailbox-uni.json" {
		t.Fatalf("refresh: %+v %v", refreshed, err)
	}
}

func TestConnectPage(t *testing.T) {
	raw, err := dispatch(t, pluginabi.MethodManagementRegister, map[string]any{"ResourceBasePath": "/v0/resource/plugins/" + pluginID})
	if err != nil || !strings.Contains(string(raw), `"Path":"/connect"`) {
		t.Fatalf("register: %s %v", raw, err)
	}
	raw, err = dispatch(t, pluginabi.MethodManagementHandle, map[string]any{"Method": "GET", "Path": "/v0/resource/plugins/" + pluginID + "/connect"})
	var resp pluginapi.ManagementResponse
	_ = json.Unmarshal(raw, &resp)
	if err != nil || resp.StatusCode != 200 || !strings.HasPrefix(resp.Headers.Get("Content-Type"), "text/html") {
		t.Fatalf("page: %+v %v", resp, err)
	}
	body := string(resp.Body)
	script := regexp.MustCompile(`(?s)<script>(.*)</script>`).FindStringSubmatch(body)
	if script == nil {
		t.Fatal("no script")
	}
	sum := sha256.Sum256([]byte(script[1]))
	if csp := resp.Headers.Get("Content-Security-Policy"); !strings.Contains(csp, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") {
		t.Fatalf("csp %q does not match the script", csp)
	}
	if !strings.Contains(body, `data-provider="mcp-mailbox"`) || !strings.Contains(body, `fetch("/v0/management/oauth-callback"`) || strings.Contains(body, "{{") {
		t.Fatalf("body:\n%s", body)
	}
	raw, _ = dispatch(t, pluginabi.MethodManagementHandle, map[string]any{"Method": "POST", "Path": "/v0/resource/plugins/" + pluginID + "/connect"})
	_ = json.Unmarshal(raw, &resp)
	if resp.StatusCode != 404 {
		t.Fatalf("POST answered %d", resp.StatusCode)
	}
}
