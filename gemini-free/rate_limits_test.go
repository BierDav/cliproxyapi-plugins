package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const quotaRejection = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"private account detail","details":[
  {"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{
    "quotaMetric":"aiplatform.googleapis.com/generate_content_requests","quotaId":"GenerateContentRequestsPerMinute","subject":"private project detail"}]},
  {"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"17.2s"}]}}`

func TestGoogleRateLimitHints(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 30, 0, 0, time.UTC)
	const resetDelay = `[{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quotaResetDelay":"10.1s"}}]}}]`
	for _, tc := range []struct {
		name, header, body string
		seconds            int
	}{
		{"retry info rounds up", "3", quotaRejection, 18},
		{"longer HTTP date", now.Add(30 * time.Second).Format(http.TimeFormat), quotaRejection, 30},
		{"HTTP delay without a body", "20", "", 20},
		{"wrapped quota reset delay", "", resetDelay, 11},
		{"no usable delay", now.Add(-time.Second).Format(http.TimeFormat), "invalid response", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := googleRateLimit("generate", http.Header{"Retry-After": {tc.header}}, []byte(tc.body), now)
			if seconds, allModels := err.QuotaLimit(); seconds != tc.seconds || allModels {
				t.Fatalf("got %ds cooldown, account-wide=%t, want %ds per model", seconds, allModels, tc.seconds)
			}
		})
	}
}

func TestVertexRejectionCarriesModelCooldown(t *testing.T) {
	for _, method := range []string{pluginabi.MethodExecutorExecute, pluginabi.MethodExecutorExecuteStream} {
		t.Run(method, func(t *testing.T) {
			requests, reads, closes := 0, 0, 0
			headers := http.Header{"Retry-After": {"3"}}
			p := newProvider(framework.Host{Call: func(name string, input any) (json.RawMessage, error) {
				switch name {
				case pluginabi.MethodHostHTTPDo:
					requests++
					return json.Marshal(framework.HTTPResponse{StatusCode: 429, Headers: headers, Body: []byte(quotaRejection)})
				case pluginabi.MethodHostHTTPDoStream:
					requests++
					return json.Marshal(map[string]any{"status_code": 429, "headers": headers, "stream_id": "rejected"})
				case pluginabi.MethodHostHTTPStreamRead:
					reads++
					if reads == 1 {
						return json.Marshal(framework.StreamChunk{Payload: []byte(quotaRejection[:20])})
					}
					return json.Marshal(framework.StreamChunk{Payload: []byte(quotaRejection[20:]), Done: true})
				case pluginabi.MethodHostHTTPStreamClose:
					closes++
					return json.RawMessage(`{}`), nil
				default:
					t.Fatalf("unexpected callback %s", name)
					return nil, nil
				}
			}})
			if err := p.configure([]byte("vertex_models: " + vertexModel)); err != nil {
				t.Fatal(err)
			}
			c := credential{Type: provider, Project: "cliproxy-gf-0000000000000000", Email: "owner@example.test", Key: fakeKey, Vertex: trialProj, Refresh: "test-refresh"}
			hash := sha256.Sum256([]byte(c.Refresh))
			p.tokens[hex.EncodeToString(hash[:])] = accessToken{value: "vertex-access", expires: time.Now().Add(time.Hour)}
			allowCredit(p, trialProj)
			auth := c.auth()
			if cooling, present := auth.Metadata["disable_cooling"]; !present || cooling != false {
				t.Fatal("Gemini credential did not opt into CLIProxyAPI cooling")
			}
			payload, err := json.Marshal(rpc{StreamID: "destination", ExecutorRequest: pluginapi.ExecutorRequest{
				Model: defaultPool + "/" + vertexModel, StorageJSON: auth.StorageJSON, SourceFormat: "gemini", Payload: []byte(`{}`),
			}})
			if err != nil {
				t.Fatal(err)
			}
			raw, failed := p.plugin().Call(method, payload)
			var envelope pluginabi.Envelope
			if err := json.Unmarshal(raw, &envelope); err != nil {
				t.Fatal(err)
			}
			limit := envelope.Error
			if !failed || limit == nil || limit.Code != "gemini_free_error" || limit.HTTPStatus != 429 || !limit.Retryable || limit.RetryAfterSeconds != 18 {
				t.Fatalf("unexpected 429 envelope %s", raw)
			}
			if !strings.Contains(limit.Message, "aiplatform.googleapis.com/generate_content_requests / GenerateContentRequestsPerMinute") || strings.Contains(limit.Message, "private") {
				t.Fatalf("incorrect public diagnostic %q", limit.Message)
			}
			if requests != 1 || (method == pluginabi.MethodExecutorExecuteStream && (reads != 2 || closes != 1)) {
				t.Fatalf("unexpected callbacks: %d requests, %d reads, %d stream closes", requests, reads, closes)
			}
		})
	}
}
