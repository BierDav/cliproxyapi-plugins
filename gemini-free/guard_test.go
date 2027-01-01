package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/tidwall/gjson"
)

// reading is a credit reading reported age ago with spent of 269.43 used.
func reading(spent, charged float64, age time.Duration) *creditView {
	published := time.Now().Add(-age)
	return &creditView{open: true, ends: time.Now().Add(30 * 24 * time.Hour),
		cost: &creditReport{Budget: 269.43, Cost: spent + charged, Currency: "EUR", published: published},
		net:  &creditReport{Budget: 269.43, Cost: charged, Currency: "EUR", published: published}}
}

// allowCredit gives a project enough credit for a test's requests.
func allowCredit(p *providerPlugin, project string) {
	state := p.credit(project)
	state.view, state.nextRead = reading(0, 0, 0), time.Now().Add(time.Hour)
}

func TestGuardDecision(t *testing.T) {
	now := time.Now()
	change := func(v *creditView, edit func(*creditView)) *creditView { edit(v); return v }
	for _, tc := range []struct {
		name string
		view *creditView
		uses []creditUse
		want string // part of the refusal, or empty when the request may run
	}{
		{"credit left", reading(100, 0, time.Minute), nil, ""},
		{"earlier charges with new credit", reading(100, 50, time.Minute), nil, ""},
		{"never read", nil, nil, "is unknown"},
		{"credit used up", reading(269.43, 44.78, time.Minute), nil, "€0.00 of credit left"},
		{"only the reserve left", reading(243, 0, time.Minute), nil, "€26.43 of credit left"},
		{"unreported usage", reading(200, 0, time.Minute), []creditUse{{now, 45}}, "up to €45.00"},
		{"usage within the billing lag", reading(200, 0, time.Minute), []creditUse{{now.Add(-23 * time.Hour), 45}}, "up to €45.00"},
		{"usage already reported", reading(200, 0, time.Minute), []creditUse{{now.Add(-25 * time.Hour), 45}}, ""},
		{"stale report", reading(0, 0, 13*time.Hour), nil, "last reported"},
		{"no report", change(reading(0, 0, 0), func(v *creditView) { v.net = nil }), nil, "not reported"},
		{"trial over", change(reading(0, 0, 0), func(v *creditView) { v.ends = now.Add(-time.Hour) }), nil, "ends or ended"},
		{"trial about to end", change(reading(0, 0, 0), func(v *creditView) { v.ends = now.Add(30 * time.Minute) }), nil, "ends or ended"},
		{"unknown trial", change(reading(0, 0, 0), func(v *creditView) { v.ends = time.Time{} }), nil, "trial is unknown"},
		{"closed account", change(reading(0, 0, 0), func(v *creditView) { v.open = false }), nil, "is closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := (&creditState{view: tc.view, uses: tc.uses}).check("owner@example.test", now)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused a covered request: %v", err)
				}
				return
			}
			var blocked *creditBlocked
			if !errors.As(err, &blocked) || !strings.Contains(err.Error(), tc.want) || blocked.retry <= 0 {
				t.Fatalf("got %v, want a refusal with %q", err, tc.want)
			}
		})
	}
}

// guarded serves Google's credit calls from f and counts generation requests.
func guarded(t *testing.T, f *creditFake, generate func(name string, input any) (json.RawMessage, error)) *providerPlugin {
	t.Helper()
	t.Setenv("CLIPROXY_GEMINI_FREE_OAUTH_CLIENT_SECRET", "oauth-client-secret")
	p := f.provider(t)
	google := p.host.Call
	p.host = framework.Host{Call: func(name string, input any) (json.RawMessage, error) {
		if r, ok := input.(map[string]any); !ok || name != pluginabi.MethodHostHTTPDo || strings.HasPrefix(r["url"].(string), vertexAPI) {
			return generate(name, input)
		}
		return google(name, input)
	}}
	if err := p.configure([]byte("oauth_client_id: " + fakeClient + "\nvertex_models: gemini-4-neon\nvertex_credit: 269.43\n")); err != nil {
		t.Fatal(err)
	}
	return p
}

func guardedRequest() rpc {
	c := credential{Type: provider, Project: "cliproxy-gf-0000000000000000", Email: "owner@example.test", Key: fakeKey, Vertex: "trial-project-1", Refresh: "refresh"}
	return rpc{StreamID: "destination", ExecutorRequest: pluginapi.ExecutorRequest{Model: "gcp/" + vertexModel, StorageJSON: c.auth().StorageJSON,
		SourceFormat: "gemini", Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`)}}
}

func pulled(spent, charged float64) string {
	at := time.Now().UTC().Format(time.RFC3339)
	return `{"receivedMessages":[` + report(costLabel, spent+charged, fullPeriod, at) + `,` + report(netLabel, charged, fullPeriod, at) + `]}`
}

func TestUsedUpCreditNeverReachesVertex(t *testing.T) {
	trial := time.Now().Add(-10 * 24 * time.Hour).UTC().Truncate(time.Second)
	for _, method := range []string{pluginabi.MethodExecutorExecute, pluginabi.MethodExecutorExecuteStream} {
		f := &creditFake{trial: trial, open: true, pulls: []string{pulled(269.43, 44.78)}}
		p := guarded(t, f, func(name string, _ any) (json.RawMessage, error) {
			t.Fatalf("%s reached Vertex AI without credit", name)
			return nil, nil
		})
		payload, _ := json.Marshal(guardedRequest())
		for range 2 { // the second request uses the same reading
			raw, failed := p.plugin().Call(method, payload)
			var envelope pluginabi.Envelope
			if err := json.Unmarshal(raw, &envelope); err != nil {
				t.Fatal(err)
			}
			if limit := envelope.Error; !failed || limit == nil || limit.HTTPStatus != 429 || !limit.Retryable || limit.RetryAfterSeconds <= 0 ||
				limit.Code == framework.CredentialQuotaCode || !strings.HasPrefix(limit.Message, "Blocked to avoid Google Cloud charges") {
				t.Fatalf("unexpected refusal %s", raw)
			}
		}
	}
}

func TestUnreportedUsageStopsRequests(t *testing.T) {
	trial := time.Now().Add(-10 * 24 * time.Hour).UTC().Truncate(time.Second)
	// 2 million output tokens cost an estimated 32 per response.
	const answer = `{"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1500000,"thoughtsTokenCount":500000}}`
	for _, method := range []string{pluginabi.MethodExecutorExecute, pluginabi.MethodExecutorExecuteStream} {
		f := &creditFake{trial: trial, open: true, pulls: []string{pulled(200, 0)}}
		calls := 0
		p := guarded(t, f, func(name string, _ any) (json.RawMessage, error) {
			switch name {
			case pluginabi.MethodHostHTTPDo:
				calls++
				return json.Marshal(framework.HTTPResponse{StatusCode: 200, Body: []byte(answer)})
			case pluginabi.MethodHostHTTPDoStream:
				calls++
				return json.Marshal(map[string]any{"status_code": 200, "stream_id": "upstream"})
			case pluginabi.MethodHostHTTPStreamRead:
				return json.Marshal(framework.StreamChunk{Payload: []byte("data: " + answer + "\n\n"), Done: true})
			}
			return json.RawMessage(`{}`), nil
		})
		state := p.credit("trial-project-1")
		for want := 1; want <= 2; want++ {
			if _, err := p.execute(method, guardedRequest()); err != nil {
				t.Fatalf("request %d was refused: %v", want, err)
			}
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
				p.mu.Lock()
				recorded := len(state.uses)
				p.mu.Unlock()
				if recorded == want {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("recorded %d responses, want %d", recorded, want)
				}
			}
		}
		// 69.43 is left, 64 of it is used but unreported, and 26.94 is reserved.
		if _, err := p.execute(method, guardedRequest()); err == nil || calls != 2 {
			t.Fatalf("usage Google had not reported did not stop requests: %d calls, %v", calls, err)
		}
	}
}

func TestFailedReadKeepsTheLastReading(t *testing.T) {
	broken := newProvider(framework.Host{Call: func(string, any) (json.RawMessage, error) { return nil, errors.New("offline") }})
	t.Setenv("CLIPROXY_GEMINI_FREE_OAUTH_CLIENT_SECRET", "oauth-client-secret")
	if err := broken.configure([]byte("oauth_client_id: " + fakeClient)); err != nil {
		t.Fatal(err)
	}
	c := credential{Email: "owner@example.test", Vertex: "trial-project-1", Refresh: "refresh"}
	if err := broken.guardCredit("", c); err == nil || !strings.Contains(err.Error(), "is unknown") {
		t.Fatalf("an unreadable credit allowed a request: %v", err)
	}
	state := broken.credit(c.Vertex)
	state.view, state.nextRead = reading(0, 0, time.Hour), time.Time{}
	if err := broken.guardCredit("", c); err != nil {
		t.Fatalf("one failed read discarded a recent reading: %v", err)
	}
	state.view, state.nextRead = reading(0, 0, 13*time.Hour), time.Time{}
	if err := broken.guardCredit("", c); err == nil {
		t.Fatal("a stale reading allowed a request")
	}
}

func TestRecordUse(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		bytes       int
		want        float64
	}{
		{"cached and thinking tokens", `{"promptTokenCount":1000000,"cachedContentTokenCount":900000,"candidatesTokenCount":1000,"thoughtsTokenCount":9000}`, 1, 0.35 + 0.18 + 0.16},
		{"no token counts", ``, 400_000, 0.35},
		{"no token counts for a large upload", ``, 100 << 20, maxInputTokens * inputPrice},
	} {
		p := newProvider(framework.Host{})
		p.recordUse("trial-project-1", gjson.Parse(tc.usage), tc.bytes)
		if got := p.credit("trial-project-1").uses[0].cost; fmt.Sprintf("%.4f", got) != fmt.Sprintf("%.4f", tc.want) {
			t.Fatalf("%s: estimated %.4f, want %.4f", tc.name, got, tc.want)
		}
	}
}
