// Package main is the Moodle plugin: an MCP server, served through the host's
// MCP gateway as "moodle", over the Moodle web service API of a linked
// account. It replaces the gateway's Moodle-MCP connector (read-only course,
// assignment, quiz and update overviews). The former hub tools
// (moodle_assignments, moodle_submit_*) live in the hub plugin, which reads
// the mcp-moodle credentials this plugin links.
//
// The account is a host credential of type mcp-moodle, linked from the
// dashboard through the plugin's sign-in page (signin.go). Tools read it on
// every call, so linking or removing it takes effect without a reload.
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
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const (
	pluginVersion = "0.1.0"
	serverName    = "moodle"
	// providerKey is the credential type of a linked account.
	providerKey = "mcp-moodle"
	pluginID    = "cliproxyapi-moodle"
)

var server = mcpserver.New(mcpserver.Info{
	Name:        serverName,
	Title:       "Moodle",
	Description: "Courses, assignments, quizzes and updates of the linked Moodle account.",
})

// hostCall reaches the host; tests replace it.
var hostCall framework.Caller = abi.Call

func host() framework.Host { return framework.Host{Call: hostCall} }

// httpClient sends every request to Moodle. It refuses redirects to another
// site, because Moodle requests carry the token in the body. Tests replace
// it.
var httpClient = sameSiteClient(&http.Client{})

// now is the clock; tests replace it.
var now = time.Now

var plugin = newPlugin()

func init() { abi.Serve(plugin) }

func main() {}

const logoSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect width="64" height="64" rx="14" fill="#f98012"/><path d="M14 46V28l18-10 18 10v18" fill="none" stroke="#fff" stroke-width="5" stroke-linejoin="round"/><path d="M24 46V34h16v12" fill="none" stroke="#fff" stroke-width="5" stroke-linejoin="round"/></svg>`

// pluginConfig mirrors plugins.configs.cliproxyapi-moodle.
type pluginConfig struct {
	// PublicBaseURL is the origin the dashboard is opened on. The sign-in
	// link is relative to it; without one the link is a path, which the
	// dashboard opens on its own origin.
	PublicBaseURL string
	// SiteURL prefills the Moodle address on the sign-in page.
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
		return pluginConfig{}, fmt.Errorf("invalid Moodle configuration: %w", err)
	}
	cfg := pluginConfig{PublicBaseURL: strings.TrimRight(strings.TrimSpace(doc.PublicBaseURL), "/")}
	if cfg.PublicBaseURL != "" && !strings.HasPrefix(cfg.PublicBaseURL, "https://") && !strings.HasPrefix(cfg.PublicBaseURL, "http://") {
		return pluginConfig{}, errors.New("invalid Moodle public_base_url")
	}
	if site := strings.TrimSpace(doc.SiteURL); site != "" {
		normalized, err := normalizeSite(site)
		if err != nil {
			return pluginConfig{}, fmt.Errorf("invalid Moodle site_url: %w", err)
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

// newMCPServer returns the MCP server with every tool. The tools find the
// account themselves, so it never depends on the configuration.
func newMCPServer() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: serverName, Title: "Moodle", Version: pluginVersion}, nil)
	registerOverviewTools(srv)
	return srv
}

// account is an mcp-moodle credential.
type account struct {
	Type     string `json:"type"`
	URL      string `json:"url"`
	Token    string `json:"token"`
	FullName string `json:"full_name,omitempty"`
	LinkedAt string `json:"linked_at,omitempty"`
}

var errNotLinked = errors.New("no Moodle account is linked: add one in the dashboard (Moodle sign-in)")

// linkedAccount returns the linked account. There is one linked site; if
// several credentials exist, the most recently linked one wins.
func linkedAccount() (account, error) {
	accounts, _, err := framework.Accounts[account](host(), providerKey)
	if err != nil {
		return account{}, fmt.Errorf("read the linked Moodle account: %w", err)
	}
	var best account
	found := false
	for _, a := range accounts {
		if strings.TrimSpace(a.Data.URL) == "" || strings.TrimSpace(a.Data.Token) == "" {
			continue
		}
		if !found || a.Data.LinkedAt > best.LinkedAt {
			best, found = a.Data, true
		}
	}
	if !found {
		return account{}, errNotLinked
	}
	return best, nil
}

// linkedSite returns a web service client for the linked account.
func linkedSite() (*site, error) {
	acc, err := linkedAccount()
	if err != nil {
		return nil, err
	}
	return newSite(acc.URL, acc.Token), nil
}

func newPlugin() *framework.Plugin {
	p := &framework.Plugin{
		Identifier: providerKey,
		Metadata: pluginapi.Metadata{
			Name:             "Moodle",
			Version:          pluginVersion,
			Author:           "BierDav",
			GitHubRepository: "https://github.com/BierDav/cliproxyapi-plugins/tree/main/moodle",
			Logo:             "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(logoSVG)),
			ConfigFields: []pluginapi.ConfigField{
				{Name: "public_base_url", Type: pluginapi.ConfigFieldTypeString, Description: "Origin the dashboard is opened on (for example https://ai.example.com). Without it the sign-in link is a path on the dashboard's own origin."},
				{Name: "site_url", Type: pluginapi.ConfigFieldTypeString, Description: "Moodle address prefilled on the sign-in page (for example https://moodle.example.edu)."},
			},
		},
		Capabilities: framework.Capabilities{AuthProvider: true, ManagementAPI: true},
		ErrorCode:    "moodle_error",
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
