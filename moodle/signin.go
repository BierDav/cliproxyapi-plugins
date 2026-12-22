package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Linking a Moodle account. The dashboard starts a sign-in (auth.login.start)
// and opens the plugin's sign-in page with the state in the URL fragment. The
// page sends one code to the host's OAuth callback: a JSON object with the
// Moodle address and one of
//
//   - callback_url: the moodlemobile://token=... link of a single sign-on
//     through the site's mobile launch page, signed with this sign-in's
//     passport;
//   - username and password, for sites with Moodle logins (the password is
//     only used to request a token, never stored);
//   - token: a web service token for the Moodle mobile web service.
//
// The next poll checks the token with Moodle and saves the account as an
// mcp-moodle credential.

const (
	// loginLifetime is how long a started sign-in waits for its code.
	loginLifetime = 15 * time.Minute
	// refreshInterval is how often the host checks a token with Moodle, so a
	// revoked token shows on its credential.
	refreshInterval = 24 * time.Hour
	// signInTimeout bounds the Moodle requests of one sign-in or check.
	signInTimeout = 30 * time.Second
	// maxCode caps the code the page sends.
	maxCode = 8 << 10
)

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

// fileName names the credential of a Moodle user on a site.
func fileName(siteURL string, userID int) string {
	host := siteURL
	if u, err := url.Parse(siteURL); err == nil && u.Host != "" {
		host = u.Host + u.Path
	}
	var out strings.Builder
	for _, r := range strings.ToLower(host) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			out.WriteRune(r)
		} else {
			out.WriteByte('-')
		}
	}
	return providerKey + "-" + strings.Trim(out.String(), "-") + "-" + strconv.Itoa(userID) + ".json"
}

func label(a account) string {
	host := a.URL
	if u, err := url.Parse(a.URL); err == nil && u.Host != "" {
		host = u.Host
	}
	if a.FullName == "" {
		return host
	}
	return a.FullName + " (" + host + ")"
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
		return nil, errors.New("a Moodle credential needs a url and a token")
	}
	return pluginapi.AuthParseResponse{Handled: true, Auth: authData(a, r.FileName)}, nil
}

// checkToken asks Moodle whose token it is.
func checkToken(ctx context.Context, siteURL, token string) (siteInfo, error) {
	info, err := newSite(siteURL, token).siteInfo(ctx)
	var mErr *moodleError
	switch {
	case errors.As(err, &mErr):
		return siteInfo{}, &statusError{status: http.StatusUnauthorized, message: "Moodle rejected the token: " + cleanText(mErr.Message, maxErrorText)}
	case err != nil:
		return siteInfo{}, &statusError{status: http.StatusBadGateway, message: "Moodle could not be reached: " + cleanText(err.Error(), maxErrorText)}
	case info.UserID == 0:
		return siteInfo{}, &statusError{status: http.StatusBadGateway, message: "Moodle did not name the token's user"}
	}
	return info, nil
}

func refreshAuth(r rpcRequest) (any, error) {
	old, ok := readStorage(r.StorageJSON)
	if !ok || old.URL == "" || old.Token == "" {
		return nil, &statusError{status: http.StatusUnauthorized, message: "invalid Moodle credential"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), signInTimeout)
	defer cancel()
	info, err := checkToken(ctx, old.URL, old.Token)
	if err != nil {
		return nil, err
	}
	if fullName := cleanText(info.FullName, 200); fullName != "" {
		old.FullName = fullName
	}
	a := authData(old, r.AuthID)
	return pluginapi.AuthRefreshResponse{Auth: a, NextRefreshAfter: a.NextRefreshAfter}, nil
}

// --- Sign-in ---------------------------------------------------------------

type loginSession struct {
	AuthDir  string
	Passport string
	Expires  time.Time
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
	session := loginSession{AuthDir: resolveAuthDir(r.Host.AuthDir), Passport: randomHex(16), Expires: now().Add(loginLifetime)}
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
	// The state and passport ride in the fragment, which browsers never send
	// to a server. The page puts the passport into the Moodle launch URL.
	fragment := url.Values{"state": {state}, "passport": {session.Passport}}.Encode()
	return pluginapi.AuthLoginStartResponse{Provider: providerKey, URL: currentConfig().PublicBaseURL + page + "#" + fragment,
		State: state, ExpiresAt: session.Expires}, nil
}

// linkRequest is the code the sign-in page sends.
type linkRequest struct {
	Site        string `json:"site"`
	CallbackURL string `json:"callback_url"`
	Token       string `json:"token"`
	Username    string `json:"username"`
	Password    string `json:"password"`
}

func pollLogin(r rpcRequest) (any, error) {
	if !validState(r.State) {
		return nil, errors.New("invalid Moodle sign-in state")
	}
	pollMu.Lock()
	defer pollMu.Unlock()
	sessionsMu.Lock()
	session, ok := sessions[r.State]
	sessionsMu.Unlock()
	if !ok || now().After(session.Expires) {
		return nil, errors.New("the Moodle sign-in expired; start it again")
	}
	callbackPath := filepath.Join(session.AuthDir, ".oauth-"+providerKey+"-"+r.State+".oauth")
	raw, err := os.ReadFile(callbackPath)
	if os.IsNotExist(err) {
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, nil
	}
	if err != nil {
		return nil, errors.New("cannot read the Moodle sign-in")
	}
	// The file may hold a token or a password; remove it whatever happens.
	_ = os.Remove(callbackPath)
	sessionsMu.Lock()
	delete(sessions, r.State)
	sessionsMu.Unlock()
	var callback struct{ Code, State, Error string }
	if json.Unmarshal(raw, &callback) != nil || callback.State != r.State {
		return nil, errors.New("invalid Moodle sign-in callback")
	}
	if callback.Error != "" || callback.Code == "" || len(callback.Code) > maxCode {
		return nil, errors.New("no usable Moodle sign-in was entered")
	}
	var req linkRequest
	if json.Unmarshal([]byte(callback.Code), &req) != nil {
		return nil, errors.New("no usable Moodle sign-in was entered")
	}
	ctx, cancel := context.WithTimeout(context.Background(), signInTimeout)
	defer cancel()
	a, userID, err := link(ctx, req, session.Passport)
	if err != nil {
		return nil, err
	}
	name := fileName(a.URL, userID)
	if err := host().SaveAuth(name, encode(a)); err != nil {
		return nil, errors.New("cannot save the Moodle credential")
	}
	return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusSuccess, Auth: authData(a, name)}, nil
}

func badRequest(format string, args ...any) error {
	return &statusError{status: http.StatusBadRequest, message: fmt.Sprintf(format, args...)}
}

// link turns a sign-in into a checked account.
func link(ctx context.Context, req linkRequest, passport string) (account, int, error) {
	siteURL, err := normalizeSite(req.Site)
	if err != nil {
		return account{}, 0, badRequest("%s", err.Error())
	}
	token := strings.TrimSpace(req.Token)
	switch {
	case strings.TrimSpace(req.CallbackURL) != "":
		conf, errConf := publicConfig(ctx, siteURL)
		if errConf != nil {
			return account{}, 0, errConf
		}
		if token, err = tokenFromCallback(req.CallbackURL, conf.WWWRoot, passport); err != nil {
			return account{}, 0, err
		}
	case token == "" && req.Username != "":
		if token, err = passwordToken(ctx, siteURL, req.Username, req.Password); err != nil {
			return account{}, 0, err
		}
	case token == "":
		return account{}, 0, badRequest("send the sign-in link, a token, or a username and password")
	}
	if len(token) > 512 || strings.ContainsAny(token, " \t\r\n") {
		return account{}, 0, badRequest("the Moodle token is malformed")
	}
	info, err := checkToken(ctx, siteURL, token)
	if err != nil {
		return account{}, 0, err
	}
	return account{Type: providerKey, URL: siteURL, Token: token, FullName: cleanText(info.FullName, 200),
		LinkedAt: now().UTC().Format(time.RFC3339)}, info.UserID, nil
}

// siteConfig is the part of tool_mobile_get_public_config the sign-in uses.
type siteConfig struct {
	TypeOfLogin int    `json:"typeoflogin"`
	LaunchURL   string `json:"launchurl"`
	WWWRoot     string `json:"httpswwwroot"`
	SiteName    string `json:"sitename"`
}

// postJSON sends a sign-in request to siteURL and decodes its JSON answer.
func postJSON(ctx context.Context, target, contentType string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	data, err := (&site{client: httpClient}).do(req)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return errors.New("unexpected answer")
	}
	return nil
}

func publicConfig(ctx context.Context, siteURL string) (siteConfig, error) {
	var resp []struct {
		Error bool       `json:"error"`
		Data  siteConfig `json:"data"`
	}
	body := encode([]map[string]any{{"index": 0, "methodname": "tool_mobile_get_public_config", "args": map[string]any{}}})
	if err := postJSON(ctx, siteURL+"/lib/ajax/service-nologin.php?info=tool_mobile_get_public_config", "application/json", body, &resp); err != nil {
		return siteConfig{}, &statusError{status: http.StatusBadGateway, message: "cannot read the Moodle site configuration: " + cleanText(err.Error(), maxErrorText)}
	}
	if len(resp) == 0 || resp[0].Error || resp[0].Data.WWWRoot == "" {
		return siteConfig{}, badRequest("the Moodle site does not allow the mobile app")
	}
	return resp[0].Data, nil
}

// passwordToken requests a token for the Moodle mobile web service with a
// username and password.
func passwordToken(ctx context.Context, siteURL, username, password string) (string, error) {
	var resp struct {
		Token string `json:"token"`
		Error string `json:"error"`
	}
	form := url.Values{"username": {username}, "password": {password}, "service": {"moodle_mobile_app"}}
	if err := postJSON(ctx, siteURL+"/login/token.php", "application/x-www-form-urlencoded", []byte(form.Encode()), &resp); err != nil {
		return "", &statusError{status: http.StatusBadGateway, message: "cannot request a Moodle token: " + cleanText(err.Error(), maxErrorText)}
	}
	if resp.Token == "" {
		return "", badRequest("Moodle refused the sign-in: %s", cleanText(resp.Error, maxErrorText))
	}
	return resp.Token, nil
}

// tokenFromCallback decodes moodlemobile://token=<base64> as the Moodle app
// does: "<md5(wwwroot+passport)>:::<token>[:::<private token>]". The
// signature proves the link comes from this sign-in.
func tokenFromCallback(callback, wwwroot, passport string) (string, error) {
	_, encoded, found := strings.Cut(strings.TrimSpace(callback), "token=")
	if !found {
		return "", badRequest("the sign-in link has no token")
	}
	encoded = strings.TrimRight(strings.SplitN(encoded, "&", 2)[0], "/")
	if unescaped, err := url.QueryUnescape(encoded); err == nil {
		encoded = unescaped
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		if raw, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(encoded, "=")); err != nil {
			return "", badRequest("the sign-in link's token is not valid base64")
		}
	}
	parts := strings.Split(string(raw), ":::")
	if len(parts) < 2 || parts[1] == "" {
		return "", badRequest("the sign-in link's token is malformed")
	}
	sum := md5.Sum([]byte(strings.TrimRight(wwwroot, "/") + passport))
	if parts[0] != hex.EncodeToString(sum[:]) {
		// Some sites sign with the wwwroot including a trailing slash.
		alt := md5.Sum([]byte(wwwroot + passport))
		if parts[0] != hex.EncodeToString(alt[:]) {
			return "", badRequest("the sign-in link does not belong to this sign-in; start it again")
		}
	}
	return parts[1], nil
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
		Description: "Links a Moodle account (opened by the sign-in)."}}}, nil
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
