package main

// Linking a Matrix account (port of the gateway's Matrix linking in
// CLIProxyAPI internal/mcpgateway/linking.go):
//
//  1. The dashboard starts a sign-in (auth.login.start). The plugin picks the
//     device the login binds to: the configured device_id, else the device
//     of the account already linked on that homeserver, else a new one. It
//     answers with its sign-in page, which offers an optional recovery key
//     field and sends the browser through the homeserver's SSO login
//     (/_matrix/client/v3/login/sso/redirect; with Matrix Authentication
//     Service that is a compatibility login).
//  2. The homeserver returns to the page with a login token. The page posts
//     it, with the recovery key if one was entered, to the host's OAuth
//     callback as the code.
//  3. The poll (auth.login.poll) exchanges the login token at
//     /_matrix/client/v3/login for an access token bound to that device and
//     saves the credential mcp-matrix-<user>.json. It then starts the
//     account's client (sync, key upload) and, with a recovery key, imports
//     the cross-signing and key backup keys, as matrix-mcp's /setup did. The
//     page shows the progress.
//
// Relinking keeps the device, so its E2EE keys stay valid. The previous
// session is logged out only when it was on another device: logging out the
// device the new login uses would delete it, keys included.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// loginLifetime is how long a started sign-in waits, and how long its page
// can show the result.
const loginLifetime = 15 * time.Minute

// refreshInterval is how often the host checks a token with the homeserver,
// so a revoked one shows on its credential.
const refreshInterval = 12 * time.Hour

const deviceDisplayName = "matrix-mcp (CLIProxyAPI MCP gateway)"

// Like matrix-mcp's device ids: no 0/1/I/O.
const deviceAlphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"

// loginSession is one started sign-in.
type loginSession struct {
	AuthDir    string
	Homeserver string
	DeviceID   string
	Expires    time.Time
	// After the poll: the linked account and the E2EE setup's progress.
	UserID   string
	Setup    string
	SetupMsg string
}

var (
	sessionsMu sync.Mutex
	sessions   = map[string]*loginSession{}
	// pollMu keeps two polls of one sign-in from linking it twice.
	pollMu sync.Mutex
)

var (
	resourceMu   sync.Mutex
	resourceBase = "/v0/resource/plugins/" + pluginID
)

func currentResourceBase() string {
	resourceMu.Lock()
	defer resourceMu.Unlock()
	return resourceBase
}

func newState() string {
	b := make([]byte, 16)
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

func newDeviceID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic("secure random source unavailable")
	}
	out := []byte("MATRIXMCP-")
	for _, v := range b {
		out = append(out, deviceAlphabet[int(v)%len(deviceAlphabet)])
	}
	return string(out)
}

func resolveAuthDir(dir string) string {
	if strings.TrimSpace(dir) == "" {
		dir = framework.DefaultAuthDir
	}
	return framework.ResolveAuthDir(dir)
}

func encode(v any) []byte { b, _ := json.Marshal(v); return b }

// fileName is the credential file of a user id.
func fileName(userID string) string {
	var out strings.Builder
	for _, r := range strings.ToLower(strings.TrimPrefix(userID, "@")) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '_' {
			out.WriteRune(r)
		} else {
			out.WriteByte('-')
		}
	}
	return providerKey + "-" + out.String() + ".json"
}

func authData(a matrixAccount, id string) pluginapi.AuthData {
	if id == "" {
		id = fileName(a.UserID)
	}
	return pluginapi.AuthData{Provider: providerKey, ID: id, FileName: id, Label: a.UserID, StorageJSON: encode(a),
		Metadata:         map[string]any{"type": providerKey, "email": a.UserID, "user_id": a.UserID, "device_id": a.DeviceID, "homeserver": a.Homeserver},
		Attributes:       map[string]string{"auth_kind": "oauth"},
		NextRefreshAfter: time.Now().Add(refreshInterval)}
}

func readAccount(raw []byte) (matrixAccount, bool) {
	var a matrixAccount
	if json.Unmarshal(raw, &a) != nil || a.Type != providerKey {
		return a, false
	}
	return a, true
}

// statusError carries an HTTP status to the host without upstream bodies.
type statusError struct {
	status  int
	message string
}

func (e *statusError) Error() string   { return e.message }
func (e *statusError) StatusCode() int { return e.status }

// matrixJSON makes one client API request through the host.
func matrixJSON(callback, method, target, token string, body any, out any) error {
	headers := http.Header{"Accept": {"application/json"}, "User-Agent": {pluginID}}
	var data []byte
	if body != nil {
		data = encode(body)
		headers.Set("Content-Type", "application/json")
	}
	if token != "" {
		headers.Set("Authorization", "Bearer "+token)
	}
	resp, err := host().Do(context.Background(), callback, framework.HTTPRequest{Method: method, URL: target, Headers: headers, Body: data})
	if err != nil {
		return &statusError{status: http.StatusBadGateway, message: "the homeserver could not be reached"}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var failure struct {
			Errcode string `json:"errcode"`
			Error   string `json:"error"`
		}
		_ = json.Unmarshal(resp.Body, &failure)
		status := http.StatusBadGateway
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			status = http.StatusUnauthorized
		}
		msg := fmt.Sprintf("the homeserver answered %d", resp.StatusCode)
		if failure.Errcode != "" {
			msg += " " + failure.Errcode
		}
		if failure.Error != "" {
			msg += ": " + failure.Error
		}
		return &statusError{status: status, message: msg}
	}
	if out != nil && json.Unmarshal(resp.Body, out) != nil {
		return &statusError{status: http.StatusBadGateway, message: "the homeserver sent an invalid answer"}
	}
	return nil
}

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
			return nil, fmt.Errorf("invalid plugin request")
		}
		return fn(r)
	}
}

// loginDevice picks the device a sign-in at homeserver binds to.
func loginDevice(cfg pluginConfig, homeserver string) string {
	if cfg.DeviceID != "" {
		return cfg.DeviceID
	}
	if accounts, err := listAccounts(); err == nil {
		var onServer []matrixAccount
		for _, a := range accounts {
			if strings.TrimRight(a.Homeserver, "/") == homeserver && (cfg.UserID == "" || a.UserID == cfg.UserID) {
				onServer = append(onServer, a)
			}
		}
		if len(onServer) == 1 {
			return onServer[0].DeviceID
		}
	}
	return newDeviceID()
}

func startLogin(r rpcRequest) (any, error) {
	cfg := currentConfig()
	if cfg.Homeserver == "" {
		return nil, &statusError{status: http.StatusBadRequest, message: "set the Matrix homeserver in the plugin configuration first"}
	}
	state := newState()
	session := &loginSession{AuthDir: resolveAuthDir(r.Host.AuthDir), Homeserver: cfg.Homeserver,
		DeviceID: loginDevice(cfg, cfg.Homeserver), Expires: time.Now().Add(loginLifetime)}
	sessionsMu.Lock()
	for key, value := range sessions {
		if time.Now().After(value.Expires) {
			delete(sessions, key)
		}
	}
	sessions[state] = session
	sessionsMu.Unlock()
	// The state rides in the fragment, which browsers never send to a server.
	return pluginapi.AuthLoginStartResponse{Provider: providerKey, URL: cfg.PublicBaseURL + currentResourceBase() + "/connect#state=" + state,
		State: state, ExpiresAt: session.Expires}, nil
}

// callbackCode is what the sign-in page posts as the OAuth code.
type callbackCode struct {
	LoginToken  string `json:"login_token"`
	RecoveryKey string `json:"recovery_key"`
}

func parseCode(code string) callbackCode {
	code = strings.TrimSpace(code)
	var parsed callbackCode
	if strings.HasPrefix(code, "{") && json.Unmarshal([]byte(code), &parsed) == nil {
		return parsed
	}
	return callbackCode{LoginToken: code}
}

func pollLogin(r rpcRequest) (any, error) {
	if !validState(r.State) {
		return nil, fmt.Errorf("invalid Matrix sign-in state")
	}
	pollMu.Lock()
	defer pollMu.Unlock()
	sessionsMu.Lock()
	session, ok := sessions[r.State]
	var s loginSession
	if ok {
		s = *session
	}
	sessionsMu.Unlock()
	if !ok || time.Now().After(s.Expires) {
		return nil, fmt.Errorf("Matrix sign-in expired; start it again")
	}
	if s.UserID != "" {
		return nil, fmt.Errorf("this Matrix sign-in is already complete")
	}
	callbackPath := filepath.Join(s.AuthDir, ".oauth-"+providerKey+"-"+r.State+".oauth")
	raw, err := os.ReadFile(callbackPath)
	if os.IsNotExist(err) {
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the Matrix sign-in callback")
	}
	// The login token (and maybe a recovery key) is in the file; remove it
	// whatever happens next.
	_ = os.Remove(callbackPath)
	var callback struct{ Code, State, Error string }
	if json.Unmarshal(raw, &callback) != nil || callback.State != r.State {
		return nil, fmt.Errorf("invalid Matrix sign-in callback")
	}
	if callback.Error != "" {
		return nil, fmt.Errorf("the Matrix sign-in failed: %s", callback.Error)
	}
	code := parseCode(callback.Code)
	if code.LoginToken == "" || len(code.LoginToken) > 1024 {
		return nil, fmt.Errorf("the homeserver sent no login token")
	}
	account, err := exchangeLoginToken(r.HostCallbackID, s, code.LoginToken)
	if err != nil {
		return nil, err
	}
	name := fileName(account.UserID)
	if err := host().SaveAuth(name, encode(account)); err != nil {
		return nil, fmt.Errorf("cannot save the Matrix credential")
	}
	setup := "starting"
	if code.RecoveryKey != "" {
		setup = "recovering"
	}
	sessionsMu.Lock()
	if live, ok := sessions[r.State]; ok {
		live.UserID, live.DeviceID, live.Setup = account.UserID, account.DeviceID, setup
	}
	sessionsMu.Unlock()
	go setUp(r.State, account, code.RecoveryKey)
	return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusSuccess, Auth: authData(account, name)}, nil
}

// exchangeLoginToken logs in with the SSO login token on the session's
// device and logs out the previous session of that user when it was on
// another device.
func exchangeLoginToken(callback string, s loginSession, loginToken string) (matrixAccount, error) {
	var login struct {
		AccessToken string `json:"access_token"`
		UserID      string `json:"user_id"`
		DeviceID    string `json:"device_id"`
	}
	body := map[string]any{"type": "m.login.token", "token": loginToken, "device_id": s.DeviceID,
		"initial_device_display_name": deviceDisplayName}
	if err := matrixJSON(callback, http.MethodPost, s.Homeserver+"/_matrix/client/v3/login", "", body, &login); err != nil {
		return matrixAccount{}, fmt.Errorf("log in to the homeserver: %w", err)
	}
	if login.AccessToken == "" || login.UserID == "" {
		return matrixAccount{}, fmt.Errorf("the homeserver returned no access token")
	}
	if login.DeviceID == "" {
		login.DeviceID = s.DeviceID
	}
	if login.DeviceID != s.DeviceID {
		host().Log(callback, "warn", "the homeserver assigned another Matrix device than requested",
			map[string]any{"requested": s.DeviceID, "assigned": login.DeviceID})
	}
	if accounts, err := listAccounts(); err == nil {
		for _, previous := range accounts {
			if previous.UserID == login.UserID && previous.DeviceID != login.DeviceID && previous.AccessToken != login.AccessToken {
				if err := matrixJSON(callback, http.MethodPost, strings.TrimRight(previous.Homeserver, "/")+"/_matrix/client/v3/logout",
					previous.AccessToken, map[string]any{}, nil); err != nil {
					host().Log(callback, "debug", "Matrix logout of the previous session failed", map[string]any{"error": err.Error()})
				}
			}
		}
	}
	return matrixAccount{Type: providerKey, Homeserver: s.Homeserver, UserID: login.UserID, DeviceID: login.DeviceID,
		AccessToken: login.AccessToken, LinkedAt: time.Now().UTC().Format(time.RFC3339)}, nil
}

// setUp starts the new account's client and, with a recovery key, unlocks
// its encrypted rooms. The sign-in page shows the outcome.
func setUp(state string, account matrixAccount, recoveryKey string) {
	report := func(step, msg string) {
		sessionsMu.Lock()
		if live, ok := sessions[state]; ok {
			live.Setup, live.SetupMsg = step, msg
		}
		sessionsMu.Unlock()
	}
	acct, settings, err := engineFor(account)
	if err == nil {
		err = eng.Warm(acct, settings)
	}
	if err != nil {
		report("failed", err.Error())
		return
	}
	if recoveryKey == "" {
		report("done", "")
		return
	}
	raw, err := eng.Recover(acct, settings, recoveryKey)
	if err != nil {
		report("failed", err.Error())
		return
	}
	var outcome struct {
		CrossSigned bool `json:"cross_signed"`
		KeyBackup   bool `json:"key_backup_enabled"`
	}
	_ = json.Unmarshal(raw, &outcome)
	msg := "The device is cross-signed; room keys are being restored from key backup."
	if !outcome.CrossSigned {
		msg = "The recovery key was accepted, but the device does not show as cross-signed yet; check verify_status later."
	}
	report("done", msg)
}

// sessionStatus is what the sign-in page may learn about its sign-in: no
// secrets.
func sessionStatus(state string) (map[string]any, bool) {
	if !validState(state) {
		return nil, false
	}
	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	s, ok := sessions[state]
	if !ok || time.Now().After(s.Expires) {
		return nil, false
	}
	return map[string]any{"homeserver": s.Homeserver, "device_id": s.DeviceID, "user_id": s.UserID,
		"setup": s.Setup, "message": s.SetupMsg}, true
}

func refreshAuth(r rpcRequest) (any, error) {
	old, ok := readAccount(r.StorageJSON)
	if !ok || !old.usable() {
		return nil, &statusError{status: http.StatusUnauthorized, message: "invalid Matrix credential"}
	}
	var whoami struct {
		UserID string `json:"user_id"`
	}
	if err := matrixJSON(r.HostCallbackID, http.MethodGet, strings.TrimRight(old.Homeserver, "/")+"/_matrix/client/v3/account/whoami",
		old.AccessToken, nil, &whoami); err != nil {
		return nil, err
	}
	if whoami.UserID != old.UserID {
		return nil, &statusError{status: http.StatusUnauthorized,
			message: fmt.Sprintf("the token now belongs to %s, not %s; sign in again", whoami.UserID, old.UserID)}
	}
	a := authData(old, r.AuthID)
	return pluginapi.AuthRefreshResponse{Auth: a, NextRefreshAfter: a.NextRefreshAfter}, nil
}

// --- Management resources ----------------------------------------------------

func registerManagement(raw []byte) (any, error) {
	var req struct{ ResourceBasePath string }
	if json.Unmarshal(raw, &req) == nil && strings.HasPrefix(req.ResourceBasePath, "/") {
		resourceMu.Lock()
		resourceBase = strings.TrimRight(req.ResourceBasePath, "/")
		resourceMu.Unlock()
	}
	// No menu entries: the pages only make sense inside a sign-in.
	type resource struct{ Path, Description string }
	return map[string]any{"Routes": []any{}, "Resources": []resource{
		{Path: "/connect", Description: "Links a Matrix account through the homeserver's sign-in and unlocks its encrypted rooms (opened by the sign-in)."},
		{Path: "/connect/status", Description: "Progress of a Matrix sign-in, for its page."},
	}}, nil
}

func textResponse(status int, text string) pluginapi.ManagementResponse {
	return pluginapi.ManagementResponse{StatusCode: status, Headers: http.Header{"Content-Type": {"text/plain; charset=utf-8"}}, Body: []byte(text)}
}

func handleManagement(raw []byte) (any, error) {
	var req struct {
		Method, Path string
		Query        url.Values
	}
	if json.Unmarshal(raw, &req) != nil {
		return nil, fmt.Errorf("invalid management request")
	}
	if req.Method != http.MethodGet {
		return textResponse(http.StatusMethodNotAllowed, "Method not allowed"), nil
	}
	switch {
	case strings.HasSuffix(req.Path, "/connect/status"):
		status, ok := sessionStatus(req.Query.Get("state"))
		if !ok {
			return pluginapi.ManagementResponse{StatusCode: http.StatusNotFound, Headers: jsonHeaders(), Body: encode(map[string]string{"error": "unknown or expired sign-in"})}, nil
		}
		return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: jsonHeaders(), Body: encode(status)}, nil
	case strings.HasSuffix(req.Path, "/connect"):
		body, script := connectPage(currentConfig())
		return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: pageHeaders(script), Body: body}, nil
	}
	return textResponse(http.StatusNotFound, "Not found"), nil
}

func jsonHeaders() http.Header {
	return http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}, "X-Content-Type-Options": {"nosniff"}}
}

func registerLinking(p *framework.Plugin) {
	p.Handle(pluginabi.MethodAuthParse, rpc(func(r rpcRequest) (any, error) {
		a, ok := readAccount(r.RawJSON)
		if !ok {
			return pluginapi.AuthParseResponse{Handled: false}, nil
		}
		if !a.usable() {
			return nil, fmt.Errorf("a Matrix credential needs homeserver, user_id, device_id and access_token")
		}
		return pluginapi.AuthParseResponse{Handled: true, Auth: authData(a, r.FileName)}, nil
	}))
	p.Handle(pluginabi.MethodAuthRefresh, rpc(refreshAuth))
	p.Handle(pluginabi.MethodAuthLoginStart, rpc(startLogin))
	p.Handle(pluginabi.MethodAuthLoginPoll, rpc(pollLogin))
	p.Handle(pluginabi.MethodManagementRegister, registerManagement)
	p.Handle(pluginabi.MethodManagementHandle, handleManagement)
}
