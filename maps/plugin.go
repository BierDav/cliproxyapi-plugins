// Package main is the maps plugin: an MCP server, served through the host's
// MCP gateway as "maps", that answers questions about places and routes from
// Google Maps. It calls Google's Maps Experience agent tools with an API key from the
// plugin's settings.
//
// It needs a host with the "plugin-mcp" fork patch; other hosts load it but
// never expose its tools.
package main

import (
	"fmt"
	"strings"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/abi"
	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const pluginVersion = "0.2.0"

const serverName = "maps"

var server = mcpserver.New(mcpserver.Info{
	Name:        serverName,
	Title:       "Google Maps",
	Description: "Answers questions about places from Google Maps: what and where they are, opening hours, what is nearby, how far it is.",
})

var hostCall framework.Caller = abi.Call

func host() framework.Host { return framework.Host{Call: hostCall} }

var plugin = newPlugin()

func init() { abi.Serve(plugin) }

func main() {}

// configure builds the MCP server for a configuration and swaps it in.
func configure(configYAML []byte) error {
	var cfg struct {
		Key string `yaml:"api_key"`
	}
	if err := yaml.Unmarshal(configYAML, &cfg); err != nil {
		return fmt.Errorf("invalid maps configuration: %w", err)
	}
	return server.Set(newServer(strings.TrimSpace(cfg.Key)))
}

func newPlugin() *framework.Plugin {
	p := &framework.Plugin{
		Metadata: pluginapi.Metadata{
			Name:             "Google Maps",
			Version:          pluginVersion,
			Author:           "BierDav",
			GitHubRepository: "https://github.com/BierDav/cliproxyapi-plugins/tree/main/maps",
			ConfigFields: []pluginapi.ConfigField{
				{Name: "api_key", Type: pluginapi.ConfigFieldTypeString, Description: "Google Cloud API key, restricted to Maps Experience agent tools."},
			},
		},
		ErrorCode: "maps_error",
		Configure: configure,
		Shutdown:  server.Close,
	}
	mcpserver.Register(p, server)
	return p
}
