package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

// fakeHost answers the host callbacks for credentials from creds (file name
// to JSON) and records saved ones there.
type fakeHost struct {
	mu    sync.Mutex
	creds map[string]json.RawMessage
}

func installHost(t *testing.T, accounts ...account) *fakeHost {
	t.Helper()
	h := &fakeHost{creds: map[string]json.RawMessage{"other.json": json.RawMessage(`{"type":"mcp-moodle","url":"https://m.example","token":"x"}`)}}
	for _, a := range accounts {
		a.Type = providerKey
		h.creds[fileName(a)] = encode(a)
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

// request is one request a fake Sentry received.
type request struct {
	Method, Path, Query, Token, Body string
}

// fakeSentry serves fixed JSON answers by "METHOD path" and records what it
// was asked. Tokens starting with "bad" are refused.
type fakeSentry struct {
	*httptest.Server
	mu       sync.Mutex
	answers  map[string]string
	next     string // Link cursor sent with every answer
	requests []request
}

const indexAnswer = `{"version":"0","auth":{"scopes":["event:write","org:read","project:write"]},"user":{"id":"7","username":"dev","email":"dev@example.com","name":"Dev"}}`

func newSentry(t *testing.T, answers map[string]string) *fakeSentry {
	t.Helper()
	s := &fakeSentry{answers: map[string]string{
		"GET /api/0/":               indexAnswer,
		"GET /api/0/organizations/": `[{"slug":"acme","name":"Acme"}]`,
	}}
	for k, v := range answers {
		s.answers[k] = v
	}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			body.Write(buf[:n])
			if err != nil {
				break
			}
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		s.mu.Lock()
		s.requests = append(s.requests, request{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, token, body.String()})
		answer, ok := s.answers[r.Method+" "+r.URL.EscapedPath()]
		next := s.next
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case token == "" || strings.HasPrefix(token, "bad"):
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"Invalid token"}`))
		case !ok:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"detail":"The requested resource does not exist"}`))
		default:
			w.Header().Set("Link", `<https://x/?cursor=0:0:1>; rel="previous"; results="false"; cursor="0:0:1", <https://x/?cursor=`+next+`>; rel="next"; results="`+map[bool]string{true: "true", false: "false"}[next != ""]+`"; cursor="`+next+`"`)
			_, _ = w.Write([]byte(answer))
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// trust makes the plugin's client accept the test servers' certificate (all
// httptest servers share one).
func trust(t *testing.T, s *fakeSentry) {
	t.Helper()
	old := httpClient
	httpClient = sameHostClient(s.Client())
	t.Cleanup(func() { httpClient = old })
}

func (s *fakeSentry) host() string { return strings.TrimPrefix(s.URL, "https://") }

func (s *fakeSentry) account(user, token string) account {
	return account{URL: s.URL, Token: token, User: user, UserID: user}
}

// last returns the last request.
func (s *fakeSentry) last() request {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) == 0 {
		return request{}
	}
	return s.requests[len(s.requests)-1]
}

// setup links one account of a fake Sentry.
func setup(t *testing.T, answers map[string]string) *fakeSentry {
	t.Helper()
	s := newSentry(t, answers)
	trust(t, s)
	installHost(t, s.account("dev@example.com", "good"))
	return s
}

// callTool calls a tool through a fresh MCP session.
func callTool(t *testing.T, name string, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ss, err := newMCPServer().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	text := ""
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	return res, text
}

// mustCall calls a tool that has to succeed.
func mustCall(t *testing.T, name string, args map[string]any) string {
	t.Helper()
	res, text := callTool(t, name, args)
	if res.IsError {
		t.Fatalf("%s failed: %s", name, text)
	}
	return text
}

func wantAll(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("missing %q in:\n%s", p, text)
		}
	}
}
