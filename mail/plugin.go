// Package main is the mail plugin: an MCP server, served through the host's
// MCP gateway as "mail", for IMAP and JMAP mailboxes (package mailbox, a Go
// port of mailbox-mcp). Each mailbox is a host credential of type
// mcp-mailbox, linked from the dashboard with the plugin's sign-in page,
// which checks the credentials before it saves them.
//
// It needs a host with the "plugin-mcp" fork patch for the tools; other hosts
// load it but never expose them.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/abi"
	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/BierDav/cliproxyapi-plugins/mail/mailbox"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const pluginVersion = "0.1.0"

// providerKey is the credential type and auth provider of a mailbox.
const providerKey = mailbox.CredentialType
const pluginID = "cliproxyapi-mail"

// loginLifetime is how long a started sign-in waits for its form.
const loginLifetime = 15 * time.Minute

var server = mcpserver.New(mcpserver.Info{
	Name:        "mail",
	Title:       "Mail",
	Description: "Read, search, organize and send mail of the IMAP and JMAP mailboxes linked on the dashboard.",
})

// hostCall reaches the host; tests replace it.
var hostCall framework.Caller = abi.Call

func host() framework.Host { return framework.Host{Call: hostCall} }

// mailboxOptions are the options of the current configuration without
// accounts; tests set the TLS fields.
var mailboxOptions = func(cfg pluginConfig) mailbox.Options {
	return mailbox.Options{StateDir: cfg.StateDir, DownloadDir: cfg.DownloadDir, AttachmentDirs: cfg.AttachmentDirs,
		MaxInlineBytes: cfg.MaxInlineBytes, Version: pluginVersion}
}

var plugin = newPlugin()

func init() { abi.Serve(plugin) }

func main() {}

const logoSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect width="64" height="64" rx="14" fill="#2563eb"/><path d="M14 20h36v24H14z" fill="none" stroke="#fff" stroke-width="4" stroke-linejoin="round"/><path d="M14 20l18 14 18-14" fill="none" stroke="#fff" stroke-width="4" stroke-linejoin="round"/></svg>`

// pluginConfig mirrors plugins.configs.cliproxyapi-mail.
type pluginConfig struct {
	StateDir       string
	DownloadDir    string
	AttachmentDirs []string
	MaxInlineBytes int64
	PublicBaseURL  string
}

func defaultStateDir() string {
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "cliproxyapi-mail")
	}
	return filepath.Join(os.TempDir(), "cliproxyapi-mail", "state")
}

func defaultDownloadDir() string { return filepath.Join(os.TempDir(), "cliproxyapi-mail", "downloads") }

func parseConfig(configYAML []byte) (pluginConfig, error) {
	var doc struct {
		StateDir       string   `yaml:"state_dir"`
		DownloadDir    string   `yaml:"download_dir"`
		AttachmentDirs string   `yaml:"attachment_dirs"`
		MaxInlineMB    *float64 `yaml:"max_inline_mb"`
		PublicBaseURL  string   `yaml:"public_base_url"`
	}
	if err := yaml.Unmarshal(configYAML, &doc); err != nil {
		return pluginConfig{}, fmt.Errorf("invalid mail configuration: %w", err)
	}
	cfg := pluginConfig{
		StateDir:       strings.TrimSpace(doc.StateDir),
		DownloadDir:    strings.TrimSpace(doc.DownloadDir),
		MaxInlineBytes: 8 << 20,
		PublicBaseURL:  strings.TrimRight(strings.TrimSpace(doc.PublicBaseURL), "/"),
	}
	if cfg.StateDir == "" {
		cfg.StateDir = defaultStateDir()
	}
	if cfg.DownloadDir == "" {
		cfg.DownloadDir = defaultDownloadDir()
	}
	for _, dir := range []string{cfg.StateDir, cfg.DownloadDir} {
		if !filepath.IsAbs(dir) {
			return pluginConfig{}, fmt.Errorf("mail state_dir and download_dir must be absolute paths")
		}
	}
	for _, dir := range strings.Split(doc.AttachmentDirs, ",") {
		if dir = strings.TrimSpace(dir); dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) {
			return pluginConfig{}, fmt.Errorf("mail attachment_dirs must be absolute paths: %q", dir)
		}
		cfg.AttachmentDirs = append(cfg.AttachmentDirs, dir)
	}
	if doc.MaxInlineMB != nil {
		if *doc.MaxInlineMB < 0 {
			cfg.MaxInlineBytes = -1
		} else {
			cfg.MaxInlineBytes = int64(*doc.MaxInlineMB * (1 << 20))
		}
	}
	if cfg.PublicBaseURL != "" && !strings.HasPrefix(cfg.PublicBaseURL, "https://") && !strings.HasPrefix(cfg.PublicBaseURL, "http://") {
		return pluginConfig{}, fmt.Errorf("invalid mail public_base_url")
	}
	return cfg, nil
}

var configMu sync.Mutex
var config pluginConfig

func currentConfig() pluginConfig {
	configMu.Lock()
	defer configMu.Unlock()
	return config
}

// linkedAccounts reads the mcp-mailbox credentials from the host.
func linkedAccounts(context.Context) ([]mailbox.Account, error) {
	list, _, err := framework.Accounts[mailbox.Account](host(), providerKey)
	if err != nil {
		return nil, err
	}
	out := make([]mailbox.Account, 0, len(list))
	for _, a := range list {
		out = append(out, a.Data)
	}
	return out, nil
}

// configure builds the MCP server for a configuration and swaps it in.
func configure(configYAML []byte) error {
	cfg, err := parseConfig(configYAML)
	if err != nil {
		return err
	}
	configMu.Lock()
	defer configMu.Unlock()
	opts := mailboxOptions(cfg)
	opts.Accounts = linkedAccounts
	if err := server.Set(mailbox.NewServer(opts)); err != nil {
		return err
	}
	config = cfg
	return nil
}

func encode(v any) []byte { b, _ := json.Marshal(v); return b }

func fileName(alias string) string { return providerKey + "-" + strings.ToLower(alias) + ".json" }

func authData(a mailbox.Account, id string) pluginapi.AuthData {
	if id == "" {
		id = fileName(a.Alias)
	}
	return pluginapi.AuthData{Provider: providerKey, ID: id, FileName: id, Label: a.Alias + " (" + a.Email + ")", StorageJSON: encode(a),
		Metadata:   map[string]any{"type": providerKey, "email": a.Email, "alias": a.Alias, "provider": a.Provider},
		Attributes: map[string]string{"auth_kind": "api_key"}}
}

func readStorage(raw []byte) (mailbox.Account, bool) {
	var a mailbox.Account
	if json.Unmarshal(raw, &a) != nil || a.Type != providerKey {
		return a, false
	}
	return a, true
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

var resourceMu sync.Mutex
var resourceBase = "/v0/resource/plugins/" + pluginID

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

func startLogin(r rpcRequest) (any, error) {
	state := newState()
	dir := r.Host.AuthDir
	if strings.TrimSpace(dir) == "" {
		dir = framework.DefaultAuthDir
	}
	session := loginSession{AuthDir: framework.ResolveAuthDir(dir), Expires: time.Now().Add(loginLifetime)}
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

// statusError carries an HTTP status to the host.
type statusError struct {
	status  int
	message string
}

func (e *statusError) Error() string   { return e.message }
func (e *statusError) StatusCode() int { return e.status }

// checkAccount checks the mailbox's credentials; tests replace it.
var checkAccount = func(a mailbox.Account) error {
	return mailbox.CheckAccount(context.Background(), a, mailboxOptions(currentConfig()))
}

func pollLogin(r rpcRequest) (any, error) {
	if !validState(r.State) {
		return nil, fmt.Errorf("Invalid mailbox sign-in state")
	}
	pollMu.Lock()
	defer pollMu.Unlock()
	sessionsMu.Lock()
	session, ok := sessions[r.State]
	sessionsMu.Unlock()
	if !ok || time.Now().After(session.Expires) {
		return nil, fmt.Errorf("Mailbox sign-in expired; start it again")
	}
	callbackPath := filepath.Join(session.AuthDir, ".oauth-"+providerKey+"-"+r.State+".oauth")
	raw, err := os.ReadFile(callbackPath)
	if os.IsNotExist(err) {
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("Cannot read the mailbox form")
	}
	// The password is in the file; remove it whatever happens next.
	_ = os.Remove(callbackPath)
	sessionsMu.Lock()
	delete(sessions, r.State)
	sessionsMu.Unlock()
	var callback struct{ Code, State, Error string }
	if json.Unmarshal(raw, &callback) != nil || callback.State != r.State {
		return nil, fmt.Errorf("Invalid mailbox callback")
	}
	if callback.Error != "" || strings.TrimSpace(callback.Code) == "" {
		return nil, fmt.Errorf("No mailbox was entered")
	}
	a, err := linkAccount(callback.Code)
	if err != nil {
		return nil, err
	}
	name := fileName(a.Alias)
	if err := host().SaveAuth(name, encode(a)); err != nil {
		return nil, fmt.Errorf("Cannot save the mailbox credential")
	}
	return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusSuccess, Auth: authData(a, name)}, nil
}

// linkAccount turns the submitted form into a checked credential. An empty
// password keeps the one stored for the same alias.
func linkAccount(form string) (mailbox.Account, error) {
	var a mailbox.Account
	if err := json.Unmarshal([]byte(form), &a); err != nil {
		return a, &statusError{status: http.StatusBadRequest, message: "The mailbox form could not be read"}
	}
	a.Normalize()
	if a.Password == "" && mailbox.ValidAlias(a.Alias) {
		existing, err := linkedAccounts(context.Background())
		if err != nil {
			return a, fmt.Errorf("Cannot read the linked mailboxes: %v", err)
		}
		for _, e := range existing {
			if e.Alias == a.Alias {
				a.Password = e.Password
			}
		}
	}
	if err := a.Validate(); err != nil {
		return a, &statusError{status: http.StatusBadRequest, message: err.Error()}
	}
	if err := checkAccount(a); err != nil {
		return a, &statusError{status: http.StatusUnauthorized, message: fmt.Sprintf("The mailbox %q could not be used: %v", a.Alias, err)}
	}
	a.LinkedAt = time.Now().UTC().Format(time.RFC3339)
	return a, nil
}

// --- Management resources --------------------------------------------------

func registerManagement(raw []byte) (any, error) {
	var req struct{ ResourceBasePath string }
	if json.Unmarshal(raw, &req) == nil && strings.HasPrefix(req.ResourceBasePath, "/") {
		resourceMu.Lock()
		resourceBase = strings.TrimRight(req.ResourceBasePath, "/")
		resourceMu.Unlock()
	}
	type resourceRoute struct{ Path, Menu, Description string }
	// No menu entry: the page only makes sense inside a sign-in.
	return map[string]any{"Routes": []any{}, "Resources": []resourceRoute{{Path: "/connect",
		Description: "Adds an IMAP or JMAP mailbox (opened by the sign-in)."}}}, nil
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
	body, script := connectPage()
	return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: pageHeaders(script), Body: body}, nil
}

func newPlugin() *framework.Plugin {
	p := &framework.Plugin{
		Identifier: providerKey,
		Metadata: pluginapi.Metadata{Name: "Mail", Version: pluginVersion, Author: "BierDav",
			GitHubRepository: "https://github.com/BierDav/cliproxyapi-plugins/tree/main/mail",
			Logo:             "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(logoSVG)),
			ConfigFields: []pluginapi.ConfigField{
				{Name: "state_dir", Type: pluginapi.ConfigFieldTypeString, Default: defaultStateDir(), Description: "Directory on the host for the send log (daily send limit, known recipients), the bulk operation log and templates. Put it on persistent storage."},
				{Name: "download_dir", Type: pluginapi.ConfigFieldTypeString, Default: defaultDownloadDir(), Description: "Directory on the host that receives downloaded attachments and exported messages."},
				{Name: "attachment_dirs", Type: pluginapi.ConfigFieldTypeString, Description: "Further host directories, separated by commas, from which tools may attach files by path. download_dir always is one."},
				{Name: "max_inline_mb", Type: pluginapi.ConfigFieldTypeNumber, Default: 8, Description: "Largest file returned inside a tool result when the agent asks for it, in MiB. Negative disables inline results."},
				{Name: "public_base_url", Type: pluginapi.ConfigFieldTypeString, Description: "Origin the dashboard is opened on (for example https://ai.example.com). Without it the sign-in link is a path on the dashboard's own origin."},
			}},
		Capabilities: framework.Capabilities{AuthProvider: true, ManagementAPI: true},
		Configure:    configure,
		Shutdown: func() {
			sessionsMu.Lock()
			clear(sessions)
			sessionsMu.Unlock()
			server.Close()
		},
		ErrorCode: "mail_error",
	}
	p.Handle(pluginabi.MethodAuthParse, rpc(func(r rpcRequest) (any, error) {
		a, ok := readStorage(r.RawJSON)
		if !ok {
			return pluginapi.AuthParseResponse{Handled: false}, nil
		}
		a.Normalize()
		if err := a.Validate(); err != nil {
			return nil, err
		}
		return pluginapi.AuthParseResponse{Handled: true, Auth: authData(a, r.FileName)}, nil
	}))
	p.Handle(pluginabi.MethodAuthRefresh, rpc(func(r rpcRequest) (any, error) {
		a, ok := readStorage(r.StorageJSON)
		if !ok {
			return nil, &statusError{status: http.StatusUnauthorized, message: "Invalid mailbox credential"}
		}
		return pluginapi.AuthRefreshResponse{Auth: authData(a, r.AuthID)}, nil
	}))
	p.Handle(pluginabi.MethodAuthLoginStart, rpc(startLogin))
	p.Handle(pluginabi.MethodAuthLoginPoll, rpc(pollLogin))
	p.Handle(pluginabi.MethodManagementRegister, registerManagement)
	p.Handle(pluginabi.MethodManagementHandle, handleManagement)
	mcpserver.Register(p, server)
	return p
}
