// Package main is the oebb plugin: an MCP server, served through the host's
// MCP gateway as "oebb", that finds public transport stops and connections in
// Austria with the timetable behind ÖBB's Scotty.
//
// It needs a host with the "plugin-mcp" fork patch; other hosts load it but
// never expose its tools.
package main

import (
	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/abi"
	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const pluginVersion = "0.1.0"

const serverName = "oebb"

var server = mcpserver.New(mcpserver.Info{
	Name:        serverName,
	Title:       "ÖBB timetable",
	Description: "Finds public transport stops and connections in Austria: trains, regional buses, trams and undergrounds, with delays.",
})

var plugin = newPlugin()

func init() { abi.Serve(plugin) }

func main() {}

func newPlugin() *framework.Plugin {
	p := &framework.Plugin{
		Metadata: pluginapi.Metadata{
			Name:             "ÖBB timetable",
			Version:          pluginVersion,
			Author:           "BierDav",
			GitHubRepository: "https://github.com/BierDav/cliproxyapi-plugins/tree/main/oebb",
		},
		ErrorCode: "oebb_error",
		// There are no settings.
		Configure: func([]byte) error { return server.Set(newServer()) },
		Shutdown:  server.Close,
	}
	mcpserver.Register(p, server)
	return p
}
