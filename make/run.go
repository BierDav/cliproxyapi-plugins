package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Starting a run without waiting for it.
//
// scenario_run waits for the run to finish. Make's MCP edge answers 504 after
// about 28 seconds, before Make's own 30-second tool timeout would return the
// execution ID, so a long run (a large conversation at high reasoning) fails
// on every retry and cannot be polled. The plugin therefore starts runs so
// that Make answers with the execution ID at once, and runOnce polls it:
//
//  1. scenario_run with responsive:false, when its input schema has that
//     argument;
//  2. otherwise Make's REST API (POST /api/v2/scenarios/{id}/run with
//     responsive:false), unless it has refused the sign-in's token before;
//  3. otherwise scenario_run as before, which works for runs under ~28 s.

// runToolArgs is what the plugin knows about scenario_run's arguments.
var runToolArgs struct {
	sync.Mutex
	known      bool
	responsive bool
	// retryAt delays the next tools/list after a failed one.
	retryAt time.Time
	// restRefused is set once Make's REST API refuses the token (401/403).
	restRefused bool
}

func resetRunStart() {
	runToolArgs.Lock()
	runToolArgs.known, runToolArgs.responsive, runToolArgs.restRefused = false, false, false
	runToolArgs.retryAt = time.Time{}
	runToolArgs.Unlock()
}

// startRun starts the credential's scenario and returns Make's first answer:
// an execution ID to poll, or the finished run.
func startRun(callback string, s storage, inputs map[string]any) (json.RawMessage, error) {
	args := map[string]any{"scenarioId": s.ScenarioID, "inputs": inputs}
	if runToolTakesResponsive(callback, s.AccessToken) {
		args["responsive"] = false
		return callTool(callback, s.AccessToken, "scenario_run", args)
	}
	if raw, ok, err := restRun(callback, s, inputs); ok || err != nil {
		return raw, err
	}
	return callTool(callback, s.AccessToken, "scenario_run", args)
}

// runToolTakesResponsive reports whether scenario_run has a "responsive"
// argument. It reads the tool list once per process and logs the arguments,
// since Make does not publish the tool's schema.
func runToolTakesResponsive(callback, token string) bool {
	runToolArgs.Lock()
	if runToolArgs.known || time.Now().Before(runToolArgs.retryAt) {
		defer runToolArgs.Unlock()
		return runToolArgs.responsive
	}
	runToolArgs.Unlock()

	tools, err := listTools(callback, token)
	runToolArgs.Lock()
	defer runToolArgs.Unlock()
	if err != nil {
		runToolArgs.retryAt = time.Now().Add(time.Minute)
		return false
	}
	var arguments []string
	for _, tool := range tools {
		if tool.Name == "scenario_run" {
			arguments = tool.Properties
		}
	}
	first := !runToolArgs.known
	runToolArgs.known = true
	runToolArgs.responsive = slices.Contains(arguments, "responsive")
	if first {
		start := "REST API with responsive:false, else scenario_run"
		if runToolArgs.responsive {
			start = "scenario_run with responsive:false"
		}
		host().Log(callback, "info", fmt.Sprintf("Make scenario_run arguments: %s; runs start through %s",
			strings.Join(arguments, ","), start), nil)
	}
	return runToolArgs.responsive
}

// restRun starts the run through Make's REST API, which with responsive:false
// answers with the execution ID at once. ok is false when the run should be
// started over MCP instead: the zone is unknown, or Make refused the request
// with a 4xx, so nothing ran. A 5xx or transport failure is returned as an
// error, because a retry over MCP could run the scenario twice.
func restRun(callback string, s storage, inputs map[string]any) (json.RawMessage, bool, error) {
	runToolArgs.Lock()
	refused := runToolArgs.restRefused
	runToolArgs.Unlock()
	if refused || !zoneHost(s.Zone) || s.ScenarioID == 0 {
		return nil, false, nil
	}
	address := fmt.Sprintf("https://%s/api/v2/scenarios/%d/run", s.Zone, s.ScenarioID)
	headers := http.Header{
		"Authorization": {"Bearer " + s.AccessToken},
		"Content-Type":  {"application/json"},
		"Accept":        {"application/json"},
	}
	response, err := httpCall(callback, "POST", address, headers, encode(map[string]any{"data": inputs, "responsive": false}))
	if err != nil {
		return nil, false, err
	}
	var reply struct {
		ExecutionID string `json:"executionId"`
		Message     string `json:"message"`
		Detail      string `json:"detail"`
	}
	_ = json.Unmarshal(response.Body, &reply)
	status := response.StatusCode
	switch {
	case status >= 200 && status < 300:
		if reply.ExecutionID == "" {
			return nil, false, newStatusError(502, "Make did not return an execution ID")
		}
		return encode(map[string]string{"executionId": reply.ExecutionID}), true, nil
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		runToolArgs.Lock()
		first := !runToolArgs.restRefused
		runToolArgs.restRefused = true
		runToolArgs.Unlock()
		if first {
			host().Log(callback, "info", fmt.Sprintf("Make's REST API refused the token (HTTP %d %s); runs start through scenario_run and fail after ~28 s",
				status, truncate(strings.TrimSpace(reply.Message+" "+reply.Detail), 160)), nil)
		}
		return nil, false, nil
	case status < 500:
		host().Log(callback, "warn", fmt.Sprintf("Make REST run start failed (HTTP %d %s); starting through scenario_run",
			status, truncate(strings.TrimSpace(reply.Message+" "+reply.Detail), 160)), nil)
		return nil, false, nil
	}
	return nil, false, newStatusError(502, "Make run start failed: HTTP %d", status)
}
