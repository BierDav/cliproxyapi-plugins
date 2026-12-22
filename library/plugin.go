// Package main is the library plugin: an MCP server, served through the host's
// MCP gateway as "library", that lets agents search library sources and
// download documents. The tools are source-agnostic (package librarymcp); the
// only source so far is Z-Library (package librarymcp/zlibrary).
//
// It needs a host with the "plugin-mcp" fork patch; other hosts load it but
// never expose its tools.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/abi"
	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/BierDav/cliproxyapi-plugins/library/librarymcp"
	"github.com/BierDav/cliproxyapi-plugins/library/librarymcp/zlibrary"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const pluginVersion = "0.1.0"

const serverName = "library"

var server = mcpserver.New(mcpserver.Info{
	Name:        serverName,
	Title:       "Library",
	Description: "Search library sources for books, articles and papers and download them.",
})

var plugin = newPlugin()

func init() { abi.Serve(plugin) }

func main() {}

// pluginConfig mirrors plugins.configs.cliproxyapi-library.
type pluginConfig struct {
	DownloadDir      string
	MaxDownloadBytes int64
	MaxInlineBytes   int64
	ZLibrary         zlibrary.Config
}

func defaultDownloadDir() string {
	return filepath.Join(os.TempDir(), "cliproxyapi-library")
}

func parseConfig(configYAML []byte) (pluginConfig, error) {
	var doc struct {
		DownloadDir   string  `yaml:"download_dir"`
		MaxDownloadMB float64 `yaml:"max_download_mb"`
		MaxInlineMB   float64 `yaml:"max_inline_mb"`
		BaseURLs      string  `yaml:"zlibrary_base_urls"`
		Email         string  `yaml:"zlibrary_email"`
		Password      string  `yaml:"zlibrary_password"`
		UserID        string  `yaml:"zlibrary_user_id"`
		UserKey       string  `yaml:"zlibrary_user_key"`
	}
	if err := yaml.Unmarshal(configYAML, &doc); err != nil {
		return pluginConfig{}, fmt.Errorf("invalid library configuration: %w", err)
	}
	if doc.MaxDownloadMB < 0 {
		return pluginConfig{}, fmt.Errorf("library max_download_mb must not be negative")
	}
	cfg := pluginConfig{
		DownloadDir:      strings.TrimSpace(doc.DownloadDir),
		MaxDownloadBytes: int64(doc.MaxDownloadMB * (1 << 20)),
		MaxInlineBytes:   int64(doc.MaxInlineMB * (1 << 20)),
		ZLibrary: zlibrary.Config{
			Email:    strings.TrimSpace(doc.Email),
			Password: doc.Password,
			UserID:   strings.TrimSpace(doc.UserID),
			UserKey:  strings.TrimSpace(doc.UserKey),
		},
	}
	if cfg.DownloadDir == "" {
		cfg.DownloadDir = defaultDownloadDir()
	}
	if doc.MaxInlineMB < 0 {
		cfg.MaxInlineBytes = -1
	}
	for _, u := range strings.Split(doc.BaseURLs, ",") {
		if u = strings.TrimSpace(u); u != "" {
			cfg.ZLibrary.BaseURLs = append(cfg.ZLibrary.BaseURLs, u)
		}
	}
	return cfg, nil
}

var configureMu sync.Mutex

// configure builds the MCP server for a configuration and swaps it in.
func configure(configYAML []byte) error {
	configureMu.Lock()
	defer configureMu.Unlock()
	cfg, err := parseConfig(configYAML)
	if err != nil {
		return err
	}
	zl, err := zlibrary.New(cfg.ZLibrary)
	if err != nil {
		return err
	}
	srv, err := librarymcp.NewServer([]librarymcp.Source{{Name: "zlibrary", Backend: zl}}, librarymcp.Options{
		DownloadDir:      cfg.DownloadDir,
		MaxDownloadBytes: cfg.MaxDownloadBytes,
		MaxInlineBytes:   cfg.MaxInlineBytes,
		Version:          pluginVersion,
	})
	if err != nil {
		return err
	}
	return server.Set(srv)
}

func newPlugin() *framework.Plugin {
	p := &framework.Plugin{
		Metadata: pluginapi.Metadata{
			Name:             "Library",
			Version:          pluginVersion,
			Author:           "BierDav",
			GitHubRepository: "https://github.com/BierDav/cliproxyapi-plugins",
			ConfigFields: []pluginapi.ConfigField{
				{Name: "download_dir", Type: pluginapi.ConfigFieldTypeString, Default: defaultDownloadDir(), Description: "Directory on the host that receives downloaded files."},
				{Name: "max_download_mb", Type: pluginapi.ConfigFieldTypeNumber, Default: 512, Description: "Largest file one download may produce, in MiB."},
				{Name: "max_inline_mb", Type: pluginapi.ConfigFieldTypeNumber, Default: 8, Description: "Largest file returned inside the tool result when the agent asks for it, in MiB. Negative disables inline results."},
				{Name: "zlibrary_base_urls", Type: pluginapi.ConfigFieldTypeString, Default: strings.Join(zlibrary.DefaultBaseURLs, ","), Description: "Z-Library origins to try in order, separated by commas. The first that answers with its JSON API is used."},
				{Name: "zlibrary_email", Type: pluginapi.ConfigFieldTypeString, Description: "Z-Library account email. Search works without an account; downloads need one."},
				{Name: "zlibrary_password", Type: pluginapi.ConfigFieldTypeString, Description: "Z-Library account password."},
				{Name: "zlibrary_user_id", Type: pluginapi.ConfigFieldTypeString, Description: "Instead of email and password: the remix_userid cookie of a Z-Library session."},
				{Name: "zlibrary_user_key", Type: pluginapi.ConfigFieldTypeString, Description: "The remix_userkey cookie of that session."},
			},
		},
		ErrorCode: "library_error",
		Configure: configure,
		Shutdown:  server.Close,
	}
	mcpserver.Register(p, server)
	return p
}
