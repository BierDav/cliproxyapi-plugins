package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// includedMinutes is the Actions minutes a personal plan includes each
// month. Only private repositories use them (public ones run free), and a
// Windows minute counts twice, a macOS minute ten times.
var includedMinutes = map[string]float64{"free": 2000, "pro": 3000}

var minuteMultipliers = []struct {
	word   string
	factor float64
}{{"macos", 10}, {"windows", 2}}

// publicRepos remembers which repositories named in a billing report are
// public, per account, since a repository rarely changes visibility.
var publicMu sync.Mutex
var publicRepos = map[string]bool{}

// now is replaced by tests.
var now = time.Now

// githubGet calls GitHub's REST API with the credential's token.
func githubGet(callback, token, path string) (int, []byte, error) {
	resp, err := host().Do(context.Background(), callback, framework.HTTPRequest{Method: http.MethodGet, URL: githubAPI + path,
		Headers: http.Header{"Authorization": {"Bearer " + token}, "Accept": {"application/vnd.github+json"},
			"X-Github-Api-Version": {"2022-11-28"}, "User-Agent": {pluginID}}})
	if err != nil {
		return 0, nil, &statusError{status: http.StatusBadGateway, message: "GitHub could not be reached"}
	}
	return resp.StatusCode, resp.Body, nil
}

func githubMessage(body []byte) string {
	var doc struct{ Message string }
	if json.Unmarshal(body, &doc) == nil && doc.Message != "" {
		return ": " + doc.Message
	}
	return ""
}

// quota reports this month's Actions minutes against the plan's included
// minutes, the way GitHub bills them.
func quota(raw []byte) (any, error) {
	var r struct {
		pluginapi.QuotaFetchRequest
		Callback string `json:"host_callback_id"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return nil, fmt.Errorf("Invalid quota request")
	}
	s, ok := readStorage(r.StorageJSON)
	if !ok || s.Token == "" || s.Login == "" {
		return nil, &statusError{status: http.StatusUnauthorized, message: "Invalid GitHub Actions credential"}
	}
	moment := now().UTC()
	status, body, err := githubGet(r.Callback, s.Token, fmt.Sprintf("/users/%s/settings/billing/usage?year=%d&month=%d",
		url.PathEscape(s.Login), moment.Year(), int(moment.Month())))
	if err != nil {
		return nil, err
	}
	switch {
	case status == http.StatusUnauthorized:
		return nil, &statusError{status: http.StatusUnauthorized, message: "GitHub refused the token (wrong, expired or revoked)"}
	case status == http.StatusForbidden || status == http.StatusNotFound:
		return nil, &statusError{status: http.StatusForbidden,
			message: "The token cannot read the account's billing; give it the Plan (read) permission" + githubMessage(body)}
	case status != http.StatusOK:
		return nil, &statusError{status: http.StatusBadGateway, message: fmt.Sprintf("GitHub answered %d to the billing read", status)}
	}
	var report struct {
		UsageItems []struct {
			Product        string  `json:"product"`
			SKU            string  `json:"sku"`
			UnitType       string  `json:"unitType"`
			Quantity       float64 `json:"quantity"`
			NetAmount      float64 `json:"netAmount"`
			RepositoryName string  `json:"repositoryName"`
		} `json:"usageItems"`
	}
	if json.Unmarshal(body, &report) != nil {
		return nil, &statusError{status: http.StatusBadGateway, message: "GitHub returned an unreadable billing report"}
	}
	var minutes, billed float64
	for _, item := range report.UsageItems {
		if item.Product != "actions" || !strings.EqualFold(item.UnitType, "minutes") {
			continue
		}
		public, err := isPublic(r.Callback, s, item.RepositoryName)
		if err != nil {
			return nil, err
		}
		if public {
			continue
		}
		factor := 1.0
		for _, m := range minuteMultipliers {
			if strings.Contains(strings.ToLower(item.SKU), m.word) {
				factor = m.factor
				break
			}
		}
		minutes += item.Quantity * factor
		billed += item.NetAmount
	}
	plan := "free"
	if status, body, err := githubGet(r.Callback, s.Token, "/user"); err == nil && status == http.StatusOK {
		var user struct {
			Plan struct{ Name string } `json:"plan"`
		}
		if json.Unmarshal(body, &user) == nil && user.Plan.Name != "" {
			plan = strings.ToLower(user.Plan.Name)
		}
	}
	included, known := includedMinutes[plan]
	if !known {
		included = includedMinutes["free"]
	}
	remaining := math.Max(0, math.Min(1, 1-minutes/included))
	// Anything billed beyond the included minutes means they are used up.
	if billed > 0 {
		remaining = 0
	}
	reset := time.Date(moment.Year(), moment.Month()+1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	summary := []pluginapi.QuotaMetric{
		{Key: "usage", Label: "Minutes used", Value: math.Round(minutes*10) / 10, Unit: "min"},
		{Key: "limit", Label: "Included minutes", Value: included, Unit: "min"},
	}
	if billed > 0 {
		summary = append(summary, pluginapi.QuotaMetric{Key: "billed", Label: "Billed", Value: math.Round(billed*100) / 100,
			Format: "currency", Currency: "USD"})
	}
	return pluginapi.QuotaFetchResponse{
		Subscription: &pluginapi.QuotaSubscription{Plan: "GitHub " + titleCase(plan)},
		Summary:      summary,
		Groups: []pluginapi.QuotaGroup{{DisplayName: "Actions minutes", Buckets: []pluginapi.QuotaBucket{{Window: "monthly",
			RemainingFraction: remaining, ResetTime: reset,
			Description: "Included Actions minutes for private repositories (Windows counts twice, macOS ten times)"}}}},
	}, nil
}

// isPublic tells whether a repository in the billing report is public; its
// minutes are free. A private repository outside the token's reach answers
// 404, so it counts as private.
func isPublic(callback string, s storage, name string) (bool, error) {
	if name == "" {
		return false, nil
	}
	key := strings.ToLower(s.Login + "/" + name)
	publicMu.Lock()
	public, ok := publicRepos[key]
	publicMu.Unlock()
	if ok {
		return public, nil
	}
	status, body, err := githubGet(callback, s.Token, "/repos/"+url.PathEscape(s.Login)+"/"+url.PathEscape(name))
	if err != nil {
		return false, err
	}
	if status != http.StatusOK && status != http.StatusNotFound {
		return false, &statusError{status: http.StatusBadGateway, message: fmt.Sprintf("GitHub answered %d for repository %s", status, name)}
	}
	if status == http.StatusOK {
		var repo struct {
			Private *bool `json:"private"`
		}
		public = json.Unmarshal(body, &repo) == nil && repo.Private != nil && !*repo.Private
	}
	publicMu.Lock()
	publicRepos[key] = public
	publicMu.Unlock()
	return public, nil
}

func titleCase(word string) string {
	if word == "" {
		return word
	}
	return strings.ToUpper(word[:1]) + word[1:]
}
