package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

var testNow = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// useClock fixes the plugin's clock at testNow for the test.
func useClock(t *testing.T) {
	t.Helper()
	old := now
	now = func() time.Time { return testNow }
	t.Cleanup(func() { now = old })
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// fakeHost answers the host callbacks for credentials: it lists and returns
// the credentials in creds (file name to JSON) and records saved ones there.
type fakeHost struct {
	mu    sync.Mutex
	creds map[string]json.RawMessage
}

func installHost(t *testing.T, creds map[string]any) *fakeHost {
	t.Helper()
	h := &fakeHost{creds: map[string]json.RawMessage{}}
	for name, c := range creds {
		h.creds[name], _ = json.Marshal(c)
	}
	old := hostCall
	hostCall = func(method string, payload any) (json.RawMessage, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		switch method {
		case pluginabi.MethodHostAuthList:
			files := []map[string]any{}
			for name, raw := range h.creds {
				var head struct{ Type string }
				_ = json.Unmarshal(raw, &head)
				files = append(files, map[string]any{"auth_index": name, "name": name, "type": head.Type})
			}
			return json.Marshal(map[string]any{"files": files})
		case pluginabi.MethodHostAuthGet:
			raw, ok := h.creds[payload.(map[string]string)["auth_index"]]
			if !ok {
				return nil, errors.New("unknown credential")
			}
			return json.Marshal(map[string]any{"json": raw})
		case pluginabi.MethodHostAuthSave:
			p := payload.(map[string]any)
			h.creds[p["name"].(string)] = p["json"].(json.RawMessage)
			return json.RawMessage(`{}`), nil
		}
		return nil, errors.New("host refused " + method)
	}
	t.Cleanup(func() { hostCall = old })
	return h
}

// linkAccount installs a fake host with one linked account of siteURL.
func linkAccount(t *testing.T, siteURL, token string) *fakeHost {
	t.Helper()
	return installHost(t, map[string]any{"mcp-moodle-test-1.json": account{Type: providerKey, URL: siteURL, Token: token, FullName: "Student", LinkedAt: "2026-12-01T00:00:00Z"}})
}

// session connects an MCP client to a fresh server with every tool.
func session(t *testing.T) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := newMCPServer().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// callText calls a tool and returns its text and error flag.
func callText(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	text := ""
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	return text, res.IsError
}
