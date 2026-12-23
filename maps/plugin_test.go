package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

const lentos = `{"summary":"Lentos Kunstmuseum [0] is open until 6 PM.","places":[{"place":"places/abc","id":"abc","location":{"latitude":48.31,"longitude":14.28},
"googleMapsLinks":{"placeUrl":"https://maps.google.com/?cid=1"},"attribution":{"title":"Lentos","url":"https://maps.google.com/?cid=2"}}],"contentToken":"t"}`

// fake answers the host's HTTP callback with one response.
type fake struct {
	status int
	body   string
	down   bool
	sent   []map[string]any
}

func install(t *testing.T, f *fake, config string) {
	t.Helper()
	old := hostCall
	t.Cleanup(func() { hostCall = old })
	hostCall = func(method string, payload any) (json.RawMessage, error) {
		if method != pluginabi.MethodHostHTTPDo {
			return nil, fmt.Errorf("unexpected host call %s", method)
		}
		f.sent = append(f.sent, payload.(map[string]any))
		if f.down {
			return nil, errors.New("dial failed for secret-key")
		}
		return json.Marshal(framework.HTTPResponse{StatusCode: f.status, Body: []byte(f.body)})
	}
	request, _ := json.Marshal(map[string][]byte{"config_yaml": []byte(config)})
	if raw, failed := plugin.Call("plugin.register", request); failed || !strings.Contains(string(raw), `"mcp_servers":[{"name":"maps"`) {
		t.Fatalf("register = %s", raw)
	}
}

func ask(t *testing.T, arguments string) string {
	t.Helper()
	raw, failed := plugin.Call(mcpserver.MethodToolsCall, []byte(`{"server":"maps","name":"search_places","arguments":`+arguments+`}`))
	if failed {
		t.Fatalf("call failed: %s", raw)
	}
	return string(raw)
}

func TestAnswersWithSources(t *testing.T) {
	f := &fake{status: 200, body: lentos}
	install(t, f, "api_key: secret-key")
	got := ask(t, `{"query":"Lentos opening hours","latitude":48.31,"longitude":14.29,"language":"de"}`)
	for _, want := range []string{"open until 6 PM", `Sources (Google Maps):\n- [0] Lentos: https://maps.google.com/?cid=1 (at 48.31, 14.28)`, `"place_id":"abc"`, `"location":{"latitude":48.31,"longitude":14.28}`} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %s", want, got)
		}
	}
	if strings.Contains(got, `"isError":true`) || strings.Contains(got, "secret-key") {
		t.Errorf("result = %s", got)
	}
	if len(f.sent) != 1 || f.sent[0]["url"] != endpoint || !strings.Contains(fmt.Sprint(f.sent[0]["headers"]), "secret-key") {
		t.Fatalf("sent = %v", f.sent)
	}
	want := `{"languageCode":"de","locationBias":{"circle":{"center":{"latitude":48.31,"longitude":14.29}}},"pageSize":5,"textQuery":"Lentos opening hours"}`
	if body := string(f.sent[0]["body"].([]byte)); body != want {
		t.Errorf("body = %s", body)
	}
}

func TestFailuresWithoutARequest(t *testing.T) {
	for name, c := range map[string]struct{ config, input, want string }{
		"no key":          {"", `{"query":"q"}`, "no api_key"},
		"empty":           {"api_key: k", `{"query":" "}`, "must not be empty"},
		"half a location": {"api_key: k", `{"query":"q","latitude":1}`, "both latitude and longitude"},
		"bad location":    {"api_key: k", `{"query":"q","latitude":91,"longitude":1}`, "out of range"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fake{status: 200, body: lentos}
			install(t, f, c.config)
			got := ask(t, c.input)
			if !strings.Contains(got, `"isError":true`) || !strings.Contains(got, c.want) || len(f.sent) != 0 {
				t.Errorf("sent %d, result = %s", len(f.sent), got)
			}
		})
	}
}

func TestGoogleFailures(t *testing.T) {
	for name, c := range map[string]struct {
		f    fake
		want string
	}{
		"refused": {fake{status: 403, body: `{"error":{"message":"secret-project has no billing","details":[{"reason":"secret-project"},{"reason":"BILLING_DISABLED"}]}}`},
			"HTTP 403, BILLING_DISABLED"},
		"limit":       {fake{status: 429}, "limit is used up"},
		"outage":      {fake{status: 503}, "HTTP 503"},
		"unreachable": {fake{down: true}, "could not be reached"},
		"no sources":  {fake{status: 200, body: `{"summary":"I think it opens at 10."}`}, "no result"},
		"unreadable":  {fake{status: 200, body: `<html>`}, "unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			install(t, &c.f, "api_key: secret-key")
			got := ask(t, `{"query":"q"}`)
			if !strings.Contains(got, `"isError":true`) || !strings.Contains(got, c.want) || strings.Contains(got, "secret-") || strings.Contains(got, "I think") {
				t.Errorf("result = %s", got)
			}
		})
	}
}
