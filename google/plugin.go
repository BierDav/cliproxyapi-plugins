// Package main is the Google plugin: it serves the "google" MCP server
// (Gmail, Calendar, Tasks and Contacts tools ported from workspace-mcp) and
// links Google accounts with Google's OAuth consent flow. Each linked account is
// an "mcp-google" host credential, which other plugins (the hub) read too.
//
// The sign-in sends the browser to Google with a redirect to a page this
// plugin serves; the page hands the authorization code to the host's OAuth
// callback, and the poll exchanges it for a refresh token.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/abi"
	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/BierDav/cliproxyapi-plugins/google/gws"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const providerKey = "mcp-google"
const pluginID = "cliproxyapi-google"
const pluginVersion = "0.2.0"

// loginLifetime is how long a started sign-in waits for Google's answer.
const loginLifetime = 15 * time.Minute

// refreshInterval is how often the host checks a refresh token with Google,
// so a revoked link shows on its credential.
const refreshInterval = 12 * time.Hour

// Google endpoints; tests replace them.
var (
	googleAuthURL     = "https://accounts.google.com/o/oauth2/v2/auth"
	googleUserinfoURL = "https://openidconnect.googleapis.com/v1/userinfo"
	endpoints         = gws.DefaultEndpoints()
	httpClient        = &http.Client{}
	// signInClient bounds the sign-in and refresh requests.
	signInClient = &http.Client{Timeout: 30 * time.Second}
)

// googleScopes are requested when an account is linked: Gmail, Calendar, Tasks
// and Contacts as workspace-mcp uses them, plus the identity scopes. Accounts
// linked before a scope was added keep working without it.
var googleScopes = []string{
	"openid",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile",
	"https://www.googleapis.com/auth/gmail.readonly",
	"https://www.googleapis.com/auth/gmail.send",
	"https://www.googleapis.com/auth/gmail.compose",
	"https://www.googleapis.com/auth/gmail.modify",
	"https://www.googleapis.com/auth/gmail.labels",
	"https://www.googleapis.com/auth/gmail.settings.basic",
	"https://www.googleapis.com/auth/calendar",
	"https://www.googleapis.com/auth/calendar.readonly",
	"https://www.googleapis.com/auth/calendar.events",
	"https://www.googleapis.com/auth/tasks",
	"https://www.googleapis.com/auth/contacts",
	"https://www.googleapis.com/auth/contacts.readonly",
	"https://www.googleapis.com/auth/contacts.other.readonly",
}

// hostCall reaches the host; tests replace it.
var hostCall framework.Caller = abi.Call

func host() framework.Host { return framework.Host{Call: hostCall} }

var server = mcpserver.New(mcpserver.Info{
	Name:        "google",
	Title:       "Google",
	Description: "Gmail, Google Calendar, Google Tasks (to-dos) and Google Contacts of the linked Google account.",
})

var plugin = newPlugin()

func init() { abi.Serve(plugin) }

func main() {}

const logoSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect width="64" height="64" rx="14" fill="#fff"/><path d="M52 32.6c0-1.5-.1-2.6-.4-3.8H32.4v7.1h11.2c-.2 1.8-1.5 4.5-4.3 6.3l6.6 5.1C49.8 43.7 52 38.6 52 32.6z" fill="#4285f4"/><path d="M32.4 52c5.5 0 10.1-1.8 13.5-4.9l-6.6-5.1c-1.8 1.2-4.1 2.1-6.9 2.1-5.3 0-9.8-3.5-11.4-8.3l-6.8 5.3C17.6 47.6 24.4 52 32.4 52z" fill="#34a853"/><path d="M21 35.8c-.4-1.2-.7-2.5-.7-3.8s.2-2.6.6-3.8l-6.8-5.3C12.7 25.8 12 28.8 12 32s.7 6.2 2.1 9.1l6.9-5.3z" fill="#fbbc05"/><path d="M32.4 19.9c3.8 0 6.4 1.7 7.9 3.1l5.8-5.6C42.5 14 37.9 12 32.4 12c-8 0-14.8 4.4-18.3 10.9l6.8 5.3c1.7-4.8 6.2-8.3 11.5-8.3z" fill="#ea4335"/></svg>`

// pluginConfig mirrors plugins.configs.cliproxyapi-google.
type pluginConfig struct {
	ClientID      string
	ClientSecret  string
	PublicBaseURL string
	AttachmentDir string
}

func defaultAttachmentDir() string { return filepath.Join(os.TempDir(), "cliproxyapi-google") }

func parseConfig(configYAML []byte) (pluginConfig, error) {
	var doc struct {
		ClientID      string `yaml:"client_id"`
		ClientSecret  string `yaml:"client_secret"`
		PublicBaseURL string `yaml:"public_base_url"`
		AttachmentDir string `yaml:"attachment_dir"`
	}
	if yaml.Unmarshal(configYAML, &doc) != nil {
		return pluginConfig{}, fmt.Errorf("Invalid Google configuration")
	}
	cfg := pluginConfig{ClientID: strings.TrimSpace(doc.ClientID), ClientSecret: strings.TrimSpace(doc.ClientSecret),
		PublicBaseURL: strings.TrimRight(strings.TrimSpace(doc.PublicBaseURL), "/"), AttachmentDir: strings.TrimSpace(doc.AttachmentDir)}
	if cfg.PublicBaseURL != "" && !strings.HasPrefix(cfg.PublicBaseURL, "https://") && !strings.HasPrefix(cfg.PublicBaseURL, "http://") {
		return pluginConfig{}, fmt.Errorf("Invalid Google public_base_url")
	}
	if cfg.AttachmentDir == "" {
		cfg.AttachmentDir = defaultAttachmentDir()
	}
	return cfg, nil
}

var configMu sync.Mutex
var config = pluginConfig{AttachmentDir: defaultAttachmentDir()}

func currentConfig() pluginConfig {
	configMu.Lock()
	defer configMu.Unlock()
	return config
}

var configureMu sync.Mutex

// configure stores the configuration and swaps in a server built for it.
func configure(configYAML []byte) error {
	configureMu.Lock()
	defer configureMu.Unlock()
	cfg, err := parseConfig(configYAML)
	if err != nil {
		return err
	}
	srv, err := gws.NewServer(gws.Options{Credentials: credentials, HTTPClient: httpClient, Endpoints: endpoints,
		AttachmentDir: cfg.AttachmentDir, Version: pluginVersion})
	if err != nil {
		return err
	}
	configMu.Lock()
	config = cfg
	configMu.Unlock()
	return server.Set(srv)
}

func encode(v any) []byte { b, _ := json.Marshal(v); return b }

// storage is the mcp-google credential file (fields as in MCP-PLUGINS.md).
type storage struct {
	Type         string   `json:"type"`
	Email        string   `json:"email"`
	RefreshToken string   `json:"refresh_token"`
	ClientID     string   `json:"client_id,omitempty"`
	ClientSecret string   `json:"client_secret,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
	LinkedAt     string   `json:"linked_at,omitempty"`
}

func readStorage(raw []byte) (storage, bool) {
	var s storage
	if json.Unmarshal(raw, &s) != nil || s.Type != providerKey {
		return s, false
	}
	return s, true
}

// client returns the OAuth client of a credential, falling back to the
// configured one.
func (s storage) client(cfg pluginConfig) (string, string) {
	if s.ClientID != "" && s.ClientSecret != "" {
		return s.ClientID, s.ClientSecret
	}
	return cfg.ClientID, cfg.ClientSecret
}

func fileName(email string) string {
	var out strings.Builder
	for _, r := range strings.ToLower(email) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '_' {
			out.WriteRune(r)
		} else {
			out.WriteByte('-')
		}
	}
	return providerKey + "-" + out.String() + ".json"
}

func authData(s storage, id string) pluginapi.AuthData {
	if id == "" {
		id = fileName(s.Email)
	}
	return pluginapi.AuthData{Provider: providerKey, ID: id, FileName: id, Label: s.Email, StorageJSON: encode(s),
		Metadata:   map[string]any{"type": providerKey, "email": s.Email},
		Attributes: map[string]string{"auth_kind": "oauth"}, NextRefreshAfter: time.Now().Add(refreshInterval)}
}

// credentials picks the linked account for a tool call. With several linked
// accounts the one linked last is used, like the hub plugin's contacts tools.
func credentials(context.Context) (gws.Credentials, error) {
	accounts, _, err := framework.Accounts[storage](host(), providerKey)
	if err != nil {
		return gws.Credentials{}, fmt.Errorf("cannot list the linked Google accounts: %w", err)
	}
	var usable []framework.Account[storage]
	for _, a := range accounts {
		if a.Data.RefreshToken != "" && a.Data.Email != "" {
			usable = append(usable, a)
		}
	}
	if len(usable) == 0 {
		return gws.Credentials{}, gws.ErrNotLinked
	}
	sort.SliceStable(usable, func(i, j int) bool {
		if usable[i].Data.LinkedAt != usable[j].Data.LinkedAt {
			return usable[i].Data.LinkedAt > usable[j].Data.LinkedAt
		}
		return usable[i].Name < usable[j].Name
	})
	s := usable[0].Data
	id, secret := s.client(currentConfig())
	if id == "" || secret == "" {
		return gws.Credentials{}, errors.New("no Google OAuth client is configured: set client_id and client_secret in the Google plugin configuration")
	}
	return gws.Credentials{Email: s.Email, RefreshToken: s.RefreshToken, ClientID: id, ClientSecret: secret}, nil
}

// statusError carries an HTTP status to the host without upstream bodies.
type statusError struct {
	status  int
	message string
}

func (e *statusError) Error() string   { return e.message }
func (e *statusError) StatusCode() int { return e.status }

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
	AuthDir     string
	Verifier    string
	RedirectURI string
	ClientID    string
	Secret      string
	Expires     time.Time
}

var sessionsMu sync.Mutex
var sessions = map[string]loginSession{}

// pollMu keeps two polls of one sign-in from saving it twice.
var pollMu sync.Mutex

var resourceMu sync.Mutex
var resourceBase = "/v0/resource/plugins/" + pluginID

func resolveAuthDir(dir string) string {
	if strings.TrimSpace(dir) == "" {
		dir = framework.DefaultAuthDir
	}
	return framework.ResolveAuthDir(dir)
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("Secure random source unavailable")
	}
	return b
}

func validState(state string) bool {
	if len(state) != 32 {
		return false
	}
	_, err := hex.DecodeString(state)
	return err == nil
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func redirectURI(cfg pluginConfig) string {
	resourceMu.Lock()
	defer resourceMu.Unlock()
	return cfg.PublicBaseURL + resourceBase + "/callback"
}

func startLogin(r rpcRequest) (any, error) {
	cfg := currentConfig()
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, &statusError{status: http.StatusBadRequest, message: "Set the Google OAuth client_id and client_secret in the Google plugin configuration first"}
	}
	if cfg.PublicBaseURL == "" {
		return nil, &statusError{status: http.StatusBadRequest, message: "Set public_base_url in the Google plugin configuration first: Google needs an absolute redirect URI"}
	}
	state := hex.EncodeToString(randomBytes(16))
	session := loginSession{AuthDir: resolveAuthDir(r.Host.AuthDir), Verifier: base64.RawURLEncoding.EncodeToString(randomBytes(36)),
		RedirectURI: redirectURI(cfg), ClientID: cfg.ClientID, Secret: cfg.ClientSecret, Expires: time.Now().Add(loginLifetime)}
	sessionsMu.Lock()
	for key, value := range sessions {
		if time.Now().After(value.Expires) {
			delete(sessions, key)
		}
	}
	sessions[state] = session
	sessionsMu.Unlock()
	q := url.Values{
		"client_id":              {cfg.ClientID},
		"redirect_uri":           {session.RedirectURI},
		"response_type":          {"code"},
		"scope":                  {strings.Join(googleScopes, " ")},
		"access_type":            {"offline"},
		"prompt":                 {"consent"},
		"include_granted_scopes": {"true"},
		"state":                  {state},
		"code_challenge":         {pkceChallenge(session.Verifier)},
		"code_challenge_method":  {"S256"},
	}
	return pluginapi.AuthLoginStartResponse{Provider: providerKey, URL: googleAuthURL + "?" + q.Encode(), State: state, ExpiresAt: session.Expires}, nil
}

func postForm(ctx context.Context, endpoint string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	return doJSON(req, out)
}

func doJSON(req *http.Request, out any) error {
	resp, err := signInClient.Do(req)
	if err != nil {
		return &statusError{status: http.StatusBadGateway, message: "Google could not be reached"}
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if resp.StatusCode/100 != 2 {
		_ = json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<16)).Decode(&body)
		message := fmt.Sprintf("Google answered %d", resp.StatusCode)
		if body.Error != "" {
			message += ": " + strings.TrimSpace(body.Error+" "+body.Description)
		}
		return &statusError{status: http.StatusBadGateway, message: message}
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(out); err != nil {
		return &statusError{status: http.StatusBadGateway, message: "Google sent an unreadable answer"}
	}
	return nil
}

// finishLogin exchanges the authorization code and names its account.
func finishLogin(ctx context.Context, session loginSession, code string) (storage, error) {
	var token struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Scope        string `json:"scope"`
	}
	form := url.Values{"code": {code}, "client_id": {session.ClientID}, "client_secret": {session.Secret},
		"redirect_uri": {session.RedirectURI}, "grant_type": {"authorization_code"}, "code_verifier": {session.Verifier}}
	if err := postForm(ctx, endpoints.Token, form, &token); err != nil {
		return storage{}, fmt.Errorf("Cannot exchange the Google code: %w", err)
	}
	if token.RefreshToken == "" {
		return storage{}, errors.New("Google returned no refresh token; remove the app's access at myaccount.google.com/permissions and link again")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, googleUserinfoURL, nil)
	if err != nil {
		return storage{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	var info struct {
		Email string `json:"email"`
	}
	if err := doJSON(req, &info); err != nil {
		return storage{}, fmt.Errorf("Cannot read the Google account: %w", err)
	}
	if info.Email == "" {
		return storage{}, errors.New("Google did not return the account's email address")
	}
	return storage{Type: providerKey, Email: info.Email, RefreshToken: token.RefreshToken, ClientID: session.ClientID,
		ClientSecret: session.Secret, Scopes: strings.Fields(token.Scope), LinkedAt: time.Now().UTC().Format(time.RFC3339)}, nil
}

func pollLogin(r rpcRequest) (any, error) {
	if !validState(r.State) {
		return nil, fmt.Errorf("Invalid Google sign-in state")
	}
	pollMu.Lock()
	defer pollMu.Unlock()
	sessionsMu.Lock()
	session, ok := sessions[r.State]
	sessionsMu.Unlock()
	if !ok || time.Now().After(session.Expires) {
		return nil, fmt.Errorf("Google sign-in expired; start it again")
	}
	callbackPath := filepath.Join(session.AuthDir, ".oauth-"+providerKey+"-"+r.State+".oauth")
	raw, err := os.ReadFile(callbackPath)
	if os.IsNotExist(err) {
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("Cannot read the Google sign-in answer")
	}
	_ = os.Remove(callbackPath)
	sessionsMu.Lock()
	delete(sessions, r.State)
	sessionsMu.Unlock()
	var callback struct{ Code, State, Error string }
	if json.Unmarshal(raw, &callback) != nil || callback.State != r.State {
		return nil, fmt.Errorf("Invalid Google callback")
	}
	if callback.Error != "" {
		return nil, fmt.Errorf("Google refused the link: %s", callback.Error)
	}
	code := strings.TrimSpace(callback.Code)
	if code == "" || len(code) > 2048 {
		return nil, fmt.Errorf("Google sent no authorization code")
	}
	s, err := finishLogin(context.Background(), session, code)
	if err != nil {
		return nil, err
	}
	name := fileName(s.Email)
	if err := host().SaveAuth(name, encode(s)); err != nil {
		return nil, fmt.Errorf("Cannot save the Google credential")
	}
	return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusSuccess, Auth: authData(s, name)}, nil
}

// refreshAuth checks that Google still accepts the refresh token.
func refreshAuth(r rpcRequest) (any, error) {
	s, ok := readStorage(r.StorageJSON)
	if !ok || s.RefreshToken == "" {
		return nil, &statusError{status: http.StatusUnauthorized, message: "Invalid Google credential"}
	}
	id, secret := s.client(currentConfig())
	if id == "" || secret == "" {
		return nil, &statusError{status: http.StatusBadRequest, message: "No Google OAuth client is configured"}
	}
	_, _, err := gws.AccessToken(context.Background(), signInClient, endpoints.Token,
		gws.Credentials{Email: s.Email, RefreshToken: s.RefreshToken, ClientID: id, ClientSecret: secret})
	var refused *gws.RefreshError
	switch {
	case errors.As(err, &refused):
		return nil, &statusError{status: http.StatusUnauthorized, message: "Google refused the refresh token; link the account again"}
	case err != nil:
		return nil, &statusError{status: http.StatusBadGateway, message: "Google could not be reached"}
	}
	a := authData(s, r.AuthID)
	return pluginapi.AuthRefreshResponse{Auth: a, NextRefreshAfter: a.NextRefreshAfter}, nil
}

// --- Management resources --------------------------------------------------

func registerManagement(raw []byte) (any, error) {
	var req struct{ ResourceBasePath string }
	if json.Unmarshal(raw, &req) == nil && strings.HasPrefix(req.ResourceBasePath, "/") {
		resourceMu.Lock()
		resourceBase = strings.TrimRight(req.ResourceBasePath, "/")
		resourceMu.Unlock()
	}
	return map[string]any{"Routes": []any{}, "Resources": []map[string]string{{"Path": "/callback",
		"Description": "Google's OAuth redirect target: hands the authorization code to the dashboard's sign-in."}}}, nil
}

func handleManagement(raw []byte) (any, error) {
	var req struct{ Method, Path string }
	if json.Unmarshal(raw, &req) != nil {
		return nil, fmt.Errorf("Invalid management request")
	}
	if req.Method != http.MethodGet || !strings.HasSuffix(req.Path, "/callback") {
		return pluginapi.ManagementResponse{StatusCode: http.StatusNotFound, Headers: http.Header{"Content-Type": {"text/plain"}},
			Body: []byte("Not found")}, nil
	}
	body, script := callbackPage()
	return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: pageHeaders(script), Body: body}, nil
}

func newPlugin() *framework.Plugin {
	p := &framework.Plugin{
		Identifier: providerKey,
		Metadata: pluginapi.Metadata{Name: "Google", Version: pluginVersion, Author: "BierDav",
			GitHubRepository: "https://github.com/BierDav/cliproxyapi-plugins/tree/main/google",
			Logo:             "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(logoSVG)),
			ConfigFields: []pluginapi.ConfigField{
				{Name: "client_id", Type: pluginapi.ConfigFieldTypeString, Description: "Client ID of a Google OAuth client of type \"Web application\"."},
				{Name: "client_secret", Type: pluginapi.ConfigFieldTypeString, Description: "Client secret of that OAuth client."},
				{Name: "public_base_url", Type: pluginapi.ConfigFieldTypeString, Description: "Origin the dashboard is reached on (for example https://ai.example.com). The OAuth redirect URI is this origin plus /v0/resource/plugins/cliproxyapi-google/callback."},
				{Name: "attachment_dir", Type: pluginapi.ConfigFieldTypeString, Default: defaultAttachmentDir(), Description: "Directory on the host that receives downloaded Gmail attachments. Local attachments for outgoing mail must be inside it."},
			}},
		Capabilities: framework.Capabilities{AuthProvider: true, ManagementAPI: true},
		Configure:    configure,
		Shutdown: func() {
			sessionsMu.Lock()
			clear(sessions)
			sessionsMu.Unlock()
			server.Close()
		},
		ErrorCode: "google_error",
	}
	p.Handle(pluginabi.MethodAuthParse, rpc(func(r rpcRequest) (any, error) {
		s, ok := readStorage(r.RawJSON)
		if !ok {
			return pluginapi.AuthParseResponse{Handled: false}, nil
		}
		if s.Email == "" || s.RefreshToken == "" {
			return nil, fmt.Errorf("Google credential needs an email and a refresh token")
		}
		return pluginapi.AuthParseResponse{Handled: true, Auth: authData(s, r.FileName)}, nil
	}))
	p.Handle(pluginabi.MethodAuthRefresh, rpc(refreshAuth))
	p.Handle(pluginabi.MethodAuthLoginStart, rpc(startLogin))
	p.Handle(pluginabi.MethodAuthLoginPoll, rpc(pollLogin))
	p.Handle(pluginabi.MethodManagementRegister, registerManagement)
	p.Handle(pluginabi.MethodManagementHandle, handleManagement)
	mcpserver.Register(p, server)
	// Serve with the defaults until the host sends a configuration.
	if err := configure(nil); err != nil {
		panic(err)
	}
	return p
}
