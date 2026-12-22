// Package main is the Google Home plugin: the MCP tools of google-home-cli
// (ghome, Rust) served through the host's MCP gateway as "googlehome". The
// Rust code is linked in as a static library (ghome/, see ghome.go); this
// package registers its tools on a go-sdk server, reads the linked account on
// every call and serves the sign-in that links one (signin.go).
//
// It needs a host with the "plugin-mcp" fork patch; other hosts load it but
// never expose its tools.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/abi"
	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const (
	pluginVersion = "0.1.0"
	serverName    = "googlehome"
	// providerKey is the credential type of a linked account.
	providerKey = "mcp-googlehome"
	pluginID    = "cliproxyapi-googlehome"
)

var server = mcpserver.New(mcpserver.Info{
	Name:        serverName,
	Title:       "Google Home",
	Description: "Lists the user's Google Home devices and reads and sets lights, plugs and switches.",
})

// hostCall reaches the host; tests replace it.
var hostCall framework.Caller = abi.Call

func host() framework.Host { return framework.Host{Call: hostCall} }

var plugin = newPlugin()

func init() { abi.Serve(plugin) }

func main() {}

const logoSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect width="64" height="64" rx="14" fill="#1a73e8"/><path d="M32 14 12 30h6v20h10V38h8v12h10V30h6z" fill="#fff"/></svg>`

// pluginConfig mirrors plugins.configs.cliproxyapi-googlehome.
type pluginConfig struct {
	// PublicBaseURL is the origin the dashboard is opened on. The sign-in
	// link is relative to it; without one the link is a path, which the
	// dashboard opens on its own origin.
	PublicBaseURL string
}

var configMu sync.Mutex
var config pluginConfig

func currentConfig() pluginConfig {
	configMu.Lock()
	defer configMu.Unlock()
	return config
}

func parseConfig(configYAML []byte) (pluginConfig, error) {
	var doc struct {
		PublicBaseURL string `yaml:"public_base_url"`
	}
	if yaml.Unmarshal(configYAML, &doc) != nil {
		return pluginConfig{}, fmt.Errorf("invalid Google Home configuration")
	}
	cfg := pluginConfig{PublicBaseURL: strings.TrimRight(strings.TrimSpace(doc.PublicBaseURL), "/")}
	if cfg.PublicBaseURL != "" && !strings.HasPrefix(cfg.PublicBaseURL, "https://") && !strings.HasPrefix(cfg.PublicBaseURL, "http://") {
		return pluginConfig{}, fmt.Errorf("invalid Google Home public_base_url")
	}
	return cfg, nil
}

func configure(configYAML []byte) error {
	cfg, err := parseConfig(configYAML)
	if err != nil {
		return err
	}
	srv, err := buildServer()
	if err != nil {
		return err
	}
	configMu.Lock()
	config = cfg
	configMu.Unlock()
	return server.Set(srv)
}

// buildServer registers the library's tools, as it describes them, on a
// go-sdk server whose handlers call the library.
func buildServer() (*mcp.Server, error) {
	d, err := ghomeDescribe()
	if err != nil {
		return nil, fmt.Errorf("describe the ghome tools: %w", err)
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: serverName, Title: d.Server.Title, Version: d.Server.Version},
		&mcp.ServerOptions{Instructions: d.Instructions})
	for _, raw := range d.Tools {
		tool := new(mcp.Tool)
		if err := json.Unmarshal(raw, tool); err != nil {
			return nil, fmt.Errorf("decode a ghome tool: %w", err)
		}
		srv.AddTool(tool, callTool(tool.Name))
	}
	return srv, nil
}

// callTool runs one tool in the library as the linked account. The library
// checks the arguments, and its failures are tool results the model can act
// on.
func callTool(name string) mcp.ToolHandler {
	return func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		credential, err := linkedAccount()
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{
				Text: "other: The linked Google Home account could not be read from the gateway. If it persists, tell the user what failed."}}}, nil
		}
		var arguments json.RawMessage
		if req.Params != nil {
			arguments = req.Params.Arguments
		}
		raw, err := ghomeCall(name, arguments, credential)
		if err != nil {
			return nil, err
		}
		result := new(mcp.CallToolResult)
		if err := json.Unmarshal(raw, result); err != nil {
			return nil, fmt.Errorf("decode the %s result: %w", name, err)
		}
		return result, nil
	}
}

// account is the mcp-googlehome credential (MCP-PLUGINS.md).
type account struct {
	Type        string `json:"type"`
	Email       string `json:"email"`
	MasterToken string `json:"master_token"`
	// AndroidID is the device id the master token was minted for: Google
	// mints a bearer from the master token only with the same id.
	AndroidID string `json:"android_id"`
	// Home is the home (id or name) to act on when the account has several;
	// every home when empty. Set by hand in the credential, as `ghome config
	// set home` did.
	Home     string `json:"home,omitempty"`
	LinkedAt string `json:"linked_at,omitempty"`
}

// endpoints replace Google's in tests.
var endpoints struct{ AuthURL, FoyerBase string }

// linkedAccount returns the account the tools act as, as the library takes
// it, or nil when none is linked. With several, the last one linked wins.
func linkedAccount() ([]byte, error) {
	accounts, _, err := framework.Accounts[account](host(), providerKey)
	if err != nil {
		return nil, err
	}
	var usable []framework.Account[account]
	for _, a := range accounts {
		if a.Data.Email != "" && a.Data.MasterToken != "" {
			usable = append(usable, a)
		}
	}
	if len(usable) == 0 {
		return nil, nil
	}
	sort.SliceStable(usable, func(i, j int) bool {
		if usable[i].Data.LinkedAt != usable[j].Data.LinkedAt {
			return usable[i].Data.LinkedAt > usable[j].Data.LinkedAt
		}
		return usable[i].Name < usable[j].Name
	})
	a := usable[0].Data
	fields := map[string]string{"email": a.Email, "master_token": a.MasterToken, "android_id": a.AndroidID}
	// The library takes an empty value literally and uses its default only
	// when the field is missing.
	for name, value := range map[string]string{"home": a.Home, "auth_url": endpoints.AuthURL, "foyer_base": endpoints.FoyerBase} {
		if value != "" {
			fields[name] = value
		}
	}
	return json.Marshal(fields)
}

func newPlugin() *framework.Plugin {
	p := &framework.Plugin{
		Identifier: providerKey,
		Metadata: pluginapi.Metadata{Name: "Google Home", Version: pluginVersion, Author: "BierDav",
			GitHubRepository: "https://github.com/BierDav/cliproxyapi-plugins/tree/main/googlehome",
			Logo:             "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(logoSVG)),
			ConfigFields: []pluginapi.ConfigField{
				{Name: "public_base_url", Type: pluginapi.ConfigFieldTypeString, Description: "Origin the dashboard is opened on (for example https://ai.example.com). Without it the sign-in link is a path on the dashboard's own origin."},
			}},
		Capabilities: framework.Capabilities{AuthProvider: true, ManagementAPI: true},
		Configure:    configure,
		Shutdown: func() {
			server.Close()
			sessionsMu.Lock()
			clear(sessions)
			sessionsMu.Unlock()
		},
		ErrorCode: "googlehome_error",
	}
	mcpserver.Register(p, server)
	p.Handle(pluginabi.MethodAuthParse, rpc(parseAuth))
	p.Handle(pluginabi.MethodAuthRefresh, rpc(refreshAuth))
	p.Handle(pluginabi.MethodAuthLoginStart, rpc(startLogin))
	p.Handle(pluginabi.MethodAuthLoginPoll, rpc(pollLogin))
	p.Handle(pluginabi.MethodManagementRegister, registerManagement)
	p.Handle(pluginabi.MethodManagementHandle, handleManagement)
	return p
}
