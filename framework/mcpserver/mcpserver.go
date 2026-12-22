// Package mcpserver lets a plugin serve MCP tools through the host's MCP
// gateway. A plugin builds an ordinary go-sdk *mcp.Server and registers it;
// the package declares it in plugin.register (capabilities.mcp_servers) and
// answers the host's mcp.tools.list and mcp.tools.call methods through an
// in-process client session.
//
// The capability is a CLIProxyAPI fork patch ("plugin-mcp"): the official host
// ignores the declaration and never calls these methods.
//
//	srv := mcpserver.New(mcpserver.Info{Name: "library", Title: "Library"})
//	srv.Set(buildServer())             // again whenever the configuration changes
//	mcpserver.Register(plugin, srv)
package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Host methods of the capability.
const (
	MethodToolsList = "mcp.tools.list"
	MethodToolsCall = "mcp.tools.call"
)

// Info describes a server to the host. Name is the gateway upstream name and
// tool prefix: letters, digits and '-', at most 32 characters.
type Info struct {
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

// Server is one MCP server of a plugin.
type Server struct {
	info Info

	mu      sync.Mutex
	session *mcp.ClientSession
	server  *mcp.ServerSession
}

// New returns a server without tools; Set gives it its implementation.
func New(info Info) *Server {
	return &Server{info: info}
}

// Info returns the server's description.
func (s *Server) Info() Info { return s.info }

// Set replaces the implementation. Calls in flight finish on the old one.
// A nil server leaves the server without tools. Set adds a middleware to
// server that makes CallbackID work in its handlers.
func (s *Server) Set(server *mcp.Server) error {
	var session *mcp.ClientSession
	var serverSession *mcp.ServerSession
	if server != nil {
		server.AddReceivingMiddleware(callbackMiddleware)
		ct, st := mcp.NewInMemoryTransports()
		var err error
		if serverSession, err = server.Connect(context.Background(), st, nil); err != nil {
			return fmt.Errorf("start MCP server %s: %w", s.info.Name, err)
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "cliproxy-plugin-host", Version: "1"}, nil)
		if session, err = client.Connect(context.Background(), ct, nil); err != nil {
			_ = serverSession.Close()
			return fmt.Errorf("connect MCP server %s: %w", s.info.Name, err)
		}
	}
	s.mu.Lock()
	oldSession, oldServer := s.session, s.server
	s.session, s.server = session, serverSession
	s.mu.Unlock()
	if oldSession != nil {
		_ = oldSession.Close()
	}
	if oldServer != nil {
		_ = oldServer.Close()
	}
	return nil
}

// Close stops the implementation.
func (s *Server) Close() { _ = s.Set(nil) }

func (s *Server) current() *mcp.ClientSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session
}

// Register declares servers in p's registration and serves the host methods.
// Call it once, before the plugin is handed to abi.Serve.
func Register(p *framework.Plugin, servers ...*Server) {
	byName := make(map[string]*Server, len(servers))
	for _, s := range servers {
		byName[s.info.Name] = s
		p.Capabilities.MCPServers = append(p.Capabilities.MCPServers, framework.MCPServerInfo{
			Name: s.info.Name, Title: s.info.Title, Description: s.info.Description,
		})
	}
	lookup := func(name string) (*mcp.ClientSession, error) {
		s, ok := byName[name]
		if !ok {
			return nil, &framework.Error{Code: "unknown_mcp_server", Message: "unknown MCP server " + name, HTTPStatus: http.StatusNotFound}
		}
		session := s.current()
		if session == nil {
			return nil, &framework.Error{Code: "mcp_server_unavailable", Message: "MCP server " + name + " is not configured", HTTPStatus: http.StatusServiceUnavailable}
		}
		return session, nil
	}
	p.Handle(MethodToolsList, framework.Decode(func(req listRequest) (any, error) {
		session, err := lookup(req.Server)
		if err != nil {
			return nil, err
		}
		return listTools(context.Background(), session, callbackMeta(req.HostCallbackID))
	}))
	p.Handle(MethodToolsCall, framework.Decode(func(req callRequest) (any, error) {
		session, err := lookup(req.Server)
		if err != nil {
			return nil, err
		}
		var args any
		if len(req.Arguments) > 0 && string(req.Arguments) != "null" {
			args = req.Arguments
		}
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Meta: callbackMeta(req.HostCallbackID), Name: req.Name, Arguments: args})
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(result)
		if err != nil {
			return nil, err
		}
		return callResponse{Result: raw}, nil
	}))
}

type listRequest struct {
	Server         string `json:"server"`
	HostCallbackID string `json:"host_callback_id"`
}

type listResponse struct {
	Tools []json.RawMessage `json:"tools"`
}

type callRequest struct {
	Server         string          `json:"server"`
	Name           string          `json:"name"`
	Arguments      json.RawMessage `json:"arguments"`
	HostCallbackID string          `json:"host_callback_id"`
}

type callResponse struct {
	Result json.RawMessage `json:"result"`
}

func listTools(ctx context.Context, session *mcp.ClientSession, meta mcp.Meta) (listResponse, error) {
	out := listResponse{Tools: []json.RawMessage{}}
	for tool, err := range session.Tools(ctx, &mcp.ListToolsParams{Meta: meta}) {
		if err != nil {
			return listResponse{}, err
		}
		raw, errMarshal := json.Marshal(tool)
		if errMarshal != nil {
			return listResponse{}, errMarshal
		}
		out.Tools = append(out.Tools, raw)
	}
	return out, nil
}

type callbackIDKey struct{}

// callbackMetaKey carries the host callback ID from the bridge to the server
// across the in-memory transport.
const callbackMetaKey = "cliproxy.plugin/host_callback_id"

func callbackMeta(id string) mcp.Meta {
	if id == "" {
		return nil
	}
	return mcp.Meta{callbackMetaKey: id}
}

// callbackMiddleware moves the callback ID from the request metadata into the
// handler context.
func callbackMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if params := req.GetParams(); params != nil {
			if id, ok := params.GetMeta()[callbackMetaKey].(string); ok {
				ctx = ContextWithCallbackID(ctx, id)
			}
		}
		return next(ctx, method, req)
	}
}

// ContextWithCallbackID returns ctx carrying the host callback ID of the
// current host call.
func ContextWithCallbackID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, callbackIDKey{}, id)
}

// CallbackID returns the host callback ID of the host call a tool handler
// runs in, for host callbacks such as framework.Host.Do. It is empty outside
// a host call.
func CallbackID(ctx context.Context) string {
	id, _ := ctx.Value(callbackIDKey{}).(string)
	return id
}
