package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// account is one host credential that can transcribe.
type account struct {
	index string
	label string
	token string
}

// next rotates the starting account so requests spread over all of them.
var next atomic.Uint64

// candidates lists the host's usable OAuth accounts of the configured
// provider, rotated by one per request. Disabled, unavailable (cooling down)
// and expired ones are left out; the host refreshes tokens, the plugin only
// reads them.
func candidates() ([]pluginapi.HostAuthFileEntry, error) {
	raw, err := hostCall(pluginabi.MethodHostAuthList, map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("list host credentials: %w", err)
	}
	var list struct {
		Files []pluginapi.HostAuthFileEntry `json:"files"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("decode host credentials: %w", err)
	}
	provider := currentConfig().Provider
	var usable []pluginapi.HostAuthFileEntry
	for _, f := range list.Files {
		p := strings.ToLower(strings.TrimSpace(f.Provider))
		if p == "" {
			p = strings.ToLower(strings.TrimSpace(f.Type))
		}
		if p != provider || f.Disabled || f.Unavailable || f.AuthIndex == "" {
			continue
		}
		usable = append(usable, f)
	}
	if len(usable) > 1 {
		start := int(next.Add(1) % uint64(len(usable)))
		usable = append(usable[start:], usable[:start]...)
	}
	return usable, nil
}

// load reads an account's current access token from the host.
func load(entry pluginapi.HostAuthFileEntry, now time.Time) (account, error) {
	raw, err := hostCall(pluginabi.MethodHostAuthGet, map[string]any{"auth_index": entry.AuthIndex})
	if err != nil {
		return account{}, err
	}
	var got struct {
		JSON json.RawMessage `json:"json"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		return account{}, err
	}
	var cred struct {
		AccessToken string `json:"access_token"`
		Expired     string `json:"expired"`
		Disabled    bool   `json:"disabled"`
		Email       string `json:"email"`
		Prefix      string `json:"prefix"`
	}
	if err := json.Unmarshal(got.JSON, &cred); err != nil {
		return account{}, err
	}
	if cred.Disabled || cred.AccessToken == "" {
		return account{}, errors.New("no access token")
	}
	if cred.Expired != "" {
		if t, err := time.Parse(time.RFC3339, cred.Expired); err == nil && !t.After(now.Add(time.Minute)) {
			return account{}, errors.New("access token expired")
		}
	}
	label := cred.Prefix
	if label == "" {
		label = entry.Label
	}
	if label == "" {
		label = entry.Name
	}
	return account{index: entry.AuthIndex, label: label, token: cred.AccessToken}, nil
}

// transcribeWithAnyAccount tries the accounts in turn until one transcribes.
// An account the server refuses (signed out, rate limited) gives way to the
// next; a failure of the audio itself does not.
func transcribeWithAnyAccount(ctx context.Context, callback string, j job) (string, account, error) {
	var text string
	acc, err := withAnyAccount(ctx, callback, func(a account) error {
		var err error
		text, err = transcribe(ctx, a.token, j)
		return err
	})
	return text, acc, err
}

// withAnyAccount runs try with each usable account in turn until one isn't
// refused, and returns the account that was used.
func withAnyAccount(ctx context.Context, callback string, try func(account) error) (account, error) {
	entries, err := candidates()
	if err != nil {
		return account{}, err
	}
	var last error = errNoAccount
	for _, entry := range entries {
		acc, err := load(entry, time.Now())
		if err != nil {
			last = err
			continue
		}
		err = try(acc)
		if err == nil {
			return acc, nil
		}
		last = err
		var refused *refusedError
		if !errors.As(err, &refused) {
			break
		}
		host().Log(callback, "warn", "Claude Voice account refused, trying the next", map[string]any{"auth_index": acc.index, "status": refused.status})
		if ctx.Err() != nil {
			break
		}
	}
	var status *statusError
	var refused *refusedError
	switch {
	case errors.As(last, &status):
		return account{}, status
	case errors.As(last, &refused):
		return account{}, newStatusError(503, "No Claude account accepted the dictation (last: HTTP %d)", refused.status)
	case errors.Is(last, errNoAccount):
		return account{}, newStatusError(503, "No usable %s account for Claude Voice", currentConfig().Provider)
	default:
		return account{}, newStatusError(502, "Claude Voice failed: %v", last)
	}
}
