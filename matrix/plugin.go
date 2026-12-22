// Package main is the Matrix plugin: an MCP server, served through the
// host's MCP gateway as "matrix", that reads and sends Matrix messages,
// including end-to-end-encrypted rooms, as a linked account.
//
// The Matrix client, E2EE and the tools are matrix-mcp's Rust code
// (github.com/BierDav/matrix-mcp, vendored under rust/), built as a static
// library with a small C API (engine.go). This Go shell links accounts from
// the dashboard (link.go), keeps a sync relay in front of the homeserver
// (relay.go) and serves the tools with framework/mcpserver.
//
// It needs a host with the "plugin-mcp" fork patch; other hosts load it but
// never expose its tools.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/abi"
	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const pluginVersion = "0.1.0"

const (
	serverName  = "matrix"
	providerKey = "mcp-matrix"
	pluginID    = "cliproxyapi-matrix"
)

var server = mcpserver.New(mcpserver.Info{
	Name:        serverName,
	Title:       "Matrix",
	Description: "Read and send Matrix messages, including end-to-end-encrypted rooms, as the linked account.",
})

// hostCall reaches the host and eng the Rust library; tests replace both.
var (
	hostCall framework.Caller = abi.Call
	eng      engine           = rustEngine{}
)

func host() framework.Host { return framework.Host{Call: hostCall} }

var plugin = newPlugin()

func init() { abi.Serve(plugin) }

func main() {}

const logoSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect width="64" height="64" rx="14" fill="#0dbd8b"/><path d="M14 12h-4v40h4M50 12h4v40h-4" fill="none" stroke="#fff" stroke-width="4"/><path d="M22 42V24h4v3c2-4 9-4 10 0 2-4 10-4 10 2v13h-4V30c0-4-6-4-6 0v12h-4V30c0-4-6-4-6 0v12z" fill="#fff"/></svg>`

// pluginConfig mirrors plugins.configs.cliproxyapi-matrix.
type pluginConfig struct {
	// PublicBaseURL is the origin the dashboard is opened on; the sign-in
	// returns there from the homeserver.
	PublicBaseURL string
	// Homeserver is the client API base URL accounts sign in at.
	Homeserver string
	// DeviceID is the device a sign-in binds the login to; empty keeps the
	// linked account's device, or creates one.
	DeviceID string
	// UserID picks the account that serves the tools when several are
	// linked.
	UserID      string
	StateDir    string
	StorePepper string
	// InitialSync is the sync relay's mode: window, full or pause.
	InitialSync      string
	RateReads        uint32
	RateWrites       uint32
	DownloadMaxBytes uint64
	UploadMaxBytes   uint64
	TTSBaseURL       string
	TTSBearerToken   string
	LogFilter        string
}

func defaultStateDir() string {
	return framework.ResolveAuthDir(framework.DefaultAuthDir + "/matrix")
}

func defaultConfig() pluginConfig {
	return pluginConfig{StateDir: defaultStateDir(), InitialSync: syncWindow, RateReads: 180, RateWrites: 30,
		DownloadMaxBytes: 5 << 20, UploadMaxBytes: 10 << 20, LogFilter: "warn,cliproxyapi_matrix=info"}
}

func parseConfig(configYAML []byte) (pluginConfig, error) {
	var doc struct {
		PublicBaseURL  string   `yaml:"public_base_url"`
		Homeserver     string   `yaml:"homeserver"`
		DeviceID       string   `yaml:"device_id"`
		UserID         string   `yaml:"user_id"`
		StateDir       string   `yaml:"state_dir"`
		StorePepper    string   `yaml:"store_pepper"`
		InitialSync    string   `yaml:"initial_sync"`
		RateReads      *int     `yaml:"rate_limit_reads_per_min"`
		RateWrites     *int     `yaml:"rate_limit_writes_per_min"`
		DownloadMaxMB  *float64 `yaml:"download_max_mb"`
		UploadMaxMB    *float64 `yaml:"upload_max_mb"`
		TTSBaseURL     string   `yaml:"tts_base_url"`
		TTSBearerToken string   `yaml:"tts_bearer_token"`
		LogFilter      string   `yaml:"log_filter"`
	}
	if err := yaml.Unmarshal(configYAML, &doc); err != nil {
		return pluginConfig{}, fmt.Errorf("invalid Matrix configuration: %w", err)
	}
	cfg := defaultConfig()
	cfg.PublicBaseURL = strings.TrimRight(strings.TrimSpace(doc.PublicBaseURL), "/")
	if cfg.PublicBaseURL != "" && !strings.HasPrefix(cfg.PublicBaseURL, "https://") && !strings.HasPrefix(cfg.PublicBaseURL, "http://") {
		return pluginConfig{}, fmt.Errorf("invalid Matrix public_base_url")
	}
	cfg.Homeserver = strings.TrimRight(strings.TrimSpace(doc.Homeserver), "/")
	if cfg.Homeserver != "" && !strings.HasPrefix(cfg.Homeserver, "https://") && !strings.HasPrefix(cfg.Homeserver, "http://") {
		return pluginConfig{}, fmt.Errorf("invalid Matrix homeserver URL")
	}
	cfg.DeviceID = strings.TrimSpace(doc.DeviceID)
	cfg.UserID = strings.TrimSpace(doc.UserID)
	if dir := strings.TrimSpace(doc.StateDir); dir != "" {
		cfg.StateDir = framework.ResolveAuthDir(dir)
	}
	cfg.StorePepper = strings.TrimSpace(doc.StorePepper)
	if cfg.StorePepper != "" && len(cfg.StorePepper) < 32 {
		return pluginConfig{}, fmt.Errorf("Matrix store_pepper must have at least 32 characters")
	}
	if mode := strings.TrimSpace(doc.InitialSync); mode != "" {
		if mode != syncWindow && mode != syncFull && mode != syncPause {
			return pluginConfig{}, fmt.Errorf("Matrix initial_sync must be window, full or pause")
		}
		cfg.InitialSync = mode
	}
	for _, limit := range []struct {
		value *int
		out   *uint32
		name  string
	}{{doc.RateReads, &cfg.RateReads, "rate_limit_reads_per_min"}, {doc.RateWrites, &cfg.RateWrites, "rate_limit_writes_per_min"}} {
		if limit.value != nil {
			if *limit.value <= 0 {
				return pluginConfig{}, fmt.Errorf("Matrix %s must be greater than zero", limit.name)
			}
			*limit.out = uint32(*limit.value)
		}
	}
	for _, size := range []struct {
		value *float64
		out   *uint64
		name  string
	}{{doc.DownloadMaxMB, &cfg.DownloadMaxBytes, "download_max_mb"}, {doc.UploadMaxMB, &cfg.UploadMaxBytes, "upload_max_mb"}} {
		if size.value != nil {
			if *size.value <= 0 {
				return pluginConfig{}, fmt.Errorf("Matrix %s must be greater than zero", size.name)
			}
			*size.out = uint64(*size.value * (1 << 20))
		}
	}
	cfg.TTSBaseURL = strings.TrimSpace(doc.TTSBaseURL)
	cfg.TTSBearerToken = strings.TrimSpace(doc.TTSBearerToken)
	if filter := strings.TrimSpace(doc.LogFilter); filter != "" {
		cfg.LogFilter = filter
	}
	return cfg, nil
}

// state is the plugin's configuration and what runs for it.
type state struct {
	mu     sync.Mutex
	cfg    pluginConfig
	pepper string
	lock   *os.File
	relays map[string]*relay
}

var current = &state{cfg: defaultConfig(), relays: map[string]*relay{}}

func currentConfig() pluginConfig {
	current.mu.Lock()
	defer current.mu.Unlock()
	return current.cfg
}

var configureMu sync.Mutex

// toolsOnce lists matrix-mcp's tools once; they never change at runtime.
var (
	toolsOnce sync.Once
	toolList  []json.RawMessage
	toolErr   error
)

func configure(configYAML []byte) error {
	configureMu.Lock()
	defer configureMu.Unlock()
	cfg, err := parseConfig(configYAML)
	if err != nil {
		return err
	}
	toolsOnce.Do(func() {
		if errInit := eng.Init(cfg.LogFilter); errInit != nil {
			log.Printf("matrix: %v", errInit)
		}
		toolList, toolErr = eng.ListTools()
	})
	if toolErr != nil {
		return fmt.Errorf("list the Matrix tools: %w", toolErr)
	}
	current.mu.Lock()
	old := current.cfg
	current.cfg = cfg
	if old.StateDir != cfg.StateDir || old.StorePepper != cfg.StorePepper {
		current.pepper = ""
		releaseLockLocked()
	}
	if old.StateDir != cfg.StateDir || old.InitialSync != cfg.InitialSync {
		closeRelaysLocked()
	}
	current.mu.Unlock()
	srv, err := buildServer(toolList)
	if err != nil {
		return err
	}
	return server.Set(srv)
}

func shutdown() {
	server.Close()
	eng.Shutdown()
	current.mu.Lock()
	closeRelaysLocked()
	releaseLockLocked()
	current.pepper = ""
	current.mu.Unlock()
	sessionsMu.Lock()
	clear(sessions)
	sessionsMu.Unlock()
}

func closeRelaysLocked() {
	for key, r := range current.relays {
		r.close()
		delete(current.relays, key)
	}
}

func releaseLockLocked() {
	if current.lock != nil {
		_ = syscall.Flock(int(current.lock.Fd()), syscall.LOCK_UN)
		_ = current.lock.Close()
		current.lock = nil
	}
}

// prepareLocked takes the state directory for this process and returns the
// store pepper. An Olm account must have one writer, so a second process
// on the same directory is refused instead of corrupting it.
func prepareLocked() (string, error) {
	if current.pepper != "" {
		return current.pepper, nil
	}
	dir := current.cfg.StateDir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create the Matrix state directory: %w", err)
	}
	if current.lock == nil {
		f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return "", fmt.Errorf("open the Matrix state lock: %w", err)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			_ = f.Close()
			return "", fmt.Errorf("the Matrix state directory %s is in use by another process; each needs its own", dir)
		}
		current.lock = f
	}
	pepper := current.cfg.StorePepper
	if pepper == "" {
		var err error
		if pepper, err = storedPepper(filepath.Join(dir, "store-pepper")); err != nil {
			return "", err
		}
	}
	current.pepper = pepper
	return pepper, nil
}

// storedPepper reads the generated store pepper, creating it once.
func storedPepper(path string) (string, error) {
	if data, err := os.ReadFile(path); err == nil {
		if pepper := strings.TrimSpace(string(data)); len(pepper) >= 32 {
			return pepper, nil
		}
		return "", fmt.Errorf("the Matrix store pepper in %s is too short", path)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("read the Matrix store pepper: %w", err)
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	pepper := hex.EncodeToString(b)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", fmt.Errorf("create the Matrix store pepper: %w", err)
	}
	_, err = f.WriteString(pepper + "\n")
	if errClose := f.Close(); err == nil {
		err = errClose
	}
	if err != nil {
		return "", fmt.Errorf("write the Matrix store pepper: %w", err)
	}
	return pepper, nil
}

// relayURLLocked returns the sync relay for homeserver, starting it once.
func relayURLLocked(homeserver string) (string, error) {
	key := strings.TrimRight(homeserver, "/")
	if r, ok := current.relays[key]; ok {
		return r.url, nil
	}
	r, err := newRelay(key, filepath.Join(current.cfg.StateDir, "sync-relay"), current.cfg.InitialSync)
	if err != nil {
		return "", err
	}
	if r.url, err = r.start(); err != nil {
		return "", err
	}
	current.relays[key] = r
	return r.url, nil
}

func setupURL(cfg pluginConfig) string {
	return cfg.PublicBaseURL + currentResourceBase() + "/connect"
}

// engineFor prepares what the Rust library needs to run acct.
func engineFor(acct matrixAccount) (engineAccount, engineSettings, error) {
	current.mu.Lock()
	defer current.mu.Unlock()
	pepper, err := prepareLocked()
	if err != nil {
		return engineAccount{}, engineSettings{}, err
	}
	relayURL, err := relayURLLocked(acct.Homeserver)
	if err != nil {
		return engineAccount{}, engineSettings{}, err
	}
	cfg := current.cfg
	return engineAccount{UserID: acct.UserID, DeviceID: acct.DeviceID, AccessToken: acct.AccessToken, HomeserverURL: relayURL},
		engineSettings{StateDir: cfg.StateDir, StorePepper: pepper, SetupURL: setupURL(cfg),
			RateLimitReadsPerMin: cfg.RateReads, RateLimitWritesPerMin: cfg.RateWrites,
			DownloadMaxBytes: cfg.DownloadMaxBytes, UploadMaxBytes: cfg.UploadMaxBytes,
			TTSBaseURL: cfg.TTSBaseURL, TTSBearerToken: cfg.TTSBearerToken}, nil
}

// --- Accounts ------------------------------------------------------------------

// matrixAccount is the credential file of a linked account (type
// mcp-matrix).
type matrixAccount struct {
	Type        string `json:"type"`
	Homeserver  string `json:"homeserver"`
	UserID      string `json:"user_id"`
	DeviceID    string `json:"device_id"`
	AccessToken string `json:"access_token"`
	LinkedAt    string `json:"linked_at,omitempty"`
}

func (a matrixAccount) usable() bool {
	return a.Homeserver != "" && a.UserID != "" && a.DeviceID != "" && a.AccessToken != ""
}

var errNoAccount = errors.New("no Matrix account is linked: add one in the dashboard (sign in with the mcp-matrix provider)")

// listAccounts returns the linked accounts, the most recently linked first
// (then by credential file name), like the Google and hub plugins.
func listAccounts() ([]matrixAccount, error) {
	found, _, err := framework.Accounts[matrixAccount](host(), providerKey)
	if err != nil {
		return nil, fmt.Errorf("read the linked Matrix accounts: %w", err)
	}
	var usable []framework.Account[matrixAccount]
	for _, a := range found {
		if a.Data.usable() {
			usable = append(usable, a)
		}
	}
	sort.SliceStable(usable, func(i, j int) bool {
		if usable[i].Data.LinkedAt != usable[j].Data.LinkedAt {
			return usable[i].Data.LinkedAt > usable[j].Data.LinkedAt
		}
		return usable[i].Name < usable[j].Name
	})
	out := make([]matrixAccount, 0, len(usable))
	for _, a := range usable {
		out = append(out, a.Data)
	}
	return out, nil
}

// servingAccount is the account the tools act as: the configured user_id,
// or the most recently linked account.
func servingAccount() (matrixAccount, error) {
	accounts, err := listAccounts()
	if err != nil {
		return matrixAccount{}, err
	}
	want := currentConfig().UserID
	for _, a := range accounts {
		if want == "" || a.UserID == want {
			return a, nil
		}
	}
	if want != "" {
		return matrixAccount{}, fmt.Errorf("the configured Matrix user_id %s is not linked", want)
	}
	return matrixAccount{}, errNoAccount
}

// --- Tools ---------------------------------------------------------------------

func toolError(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

func callTool(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	acct, err := servingAccount()
	if err != nil {
		return toolError(err.Error()), nil
	}
	account, settings, err := engineFor(acct)
	if err != nil {
		return toolError(err.Error()), nil
	}
	var args json.RawMessage
	if req.Params != nil && len(req.Params.Arguments) > 0 && string(req.Params.Arguments) != "null" {
		args = req.Params.Arguments
	}
	raw, err := eng.CallTool(account, settings, req.Params.Name, args)
	if err != nil {
		return toolError(err.Error()), nil
	}
	var result mcp.CallToolResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("invalid Matrix tool result: %w", err)
	}
	return &result, nil
}

// buildServer serves matrix-mcp's tools under their own names and schemas.
func buildServer(tools []json.RawMessage) (*mcp.Server, error) {
	srv := mcp.NewServer(&mcp.Implementation{Name: pluginID, Title: "Matrix", Version: pluginVersion}, &mcp.ServerOptions{
		Instructions: "Matrix MCP server. Reads, sends, and (where cross-signing allows) decrypts E2EE messages on behalf of " +
			"the linked account. Call `verify_status` if E2EE rooms appear to be missing or undecryptable.",
	})
	for _, raw := range tools {
		var tool mcp.Tool
		if err := json.Unmarshal(raw, &tool); err != nil {
			return nil, fmt.Errorf("invalid Matrix tool: %w", err)
		}
		schema, ok := tool.InputSchema.(map[string]any)
		if !ok || schema["type"] != "object" {
			return nil, fmt.Errorf("Matrix tool %s has no object input schema", tool.Name)
		}
		srv.AddTool(&tool, callTool)
	}
	return srv, nil
}

func newPlugin() *framework.Plugin {
	cfg := defaultConfig()
	p := &framework.Plugin{
		Identifier: providerKey,
		Metadata: pluginapi.Metadata{
			Name:             "Matrix",
			Version:          pluginVersion,
			Author:           "BierDav",
			GitHubRepository: "https://github.com/BierDav/cliproxyapi-plugins/tree/main/matrix",
			Logo:             "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(logoSVG)),
			ConfigFields: []pluginapi.ConfigField{
				{Name: "homeserver", Type: pluginapi.ConfigFieldTypeString, Description: "Client API base URL of the homeserver accounts sign in at (for example https://matrix.example.org)."},
				{Name: "public_base_url", Type: pluginapi.ConfigFieldTypeString, Description: "Origin the dashboard is opened on (for example https://ai.example.com). The homeserver's sign-in returns there."},
				{Name: "device_id", Type: pluginapi.ConfigFieldTypeString, Description: "Device id a sign-in binds the login to. Empty keeps the linked account's device, or creates one."},
				{Name: "user_id", Type: pluginapi.ConfigFieldTypeString, Description: "Linked account the tools act as when several are linked. Empty uses the most recently linked one."},
				{Name: "state_dir", Type: pluginapi.ConfigFieldTypeString, Default: cfg.StateDir, Description: "Persistent directory for the encrypted Matrix stores (E2EE keys) and the sync progress. One process per directory."},
				{Name: "store_pepper", Type: pluginapi.ConfigFieldTypeString, Description: "Secret (32+ characters) the store passphrases derive from. Empty generates one in state_dir."},
				{Name: "initial_sync", Type: pluginapi.ConfigFieldTypeString, Default: cfg.InitialSync, Description: "How a new device receives its rooms: window (a few rooms at a time), full (one initial sync) or pause."},
				{Name: "rate_limit_reads_per_min", Type: pluginapi.ConfigFieldTypeNumber, Default: cfg.RateReads, Description: "Read tool calls per minute."},
				{Name: "rate_limit_writes_per_min", Type: pluginapi.ConfigFieldTypeNumber, Default: cfg.RateWrites, Description: "Write tool calls per minute."},
				{Name: "download_max_mb", Type: pluginapi.ConfigFieldTypeNumber, Default: 5, Description: "Largest attachment download_attachment returns, in MiB."},
				{Name: "upload_max_mb", Type: pluginapi.ConfigFieldTypeNumber, Default: 10, Description: "Largest file the URL upload tools fetch, in MiB."},
				{Name: "tts_base_url", Type: pluginapi.ConfigFieldTypeString, Description: "OpenAI-compatible TTS endpoint for send_tts_voice_message (for example https://tts.example.com/v1)."},
				{Name: "tts_bearer_token", Type: pluginapi.ConfigFieldTypeString, Description: "Bearer token of the TTS endpoint."},
				{Name: "log_filter", Type: pluginapi.ConfigFieldTypeString, Default: cfg.LogFilter, Description: "Log filter of the Matrix library (tracing EnvFilter syntax), written to stderr."},
			},
		},
		Capabilities: framework.Capabilities{AuthProvider: true, ManagementAPI: true},
		ErrorCode:    "matrix_error",
		Configure:    configure,
		Shutdown:     shutdown,
	}
	registerLinking(p)
	mcpserver.Register(p, server)
	return p
}
