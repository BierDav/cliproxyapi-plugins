package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Linking a Sentry account. The dashboard starts a sign-in (auth.login.start)
// and opens the plugin's sign-in page with the state in the URL fragment. The
// page sends one code to the host's OAuth callback: a JSON object with the
// Sentry address, an auth token created there and an optional account name.
// The next poll checks the token with that server and saves the account as an
// mcp-sentry credential. Every sign-in adds an account; signing in again as
// the same user of the same server replaces that account.
//
// Tokens rather than OAuth, because an OAuth client would have to be
// registered on every Sentry server first.

const (
	// loginLifetime is how long a started sign-in waits for its code.
	loginLifetime = 15 * time.Minute
	// refreshInterval is how often the host checks a token with Sentry, so a
	// revoked token shows on its credential.
	refreshInterval = 24 * time.Hour
	// signInTimeout bounds the Sentry requests of one sign-in or check.
	signInTimeout = 30 * time.Second
	// maxCode caps the code the page sends.
	maxCode = 8 << 10
)

type rpcRequest struct {
	AuthID      string
	FileName    string
	RawJSON     []byte
	StorageJSON []byte
	Host        pluginapi.HostConfigSummary
	State       string
}

func rpc(fn func(rpcRequest) (any, error)) framework.Handler {
	return func(raw []byte) (any, error) {
		var r rpcRequest
		if len(raw) > 0 && json.Unmarshal(raw, &r) != nil {
			return nil, errors.New("invalid plugin request")
		}
		return fn(r)
	}
}

// statusError carries an HTTP status to the host.
type statusError struct {
	status  int
	message string
}

func (e *statusError) Error() string   { return e.message }
func (e *statusError) StatusCode() int { return e.status }

func badRequest(message string) error {
	return &statusError{status: http.StatusBadRequest, message: message}
}

func encode(v any) []byte { b, _ := json.Marshal(v); return b }

// fileName names the credential of a user on a server.
func fileName(a account) string {
	return providerKey + "-" + slug(a.host()) + "-" + slug(a.UserID) + ".json"
}

func slug(s string) string {
	return strings.Trim(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, strings.ToLower(s)), "-")
}

func label(a account) string {
	text := a.User + " (" + a.host() + ")"
	if a.Name != "" {
		return a.Name + ": " + text
	}
	return text
}

func authData(a account, id string) pluginapi.AuthData {
	return pluginapi.AuthData{Provider: providerKey, ID: id, FileName: id, Label: label(a), StorageJSON: encode(a),
		Metadata:   map[string]any{"type": providerKey, "email": label(a)},
		Attributes: map[string]string{"auth_kind": "api_key"}, NextRefreshAfter: now().Add(refreshInterval)}
}

func readStorage(raw []byte) (account, bool) {
	var a account
	if json.Unmarshal(raw, &a) != nil || a.Type != providerKey {
		return a, false
	}
	return a, true
}

func parseAuth(r rpcRequest) (any, error) {
	a, ok := readStorage(r.RawJSON)
	if !ok {
		return pluginapi.AuthParseResponse{Handled: false}, nil
	}
	if a.URL == "" || a.Token == "" {
		return nil, errors.New("a Sentry credential needs a url and a token")
	}
	return pluginapi.AuthParseResponse{Handled: true, Auth: authData(a, r.FileName)}, nil
}

// identity is what GET /api/0/ says about a token.
type identity struct {
	Auth *struct {
		Scopes []string `json:"scopes"`
	} `json:"auth"`
	User *struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Email    string `json:"email"`
		Name     string `json:"name"`
	} `json:"user"`
}

func (i identity) scopes() []string {
	if i.Auth == nil {
		return nil
	}
	return i.Auth.Scopes
}

// requiredScopes are the resources every token has to be able to read.
var requiredScopes = []string{"org", "project", "event"}

func missingScopes(scopes []string) []string {
	have := map[string]bool{}
	for _, s := range scopes {
		have[s] = true
	}
	var missing []string
	for _, r := range requiredScopes {
		if !have[r+":read"] && !have[r+":write"] && !have[r+":admin"] {
			missing = append(missing, r+":read")
		}
	}
	return missing
}

// checkToken asks the server whose token it is and completes a with the
// user. It also follows a server's own redirect from http to https.
func checkToken(ctx context.Context, a account) (account, error) {
	var id identity
	resp, err := a.client().get(ctx, &id, nil)
	var apiErr *apiError
	switch {
	case errors.As(err, &apiErr) && (apiErr.Status == http.StatusUnauthorized || apiErr.Status == http.StatusForbidden):
		return a, &statusError{status: http.StatusUnauthorized, message: a.host() + " rejected the token: " + apiErr.Detail}
	case err != nil:
		return a, &statusError{status: http.StatusBadGateway, message: a.host() + ": " + err.Error()}
	case id.User == nil && id.Auth != nil:
		return a, badRequest("this is an organization token, which can only upload releases; create a personal token instead")
	case id.User == nil || id.User.ID == "":
		return a, &statusError{status: http.StatusBadGateway, message: a.host() + " did not name the token's user; is this the address of a Sentry server?"}
	}
	if missing := missingScopes(id.scopes()); len(missing) > 0 {
		return a, badRequest("the token lacks the permissions " + strings.Join(missing, ", ") + "; create one with at least read access to Organization, Project and Issue & Event")
	}
	if resp.URL != nil && resp.URL.Scheme == "https" {
		a.URL = "https://" + resp.URL.Host
	}
	a.UserID = clip(id.User.ID, 100)
	a.User = clip(firstNonEmpty(id.User.Email, id.User.Username, id.User.Name, id.User.ID), 200)
	return a, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func refreshAuth(r rpcRequest) (any, error) {
	old, ok := readStorage(r.StorageJSON)
	if !ok || old.URL == "" || old.Token == "" {
		return nil, &statusError{status: http.StatusUnauthorized, message: "invalid Sentry credential"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), signInTimeout)
	defer cancel()
	checked, err := checkToken(ctx, old)
	if err != nil {
		return nil, err
	}
	a := authData(checked, r.AuthID)
	return pluginapi.AuthRefreshResponse{Auth: a, NextRefreshAfter: a.NextRefreshAfter}, nil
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

var resourceMu sync.Mutex
var resourceBase = "/v0/resource/plugins/" + pluginID

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("secure random source unavailable")
	}
	return hex.EncodeToString(b)
}

func validState(state string) bool {
	if len(state) != 32 {
		return false
	}
	_, err := hex.DecodeString(state)
	return err == nil
}

func resolveAuthDir(dir string) string {
	if strings.TrimSpace(dir) == "" {
		dir = framework.DefaultAuthDir
	}
	return framework.ResolveAuthDir(dir)
}

func startLogin(r rpcRequest) (any, error) {
	state := randomHex(16)
	session := loginSession{AuthDir: resolveAuthDir(r.Host.AuthDir), Expires: now().Add(loginLifetime)}
	sessionsMu.Lock()
	for key, value := range sessions {
		if now().After(value.Expires) {
			delete(sessions, key)
		}
	}
	sessions[state] = session
	sessionsMu.Unlock()
	resourceMu.Lock()
	page := resourceBase + "/connect"
	resourceMu.Unlock()
	// The state rides in the fragment, which browsers never send to a server.
	return pluginapi.AuthLoginStartResponse{Provider: providerKey,
		URL:   currentConfig().PublicBaseURL + page + "#" + url.Values{"state": {state}}.Encode(),
		State: state, ExpiresAt: session.Expires}, nil
}

// linkRequest is the code the sign-in page sends.
type linkRequest struct {
	Site  string `json:"site"`
	Token string `json:"token"`
	Name  string `json:"name"`
}

func pollLogin(r rpcRequest) (any, error) {
	if !validState(r.State) {
		return nil, errors.New("invalid Sentry sign-in state")
	}
	pollMu.Lock()
	defer pollMu.Unlock()
	sessionsMu.Lock()
	session, ok := sessions[r.State]
	sessionsMu.Unlock()
	if !ok || now().After(session.Expires) {
		return nil, errors.New("the Sentry sign-in expired; start it again")
	}
	callbackPath := filepath.Join(session.AuthDir, ".oauth-"+providerKey+"-"+r.State+".oauth")
	raw, err := os.ReadFile(callbackPath)
	if os.IsNotExist(err) {
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, nil
	}
	if err != nil {
		return nil, errors.New("cannot read the Sentry sign-in")
	}
	// The file holds a token; remove it whatever happens.
	_ = os.Remove(callbackPath)
	sessionsMu.Lock()
	delete(sessions, r.State)
	sessionsMu.Unlock()
	var callback struct{ Code, State, Error string }
	if json.Unmarshal(raw, &callback) != nil || callback.State != r.State {
		return nil, errors.New("invalid Sentry sign-in callback")
	}
	var req linkRequest
	if callback.Error != "" || len(callback.Code) > maxCode || json.Unmarshal([]byte(callback.Code), &req) != nil {
		return nil, errors.New("no usable Sentry sign-in was entered")
	}
	ctx, cancel := context.WithTimeout(context.Background(), signInTimeout)
	defer cancel()
	a, err := linkAccount(ctx, req)
	if err != nil {
		return nil, err
	}
	name := fileName(a)
	if err := host().SaveAuth(name, encode(a)); err != nil {
		return nil, errors.New("cannot save the Sentry credential")
	}
	return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusSuccess, Auth: authData(a, name)}, nil
}

// linkAccount turns a sign-in into a checked account.
func linkAccount(ctx context.Context, req linkRequest) (account, error) {
	site, err := normalizeSite(req.Site)
	if err != nil {
		return account{}, badRequest(err.Error())
	}
	token := strings.TrimSpace(req.Token)
	if token == "" || len(token) > 1024 || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return account{}, badRequest("the Sentry token is missing or malformed")
	}
	return checkToken(ctx, account{Type: providerKey, URL: site, Token: token, Name: clip(req.Name, 60),
		LinkedAt: now().UTC().Format(time.RFC3339)})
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
		Description: "Links a Sentry account (opened by the sign-in)."}}}, nil
}

func handleManagement(raw []byte) (any, error) {
	var req struct{ Method, Path string }
	if json.Unmarshal(raw, &req) != nil {
		return nil, errors.New("invalid management request")
	}
	if req.Method != http.MethodGet || !strings.HasSuffix(req.Path, "/connect") {
		return pluginapi.ManagementResponse{StatusCode: http.StatusNotFound, Headers: http.Header{"Content-Type": {"text/plain"}},
			Body: []byte("Not found")}, nil
	}
	return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: pageHeaders(pageScript), Body: connectPage(currentConfig())}, nil
}
