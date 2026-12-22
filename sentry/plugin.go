// Package main is the Sentry plugin: an MCP server, served through the host's
// MCP gateway as "sentry", over the web API of any number of linked Sentry
// accounts, on sentry.io and on self-hosted Sentry servers.
//
// Each account is a host credential of type mcp-sentry (the server's address
// and an auth token), linked from the dashboard through the plugin's sign-in
// page (signin.go). Tools read the accounts on every call, so linking or
// removing one takes effect without a reload.
//
// It needs a host with the "plugin-mcp" fork patch; other hosts load it but
// never expose its tools.
package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/abi"
	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const (
	pluginVersion = "0.1.0"
	serverName    = "sentry"
	// providerKey is the credential type of a linked account.
	providerKey = "mcp-sentry"
	pluginID    = "cliproxyapi-sentry"
)

var server = mcpserver.New(mcpserver.Info{
	Name:        serverName,
	Title:       "Sentry",
	Description: "Issues, events, releases, replays and projects of the linked Sentry accounts, on sentry.io and self-hosted servers.",
})

// hostCall reaches the host; tests replace it.
var hostCall framework.Caller = abi.Call

func host() framework.Host { return framework.Host{Call: hostCall} }

// httpClient sends every request to Sentry. It refuses redirects to another
// host, because requests carry the token. Tests replace it.
var httpClient = sameHostClient(&http.Client{})

// now is the clock; tests replace it.
var now = time.Now

var plugin = newPlugin()

func init() { abi.Serve(plugin) }

func main() {}

const logoSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect width="64" height="64" rx="14" fill="#362d59"/><path d="M14 48l18-32 18 32H38" fill="none" stroke="#fff" stroke-width="5" stroke-linejoin="round" stroke-linecap="round"/><path d="M23 33c6 3 9 8 9 15" fill="none" stroke="#fff" stroke-width="5" stroke-linecap="round"/></svg>`

// pluginConfig mirrors plugins.configs.cliproxyapi-sentry.
type pluginConfig struct {
	// PublicBaseURL is the origin the dashboard is opened on. The sign-in
	// link is relative to it; without one the link is a path, which the
	// dashboard opens on its own origin.
	PublicBaseURL string
	// SiteURL prefills the Sentry address on the sign-in page.
	SiteURL string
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
		SiteURL       string `yaml:"site_url"`
	}
	if err := yaml.Unmarshal(configYAML, &doc); err != nil {
		return pluginConfig{}, fmt.Errorf("invalid Sentry configuration: %w", err)
	}
	cfg := pluginConfig{PublicBaseURL: strings.TrimRight(strings.TrimSpace(doc.PublicBaseURL), "/")}
	if cfg.PublicBaseURL != "" && !strings.HasPrefix(cfg.PublicBaseURL, "https://") && !strings.HasPrefix(cfg.PublicBaseURL, "http://") {
		return pluginConfig{}, errors.New("invalid Sentry public_base_url")
	}
	if site := strings.TrimSpace(doc.SiteURL); site != "" {
		normalized, err := normalizeSite(site)
		if err != nil {
			return pluginConfig{}, fmt.Errorf("invalid Sentry site_url: %w", err)
		}
		cfg.SiteURL = normalized
	}
	return cfg, nil
}

var configureMu sync.Mutex

func configure(configYAML []byte) error {
	configureMu.Lock()
	defer configureMu.Unlock()
	cfg, err := parseConfig(configYAML)
	if err != nil {
		return err
	}
	configMu.Lock()
	config = cfg
	configMu.Unlock()
	return server.Set(newMCPServer())
}

func newPlugin() *framework.Plugin {
	p := &framework.Plugin{
		Identifier: providerKey,
		Metadata: pluginapi.Metadata{
			Name:             "Sentry",
			Version:          pluginVersion,
			Author:           "BierDav",
			GitHubRepository: "https://github.com/BierDav/cliproxyapi-plugins/tree/main/sentry",
			Logo:             "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(logoSVG)),
			ConfigFields: []pluginapi.ConfigField{
				{Name: "public_base_url", Type: pluginapi.ConfigFieldTypeString, Description: "Origin the dashboard is opened on (for example https://ai.example.com). Without it the sign-in link is a path on the dashboard's own origin."},
				{Name: "site_url", Type: pluginapi.ConfigFieldTypeString, Description: "Sentry address prefilled on the sign-in page (for example https://sentry.example.com). Any other address can still be entered."},
			},
		},
		Capabilities: framework.Capabilities{AuthProvider: true, ManagementAPI: true},
		ErrorCode:    "sentry_error",
		Configure:    configure,
		Shutdown: func() {
			sessionsMu.Lock()
			clear(sessions)
			sessionsMu.Unlock()
			server.Close()
		},
	}
	p.Handle(pluginabi.MethodAuthParse, rpc(parseAuth))
	p.Handle(pluginabi.MethodAuthRefresh, rpc(refreshAuth))
	p.Handle(pluginabi.MethodAuthLoginStart, rpc(startLogin))
	p.Handle(pluginabi.MethodAuthLoginPoll, rpc(pollLogin))
	p.Handle(pluginabi.MethodManagementRegister, registerManagement)
	p.Handle(pluginabi.MethodManagementHandle, handleManagement)
	mcpserver.Register(p, server)
	return p
}
