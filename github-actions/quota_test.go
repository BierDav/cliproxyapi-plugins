package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// fakeBilling answers GitHub's REST API for one account with the given
// responses by path, and counts the requests.
func fakeBilling(t *testing.T, responses map[string]pluginapi.HTTPResponse) map[string]int {
	t.Helper()
	seen := map[string]int{}
	oldCall, oldNow := hostCall, now
	now = func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) }
	publicMu.Lock()
	clear(publicRepos)
	publicMu.Unlock()
	hostCall = func(method string, payload any) (json.RawMessage, error) {
		p := payload.(map[string]any)
		if method != pluginabi.MethodHostHTTPDo || p["method"] != http.MethodGet {
			return nil, errors.New("host refused " + method)
		}
		if p["headers"].(http.Header).Get("Authorization") != "Bearer github_pat_x" {
			return nil, errors.New("wrong token")
		}
		path := strings.TrimPrefix(p["url"].(string), githubAPI)
		seen[path]++
		resp, ok := responses[path]
		if !ok {
			resp = pluginapi.HTTPResponse{StatusCode: 404, Body: []byte(`{"message":"Not Found"}`)}
		}
		return json.Marshal(resp)
	}
	t.Cleanup(func() { hostCall, now = oldCall, oldNow })
	return seen
}

const billingPath = "/users/octocat/settings/billing/usage?year=2026&month=12"

func fetchQuota(t *testing.T) (pluginapi.QuotaFetchResponse, error) {
	t.Helper()
	storage := `{"type":"github-actions","login":"octocat","token":"github_pat_x"}`
	raw, err := call(t, pluginabi.MethodQuotaFetch, map[string]any{"provider": providerKey, "auth_id": "github-actions-octocat.json",
		"storage_json": []byte(storage), "host_callback_id": "cb"})
	var resp pluginapi.QuotaFetchResponse
	if err == nil {
		_ = json.Unmarshal(raw, &resp)
	}
	return resp, err
}

func TestQuotaCountsPrivateActionsMinutes(t *testing.T) {
	seen := fakeBilling(t, map[string]pluginapi.HTTPResponse{
		billingPath: {StatusCode: 200, Body: []byte(`{"usageItems":[
			{"product":"actions","sku":"actions_linux","unitType":"Minutes","quantity":300,"netAmount":0,"repositoryName":"private-ci"},
			{"product":"actions","sku":"actions_macos","unitType":"Minutes","quantity":10,"netAmount":0,"repositoryName":"private-ci"},
			{"product":"actions","sku":"actions_windows","unitType":"Minutes","quantity":50,"netAmount":0,"repositoryName":"gone"},
			{"product":"actions","sku":"actions_linux","unitType":"Minutes","quantity":999,"netAmount":0,"repositoryName":"open-source"},
			{"product":"actions","sku":"actions_storage","unitType":"GigabyteHours","quantity":5,"netAmount":0,"repositoryName":"private-ci"},
			{"product":"copilot","sku":"copilot","unitType":"UserMonths","quantity":1,"netAmount":0}]}`)},
		"/user":                      {StatusCode: 200, Body: []byte(`{"login":"octocat","plan":{"name":"pro"}}`)},
		"/repos/octocat/private-ci":  {StatusCode: 200, Body: []byte(`{"private":true}`)},
		"/repos/octocat/open-source": {StatusCode: 200, Body: []byte(`{"private":false}`)},
	})
	resp, err := fetchQuota(t)
	if err != nil {
		t.Fatal(err)
	}
	// 300 + 10*10 + 50*2 private minutes; the public repository runs free.
	if resp.Subscription.Plan != "GitHub Pro" || resp.Summary[0].Value != 500 || resp.Summary[1].Value != 3000 || len(resp.Summary) != 2 {
		t.Fatalf("quota %+v %+v", resp.Subscription, resp.Summary)
	}
	bucket := resp.Groups[0].Buckets[0]
	if bucket.RemainingFraction < 0.833 || bucket.RemainingFraction > 0.834 || bucket.ResetTime != "2027-01-01T00:00:00Z" {
		t.Fatalf("bucket %+v", bucket)
	}
	// A repository's visibility is read once.
	if _, err := fetchQuota(t); err != nil || seen["/repos/octocat/private-ci"] != 1 || seen["/repos/octocat/gone"] != 1 {
		t.Fatalf("repository reads %v, %v", seen, err)
	}
}

func TestQuotaIsUsedUpOnceGitHubBills(t *testing.T) {
	fakeBilling(t, map[string]pluginapi.HTTPResponse{
		billingPath: {StatusCode: 200, Body: []byte(`{"usageItems":[
			{"product":"actions","sku":"actions_linux","unitType":"minutes","quantity":100,"netAmount":1.234,"repositoryName":"ci"}]}`)},
		"/user":             {StatusCode: 200, Body: []byte(`{"plan":{"name":"free"}}`)},
		"/repos/octocat/ci": {StatusCode: 200, Body: []byte(`{"private":true}`)},
	})
	resp, err := fetchQuota(t)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Groups[0].Buckets[0].RemainingFraction != 0 || resp.Subscription.Plan != "GitHub Free" ||
		len(resp.Summary) != 3 || resp.Summary[2].Value != 1.23 || resp.Summary[2].Currency != "USD" {
		t.Fatalf("quota %+v %+v", resp.Groups, resp.Summary)
	}
}

func TestQuotaNamesTheMissingPlanPermission(t *testing.T) {
	fakeBilling(t, map[string]pluginapi.HTTPResponse{
		billingPath: {StatusCode: 403, Body: []byte(`{"message":"Resource not accessible by personal access token"}`)},
	})
	_, err := fetchQuota(t)
	var status interface{ StatusCode() int }
	if err == nil || !strings.Contains(err.Error(), "Plan (read)") || !errors.As(err, &status) || status.StatusCode() != 403 {
		t.Fatalf("error %v", err)
	}
	fakeBilling(t, map[string]pluginapi.HTTPResponse{billingPath: {StatusCode: 401}})
	if _, err := fetchQuota(t); err == nil || !strings.Contains(err.Error(), "refused the token") {
		t.Fatalf("error %v", err)
	}
	raw, err := call(t, pluginabi.MethodQuotaDescribe, nil)
	if err != nil || !strings.Contains(string(raw), `"display_name":"GitHub Actions"`) || !strings.Contains(string(raw), providerKey) {
		t.Fatalf("describe %s, %v", raw, err)
	}
}
