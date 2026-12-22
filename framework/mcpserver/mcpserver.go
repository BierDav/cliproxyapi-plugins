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
	"net"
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

// MaxMessageBytes bounds one JSON-RPC message between the bridge and a
// server. The SDK's in-memory transport caps messages at 16 MiB, below what
// the gateway passes on (tool arguments with uploaded files expanded to
// base64 may reach 64 MiB), so the bridge sets its own limit.
const MaxMessageBytes = 128 << 20

// Server is one MCP server of a plugin.
type Server struct {
	info Info

	mu  sync.Mutex
	gen *generation
}

// generation is one implementation set by Set. It is closed once it has been
// replaced and its last call has returned.
type generation struct {
	session *mcp.ClientSession
	server  *mcp.ServerSession
	calls   sync.WaitGroup
}

func (g *generation) close() {
	_ = g.session.Close()
	_ = g.server.Close()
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
	var next *generation
	if server != nil {
		server.AddReceivingMiddleware(callbackMiddleware)
		ct, st := pipeTransports()
		serverSession, err := server.Connect(context.Background(), st, nil)
		if err != nil {
			return fmt.Errorf("start MCP server %s: %w", s.info.Name, err)
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "cliproxy-plugin-host", Version: "1"}, nil)
		session, err := client.Connect(context.Background(), ct, nil)
		if err != nil {
			_ = serverSession.Close()
			return fmt.Errorf("connect MCP server %s: %w", s.info.Name, err)
		}
		next = &generation{session: session, server: serverSession}
	}
	s.mu.Lock()
	old := s.gen
	s.gen = next
	s.mu.Unlock()
	if old != nil {
		// No call can acquire old any more; close it after the running ones.
		go func() {
			old.calls.Wait()
			old.close()
		}()
	}
	return nil
}

// pipeTransports connects a client and a server in memory, like
// mcp.NewInMemoryTransports, with MaxMessageBytes as the message limit.
func pipeTransports() (client, server mcp.Transport) {
	c1, c2 := net.Pipe()
	return &mcp.IOTransport{Reader: c1, Writer: c1, MaxLineLength: MaxMessageBytes},
		&mcp.IOTransport{Reader: c2, Writer: c2, MaxLineLength: MaxMessageBytes}
}

// Close stops the implementation.
func (s *Server) Close() { _ = s.Set(nil) }

// acquire returns the current implementation, or nil, and keeps it open
// until release.
func (s *Server) acquire() *generation {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != nil {
		s.gen.calls.Add(1)
	}
	return s.gen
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
	// lookup returns the server's current implementation; the caller must
	// call its calls.Done when finished with it.
	lookup := func(name string) (*generation, error) {
		s, ok := byName[name]
		if !ok {
			return nil, &framework.Error{Code: "unknown_mcp_server", Message: "unknown MCP server " + name, HTTPStatus: http.StatusNotFound}
		}
		gen := s.acquire()
		if gen == nil {
			return nil, &framework.Error{Code: "mcp_server_unavailable", Message: "MCP server " + name + " is not configured", HTTPStatus: http.StatusServiceUnavailable}
		}
		return gen, nil
	}
	p.Handle(MethodToolsList, framework.Decode(func(req listRequest) (any, error) {
		gen, err := lookup(req.Server)
		if err != nil {
			return nil, err
		}
		defer gen.calls.Done()
		return listTools(context.Background(), gen.session, callbackMeta(req.HostCallbackID))
	}))
	p.Handle(MethodToolsCall, framework.Decode(func(req callRequest) (any, error) {
		gen, err := lookup(req.Server)
		if err != nil {
			return nil, err
		}
		defer gen.calls.Done()
		session := gen.session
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
