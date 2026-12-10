// Package main is the GitHub Actions credential plugin: it keeps one GitHub
// fine-grained personal access token per account as a host credential, so a
// service that runs GitHub Actions with those accounts can read them from the
// host instead of a secret of its own. The credentials serve no model.
//
// GitHub has no OAuth flow that issues such a token, so the sign-in is a page
// the plugin serves: it links to GitHub's token form with the name,
// expiration and permissions filled in, and sends the pasted token to the
// host's OAuth callback as the code. The plugin then asks GitHub whose token
// it is and saves it as github-actions-<login>.json.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/abi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const providerKey = "github-actions"
const pluginID = "cliproxyapi-" + providerKey
const pluginVersion = "0.2.0"

// loginLifetime is how long a started sign-in waits for its token.
const loginLifetime = 15 * time.Minute

// refreshInterval is how often the host checks a token with GitHub, so an
// expired or revoked token shows on its credential.
const refreshInterval = 12 * time.Hour

const githubAPI = "https://api.github.com"
const tokenFormURL = "https://github.com/settings/personal-access-tokens/new"

// hostCall reaches the host; tests replace it.
var hostCall framework.Caller = abi.Call

func host() framework.Host { return framework.Host{Call: hostCall} }

var plugin = newPlugin()

func init() { abi.Serve(plugin) }

func main() {}

const logoSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect width="64" height="64" rx="14" fill="#24292f"/><circle cx="32" cy="32" r="17" fill="none" stroke="#fff" stroke-width="5"/><path d="M27 23l13 9-13 9z" fill="#fff"/></svg>`

// pluginConfig mirrors plugins.configs.cliproxyapi-github-actions.
type pluginConfig struct {
	// PublicBaseURL is the origin the dashboard is opened on. The sign-in
	// link is relative to it; without one the link is a path, which the
	// dashboard opens on its own origin.
	PublicBaseURL string
	// TokenName and TokenDescription prefill GitHub's token form.
	TokenName        string
	TokenDescription string
	// ExpiresIn is the token's lifetime in days (1 to 366), or "none".
	ExpiresIn string
	// Permissions are the token permissions to prefill, name=level.
	Permissions []string
}

var defaultPermissions = []string{"actions=write", "administration=write", "contents=write", "secrets=write",
	"workflows=write", "metadata=read", "plan=read"}

func defaultConfig() pluginConfig {
	return pluginConfig{TokenName: "GitHub Actions", TokenDescription: "Runs GitHub Actions workflows on this account",
		ExpiresIn: "366", Permissions: defaultPermissions}
}

var configMu sync.Mutex
var config = defaultConfig()

func currentConfig() pluginConfig {
	configMu.Lock()
	defer configMu.Unlock()
	return config
}

func parseConfig(configYAML []byte) (pluginConfig, error) {
	var doc struct {
		PublicBaseURL    string `yaml:"public_base_url"`
		TokenName        string `yaml:"token_name"`
		TokenDescription string `yaml:"token_description"`
		ExpiresIn        any    `yaml:"token_expires_in"`
		Permissions      string `yaml:"token_permissions"`
	}
	if yaml.Unmarshal(configYAML, &doc) != nil {
		return pluginConfig{}, fmt.Errorf("Invalid GitHub Actions configuration")
	}
	cfg := defaultConfig()
	cfg.PublicBaseURL = strings.TrimRight(strings.TrimSpace(doc.PublicBaseURL), "/")
	if cfg.PublicBaseURL != "" && !strings.HasPrefix(cfg.PublicBaseURL, "https://") && !strings.HasPrefix(cfg.PublicBaseURL, "http://") {
		return pluginConfig{}, fmt.Errorf("Invalid GitHub Actions public_base_url")
	}
	if name := strings.TrimSpace(doc.TokenName); name != "" {
		if len(name) > 40 {
			return pluginConfig{}, fmt.Errorf("GitHub Actions token_name is longer than 40 characters")
		}
		cfg.TokenName = name
	}
	if description := strings.TrimSpace(doc.TokenDescription); description != "" {
		cfg.TokenDescription = description
	}
	if doc.ExpiresIn != nil {
		value := strings.TrimSpace(fmt.Sprint(doc.ExpiresIn))
		if days, err := strconv.Atoi(value); value != "none" && (err != nil || days < 1 || days > 366) {
			return pluginConfig{}, fmt.Errorf("GitHub Actions token_expires_in must be 1 to 366 or none")
		}
		cfg.ExpiresIn = value
	}
	if permissions := strings.TrimSpace(doc.Permissions); permissions != "" {
		cfg.Permissions = nil
		for _, item := range strings.Split(permissions, ",") {
			name, level, ok := strings.Cut(strings.TrimSpace(item), "=")
			if !ok || !validName(name) || (level != "read" && level != "write") {
				return pluginConfig{}, fmt.Errorf("Invalid GitHub Actions token permission %q", item)
			}
			cfg.Permissions = append(cfg.Permissions, name+"="+level)
		}
	}
	return cfg, nil
}

func validName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r == '_') {
			return false
		}
	}
	return true
}

// tokenLink is GitHub's token form with this configuration filled in.
// Repository access has no parameter; the page tells the user to set it.
func tokenLink(cfg pluginConfig) string {
	query := url.Values{"name": {cfg.TokenName}, "description": {cfg.TokenDescription}, "expires_in": {cfg.ExpiresIn}}
	for _, permission := range cfg.Permissions {
		name, level, _ := strings.Cut(permission, "=")
		query.Set(name, level)
	}
	return tokenFormURL + "?" + query.Encode()
}

func configure(configYAML []byte) error {
	cfg, err := parseConfig(configYAML)
	if err != nil {
		return err
	}
	configMu.Lock()
	config = cfg
	configMu.Unlock()
	return nil
}

func encode(v any) []byte { b, _ := json.Marshal(v); return b }

// storage is the credential file.
type storage struct {
	Type  string `json:"type"`
	Login string `json:"login"`
	// Email repeats the login: the dashboard names a credential by it.
	Email     string `json:"email,omitempty"`
	UserID    int64  `json:"user_id,omitempty"`
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at,omitempty"`
	CheckedAt string `json:"checked_at,omitempty"`
}

func fileName(login string) string {
	var out strings.Builder
	for _, r := range strings.ToLower(login) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			out.WriteRune(r)
		} else {
			out.WriteByte('-')
		}
	}
	return providerKey + "-" + out.String() + ".json"
}

func authData(s storage, id string) pluginapi.AuthData {
	if id == "" {
		id = fileName(s.Login)
	}
	metadata := map[string]any{"type": providerKey, "login": s.Login, "email": s.Login}
	if s.ExpiresAt != "" {
		metadata["expires_at"] = s.ExpiresAt
	}
	return pluginapi.AuthData{Provider: providerKey, ID: id, FileName: id, Label: s.Login, StorageJSON: encode(s),
		Metadata: metadata, Attributes: map[string]string{"auth_kind": "api_key"},
		NextRefreshAfter: time.Now().Add(refreshInterval)}
}

func readStorage(raw []byte) (storage, bool) {
	var s storage
	if json.Unmarshal(raw, &s) != nil || s.Type != providerKey {
		return s, false
	}
	return s, true
}

// statusError carries an HTTP status to the host without upstream bodies.
type statusError struct {
	status  int
	message string
}

func (e *statusError) Error() string   { return e.message }
func (e *statusError) StatusCode() int { return e.status }

// checkToken asks GitHub whose token it is.
func checkToken(callback, token string) (storage, error) {
	resp, err := host().Do(context.Background(), callback, framework.HTTPRequest{Method: http.MethodGet, URL: githubAPI + "/user",
		Headers: http.Header{"Authorization": {"Bearer " + token}, "Accept": {"application/vnd.github+json"},
			"X-Github-Api-Version": {"2022-11-28"}, "User-Agent": {pluginID}}})
	if err != nil {
		return storage{}, &statusError{status: http.StatusBadGateway, message: "GitHub could not be reached"}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return storage{}, &statusError{status: http.StatusUnauthorized, message: "GitHub refused the token (wrong, expired or revoked)"}
	}
	if resp.StatusCode != http.StatusOK {
		return storage{}, &statusError{status: http.StatusBadGateway, message: fmt.Sprintf("GitHub answered %d", resp.StatusCode)}
	}
	var user struct {
		Login string `json:"login"`
		ID    int64  `json:"id"`
	}
	if json.Unmarshal(resp.Body, &user) != nil || user.Login == "" {
		return storage{}, &statusError{status: http.StatusBadGateway, message: "GitHub did not name the token's account"}
	}
	s := storage{Type: providerKey, Login: user.Login, Email: user.Login, UserID: user.ID, Token: token,
		CheckedAt: time.Now().UTC().Format(time.RFC3339)}
	// Fine-grained tokens report their expiry, as "2027-01-01 00:00:00 UTC".
	if expiry := strings.TrimSpace(resp.Headers.Get("Github-Authentication-Token-Expiration")); expiry != "" {
		if when, err := time.Parse("2006-01-02 15:04:05 MST", expiry); err == nil {
			s.ExpiresAt = when.UTC().Format(time.RFC3339)
		}
	}
	return s, nil
}

type rpcRequest struct {
	AuthID         string
	FileName       string
	BaseURL        string
	RawJSON        []byte
	StorageJSON    []byte
	Host           pluginapi.HostConfigSummary
	State          string
	HostCallbackID string `json:"host_callback_id"`
}

func rpc(fn func(rpcRequest) (any, error)) framework.Handler {
	return func(raw []byte) (any, error) {
		var r rpcRequest
		if len(raw) > 0 && json.Unmarshal(raw, &r) != nil {
			return nil, fmt.Errorf("Invalid plugin request")
		}
		return fn(r)
	}
}

// --- Sign-in ---------------------------------------------------------------

type loginSession struct {
	AuthDir string
	Expires time.Time
}

var sessionsMu sync.Mutex
var sessions = map[string]loginSession{}

// pollMu keeps two polls of one sign-in from saving it twice.
var pollMu sync.Mutex

func resolveAuthDir(dir string) string {
	if strings.TrimSpace(dir) == "" {
		dir = framework.DefaultAuthDir
	}
	return framework.ResolveAuthDir(dir)
}

func validState(state string) bool {
	if len(state) != 32 {
		return false
	}
	_, err := hex.DecodeString(state)
	return err == nil
}

func newState() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("Secure random source unavailable")
	}
	return hex.EncodeToString(b)
}

var resourceMu sync.Mutex
var resourceBase = "/v0/resource/plugins/" + pluginID

func startLogin(r rpcRequest) (any, error) {
	state := newState()
	session := loginSession{AuthDir: resolveAuthDir(r.Host.AuthDir), Expires: time.Now().Add(loginLifetime)}
	sessionsMu.Lock()
	for key, value := range sessions {
		if time.Now().After(value.Expires) {
			delete(sessions, key)
		}
	}
	sessions[state] = session
	sessionsMu.Unlock()
	resourceMu.Lock()
	page := resourceBase + "/connect"
	resourceMu.Unlock()
	// The state rides in the fragment, which browsers never send to a server.
	return pluginapi.AuthLoginStartResponse{Provider: providerKey, URL: currentConfig().PublicBaseURL + page + "#state=" + state,
		State: state, ExpiresAt: session.Expires}, nil
}

func pollLogin(r rpcRequest) (any, error) {
	if !validState(r.State) {
		return nil, fmt.Errorf("Invalid GitHub Actions sign-in state")
	}
	pollMu.Lock()
	defer pollMu.Unlock()
	sessionsMu.Lock()
	session, ok := sessions[r.State]
	sessionsMu.Unlock()
	if !ok || time.Now().After(session.Expires) {
		return nil, fmt.Errorf("GitHub Actions sign-in expired; start it again")
	}
	callbackPath := filepath.Join(session.AuthDir, ".oauth-"+providerKey+"-"+r.State+".oauth")
	raw, err := os.ReadFile(callbackPath)
	if os.IsNotExist(err) {
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("Cannot read the GitHub Actions token")
	}
	// The token is in the file; remove it whatever happens next.
	_ = os.Remove(callbackPath)
	sessionsMu.Lock()
	delete(sessions, r.State)
	sessionsMu.Unlock()
	var callback struct{ Code, State, Error string }
	if json.Unmarshal(raw, &callback) != nil || callback.State != r.State {
		return nil, fmt.Errorf("Invalid GitHub Actions callback")
	}
	token := strings.TrimSpace(callback.Code)
	if callback.Error != "" || token == "" || len(token) > 512 || strings.ContainsAny(token, " \t\r\n") {
		return nil, fmt.Errorf("No usable GitHub token was entered")
	}
	s, err := checkToken(r.HostCallbackID, token)
	if err != nil {
		return nil, err
	}
	name := fileName(s.Login)
	if err := host().SaveAuth(name, encode(s)); err != nil {
		return nil, fmt.Errorf("Cannot save the GitHub Actions credential")
	}
	return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusSuccess, Auth: authData(s, name)}, nil
}

func refreshAuth(r rpcRequest) (any, error) {
	old, ok := readStorage(r.StorageJSON)
	if !ok || old.Token == "" {
		return nil, &statusError{status: http.StatusUnauthorized, message: "Invalid GitHub Actions credential"}
	}
	s, err := checkToken(r.HostCallbackID, old.Token)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(s.Login, old.Login) {
		return nil, &statusError{status: http.StatusUnauthorized,
			message: fmt.Sprintf("The token now belongs to %s, not %s; sign in again", s.Login, old.Login)}
	}
	a := authData(s, r.AuthID)
	return pluginapi.AuthRefreshResponse{Auth: a, NextRefreshAfter: a.NextRefreshAfter}, nil
}

// --- Management resources --------------------------------------------------

type resourceRoute struct {
	Path        string
	Menu        string
	Description string
}

func registerManagement(raw []byte) (any, error) {
	var req struct{ ResourceBasePath string }
	if json.Unmarshal(raw, &req) == nil && strings.HasPrefix(req.ResourceBasePath, "/") {
		resourceMu.Lock()
		resourceBase = strings.TrimRight(req.ResourceBasePath, "/")
		resourceMu.Unlock()
	}
	// No menu entry: the page only makes sense inside a sign-in.
	return map[string]any{"Routes": []any{}, "Resources": []resourceRoute{{Path: "/connect",
		Description: "Adds a GitHub account by its personal access token (opened by the sign-in)."}}}, nil
}

func handleManagement(raw []byte) (any, error) {
	var req struct{ Method, Path string }
	if json.Unmarshal(raw, &req) != nil {
		return nil, fmt.Errorf("Invalid management request")
	}
	if req.Method != http.MethodGet || !strings.HasSuffix(req.Path, "/connect") {
		return pluginapi.ManagementResponse{StatusCode: http.StatusNotFound, Headers: http.Header{"Content-Type": {"text/plain"}},
			Body: []byte("Not found")}, nil
	}
	body, script := connectPage(currentConfig())
	return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: pageHeaders(script), Body: body}, nil
}

func newPlugin() *framework.Plugin {
	p := &framework.Plugin{
		Identifier: providerKey,
		Metadata: pluginapi.Metadata{Name: "GitHub Actions", Version: pluginVersion, Author: "Prox",
			GitHubRepository: "https://github.com/BierDav/cliproxyapi-plugins/tree/main/github-actions",
			Logo:             "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(logoSVG)),
			ConfigFields: []pluginapi.ConfigField{
				{Name: "public_base_url", Type: pluginapi.ConfigFieldTypeString, Description: "Origin the dashboard is opened on (for example https://ai.example.com). Without it the sign-in link is a path on the dashboard's own origin."},
				{Name: "token_name", Type: pluginapi.ConfigFieldTypeString, Default: "GitHub Actions", Description: "Name prefilled in GitHub's token form (at most 40 characters)."},
				{Name: "token_description", Type: pluginapi.ConfigFieldTypeString, Default: "Runs GitHub Actions workflows on this account", Description: "Description prefilled in GitHub's token form."},
				{Name: "token_expires_in", Type: pluginapi.ConfigFieldTypeString, Default: "366", Description: "Token lifetime in days (1 to 366), or none."},
				{Name: "token_permissions", Type: pluginapi.ConfigFieldTypeString, Default: strings.Join(defaultPermissions, ","), Description: "Permissions prefilled in GitHub's token form, as name=read or name=write separated by commas."},
			}},
		Capabilities: framework.Capabilities{AuthProvider: true, ManagementAPI: true, QuotaProvider: true},
		Configure:    configure,
		Shutdown: func() {
			sessionsMu.Lock()
			clear(sessions)
			sessionsMu.Unlock()
		},
		ErrorCode: "github_actions_error",
	}
	p.Handle(pluginabi.MethodAuthParse, rpc(func(r rpcRequest) (any, error) {
		s, ok := readStorage(r.RawJSON)
		if !ok {
			return pluginapi.AuthParseResponse{Handled: false}, nil
		}
		if s.Token == "" || s.Login == "" {
			return nil, fmt.Errorf("GitHub Actions credential needs a login and a token")
		}
		return pluginapi.AuthParseResponse{Handled: true, Auth: authData(s, r.FileName)}, nil
	}))
	p.Handle(pluginabi.MethodAuthRefresh, rpc(refreshAuth))
	p.Handle(pluginabi.MethodAuthLoginStart, rpc(startLogin))
	p.Handle(pluginabi.MethodAuthLoginPoll, rpc(pollLogin))
	p.Handle(pluginabi.MethodManagementRegister, registerManagement)
	p.Handle(pluginabi.MethodManagementHandle, handleManagement)
	p.Handle(pluginabi.MethodQuotaDescribe, func([]byte) (any, error) {
		return pluginapi.QuotaDescribeResponse{SupportedProviders: []string{providerKey}, DisplayName: "GitHub Actions", SupportsReset: false}, nil
	})
	p.Handle(pluginabi.MethodQuotaFetch, quota)
	return p
}
