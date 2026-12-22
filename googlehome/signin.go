package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Linking a Google Home account, as `ghome auth login` does without the
// keychain. The dashboard starts a sign-in (auth.login.start) and opens the
// plugin's sign-in page with the state in the URL fragment. The page sends one
// code to the host's OAuth callback: a JSON object with the account's email
// and a token, either
//
//   - the oauth_token cookie (oauth2_4/...) of a sign-in at
//     accounts.google.com/EmbeddedSetup, which the plugin exchanges for a
//     master token on a new Android id, or
//   - a master token (aas_et/...) with the android_id it was minted for, to
//     move an account from `ghome` or GHOME_MASTER_TOKEN.
//
// The next poll checks the master token by reading the home graph and saves
// the account as an mcp-googlehome credential.

const (
	// loginLifetime is how long a started sign-in waits for its code.
	loginLifetime = 15 * time.Minute
	// refreshInterval is how often the host checks a master token with
	// Google, so a revoked one shows on its credential.
	refreshInterval = 24 * time.Hour
	// maxCode caps the code the page sends.
	maxCode = 8 << 10
)

// now is the clock; tests replace it.
var now = time.Now

type rpcRequest struct {
	AuthID         string
	FileName       string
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

func encode(v any) []byte { b, _ := json.Marshal(v); return b }

// fileName is the credential file of an account.
func fileName(email string) string {
	var out strings.Builder
	for _, r := range strings.ToLower(email) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' {
			out.WriteRune(r)
		} else {
			out.WriteByte('-')
		}
	}
	return providerKey + "-" + out.String() + ".json"
}

func authData(a account, id string) pluginapi.AuthData {
	if id == "" {
		id = fileName(a.Email)
	}
	return pluginapi.AuthData{Provider: providerKey, ID: id, FileName: id, Label: a.Email, StorageJSON: encode(a),
		Metadata:   map[string]any{"type": providerKey, "email": a.Email},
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
	if a.Email == "" || a.MasterToken == "" || a.AndroidID == "" {
		return nil, errors.New("a Google Home credential needs an email, a master_token and an android_id")
	}
	return pluginapi.AuthParseResponse{Handled: true, Auth: authData(a, r.FileName)}, nil
}

// checkLogin runs the library's login and maps its failure to a status.
func checkLogin(req loginRequest) (loginResult, error) {
	req.AuthURL, req.FoyerBase = endpoints.AuthURL, endpoints.FoyerBase
	out, err := ghomeLogin(req)
	var gErr *ghomeError
	if !errors.As(err, &gErr) {
		if err != nil {
			return loginResult{}, &statusError{status: http.StatusInternalServerError, message: "the ghome library failed"}
		}
		return out, nil
	}
	status := http.StatusInternalServerError
	switch gErr.Kind {
	case "usage":
		status = http.StatusBadRequest
	case "auth":
		status = http.StatusUnauthorized
	case "upstream", "not_found":
		status = http.StatusBadGateway
	}
	return loginResult{}, &statusError{status: status, message: "Google Home: " + gErr.Message}
}

func refreshAuth(r rpcRequest) (any, error) {
	old, ok := readStorage(r.StorageJSON)
	if !ok || old.Email == "" || old.MasterToken == "" || old.AndroidID == "" {
		return nil, &statusError{status: http.StatusUnauthorized, message: "invalid Google Home credential"}
	}
	if _, err := checkLogin(loginRequest{Email: old.Email, Token: old.MasterToken, AndroidID: old.AndroidID}); err != nil {
		return nil, err
	}
	a := authData(old, r.AuthID)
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

func newState() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", errors.New("secure random source unavailable")
	}
	return hex.EncodeToString(b), nil
}

var resourceMu sync.Mutex
var resourceBase = "/v0/resource/plugins/" + pluginID

func startLogin(r rpcRequest) (any, error) {
	state, err := newState()
	if err != nil {
		return nil, err
	}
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
	return pluginapi.AuthLoginStartResponse{Provider: providerKey, URL: currentConfig().PublicBaseURL + page + "#state=" + state,
		State: state, ExpiresAt: session.Expires}, nil
}

// signInCode is what the sign-in page sends as the code.
type signInCode struct {
	Email     string `json:"email"`
	Token     string `json:"token"`
	AndroidID string `json:"android_id"`
}

func pollLogin(r rpcRequest) (any, error) {
	if !validState(r.State) {
		return nil, errors.New("invalid Google Home sign-in state")
	}
	pollMu.Lock()
	defer pollMu.Unlock()
	sessionsMu.Lock()
	session, ok := sessions[r.State]
	sessionsMu.Unlock()
	if !ok || now().After(session.Expires) {
		return nil, errors.New("Google Home sign-in expired; start it again")
	}
	callbackPath := filepath.Join(session.AuthDir, ".oauth-"+providerKey+"-"+r.State+".oauth")
	raw, err := os.ReadFile(callbackPath)
	if os.IsNotExist(err) {
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, nil
	}
	if err != nil {
		return nil, errors.New("cannot read the Google Home sign-in")
	}
	// The token is in the file; remove it whatever happens next.
	_ = os.Remove(callbackPath)
	sessionsMu.Lock()
	delete(sessions, r.State)
	sessionsMu.Unlock()
	var callback struct{ Code, State, Error string }
	if json.Unmarshal(raw, &callback) != nil || callback.State != r.State {
		return nil, errors.New("invalid Google Home callback")
	}
	var code signInCode
	if callback.Error != "" || len(callback.Code) > maxCode || json.Unmarshal([]byte(callback.Code), &code) != nil {
		return nil, &statusError{status: http.StatusBadRequest, message: "no usable Google Home sign-in was entered"}
	}
	out, err := checkLogin(loginRequest{Email: strings.TrimSpace(code.Email), Token: strings.TrimSpace(code.Token),
		AndroidID: strings.TrimSpace(code.AndroidID)})
	if err != nil {
		return nil, err
	}
	a := account{Type: providerKey, Email: out.Account.Email, MasterToken: out.Account.MasterToken,
		AndroidID: out.Account.AndroidID, LinkedAt: now().UTC().Format(time.RFC3339)}
	name := fileName(a.Email)
	if err := host().SaveAuth(name, encode(a)); err != nil {
		return nil, errors.New("cannot save the Google Home credential")
	}
	return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusSuccess, Auth: authData(a, name)}, nil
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
		Description: "Links a Google Home account (opened by the sign-in)."}}}, nil
}

func handleManagement(raw []byte) (any, error) {
	var req struct{ Method, Path string }
	if json.Unmarshal(raw, &req) != nil {
		return nil, fmt.Errorf("invalid management request")
	}
	if req.Method != http.MethodGet || !strings.HasSuffix(req.Path, "/connect") {
		return pluginapi.ManagementResponse{StatusCode: http.StatusNotFound, Headers: http.Header{"Content-Type": {"text/plain"}},
			Body: []byte("Not found")}, nil
	}
	body, script := connectPage()
	return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: pageHeaders(script), Body: body}, nil
}
