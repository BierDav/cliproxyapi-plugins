package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type echoIn struct {
	Text string `json:"text"`
}

type echoOut struct {
	Echo       string `json:"echo"`
	CallbackID string `json:"callback_id"`
}

func echoServer(prefix string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "echo", Version: "1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "echo", Description: "Echo text."}, func(ctx context.Context, _ *mcp.CallToolRequest, in echoIn) (*mcp.CallToolResult, echoOut, error) {
		return nil, echoOut{Echo: prefix + in.Text, CallbackID: CallbackID(ctx)}, nil
	})
	return srv
}

func call(t *testing.T, p *framework.Plugin, method, request string) (json.RawMessage, bool) {
	t.Helper()
	raw, failed := p.Call(method, []byte(request))
	var env struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("envelope %s: %v", raw, err)
	}
	if failed {
		return raw, false
	}
	return env.Result, true
}

func TestRegisterDeclaresAndServesTools(t *testing.T) {
	p := &framework.Plugin{}
	srv := New(Info{Name: "echo", Title: "Echo"})
	if err := srv.Set(echoServer("")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	Register(p, srv)

	reg, ok := call(t, p, "plugin.register", `{}`)
	if !ok || !strings.Contains(string(reg), `"mcp_servers":[{"name":"echo","title":"Echo"}]`) {
		t.Fatalf("registration = %s", reg)
	}

	list, ok := call(t, p, MethodToolsList, `{"server":"echo"}`)
	if !ok {
		t.Fatalf("list failed: %s", list)
	}
	var tools struct {
		Tools []mcp.Tool `json:"tools"`
	}
	if err := json.Unmarshal(list, &tools); err != nil || len(tools.Tools) != 1 || tools.Tools[0].Name != "echo" || tools.Tools[0].InputSchema == nil {
		t.Fatalf("tools = %s (%v)", list, err)
	}

	res, ok := call(t, p, MethodToolsCall, `{"server":"echo","name":"echo","arguments":{"text":"hi"},"host_callback_id":"cb-1"}`)
	if !ok {
		t.Fatalf("call failed: %s", res)
	}
	var out struct {
		Result mcp.CallToolResult `json:"result"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		t.Fatal(err)
	}
	structured, _ := json.Marshal(out.Result.StructuredContent)
	if out.Result.IsError || string(structured) != `{"callback_id":"cb-1","echo":"hi"}` {
		t.Fatalf("result = %s", res)
	}

	// Replacing the implementation takes effect on the next call.
	if err := srv.Set(echoServer("new:")); err != nil {
		t.Fatal(err)
	}
	res, _ = call(t, p, MethodToolsCall, `{"server":"echo","name":"echo","arguments":{"text":"x"}}`)
	if !strings.Contains(string(res), `new:x`) {
		t.Fatalf("after Set: %s", res)
	}

	// Invalid arguments are a tool error, not an RPC failure.
	res, ok = call(t, p, MethodToolsCall, `{"server":"echo","name":"echo","arguments":{"text":5}}`)
	if !ok || !strings.Contains(string(res), `"isError":true`) {
		t.Fatalf("bad arguments: %s", res)
	}
}

func TestUnknownAndUnconfiguredServers(t *testing.T) {
	p := &framework.Plugin{}
	srv := New(Info{Name: "idle"})
	Register(p, srv)
	if raw, ok := call(t, p, MethodToolsList, `{"server":"nope"}`); ok || !strings.Contains(string(raw), "unknown_mcp_server") {
		t.Fatalf("unknown server: %s", raw)
	}
	if raw, ok := call(t, p, MethodToolsCall, `{"server":"idle","name":"x"}`); ok || !strings.Contains(string(raw), "not configured") {
		t.Fatalf("unconfigured server: %s", raw)
	}
}
