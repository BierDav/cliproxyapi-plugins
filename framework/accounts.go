package framework

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

// AuthFile is one credential the host lists (host.auth.list).
type AuthFile struct {
	ID          string `json:"id"`
	AuthIndex   string `json:"auth_index"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Provider    string `json:"provider"`
	Label       string `json:"label"`
	Status      string `json:"status"`
	Disabled    bool   `json:"disabled"`
	Unavailable bool   `json:"unavailable"`
}

// ListAuth lists every credential the host knows.
func (h Host) ListAuth() ([]AuthFile, error) {
	raw, err := h.Call(pluginabi.MethodHostAuthList, map[string]any{})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Files []AuthFile `json:"files"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode host auth list: %w", errors.Join(ErrHostResponse, err))
	}
	return resp.Files, nil
}

// GetAuth returns the stored JSON of one credential (host.auth.get).
func (h Host) GetAuth(authIndex string) (json.RawMessage, error) {
	raw, err := h.Call(pluginabi.MethodHostAuthGet, map[string]string{"auth_index": authIndex})
	if err != nil {
		return nil, err
	}
	var resp struct {
		JSON json.RawMessage `json:"json"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode host auth get: %w", errors.Join(ErrHostResponse, err))
	}
	return resp.JSON, nil
}

// Account is one credential of a plugin's own provider type, decoded.
type Account[T any] struct {
	AuthIndex string
	// Name is the credential file name, for example "moodle-alice.json".
	Name  string
	Label string
	Data  T
}

// Accounts returns the enabled credentials whose type is provider, with
// their stored JSON decoded into T. Plugins that keep accounts as host
// credentials (saved with SaveAuth, linked from the dashboard) read them here
// on every tool call, so a newly linked or removed account takes effect
// without a reload. A credential that cannot be read or decoded is skipped
// and reported in skipped.
func Accounts[T any](h Host, provider string) (accounts []Account[T], skipped []error, err error) {
	files, err := h.ListAuth()
	if err != nil {
		return nil, nil, err
	}
	for _, file := range files {
		if file.Disabled || !strings.EqualFold(firstNonEmpty(file.Type, file.Provider), provider) {
			continue
		}
		raw, errGet := h.GetAuth(file.AuthIndex)
		if errGet != nil {
			skipped = append(skipped, fmt.Errorf("%s: %w", file.Name, errGet))
			continue
		}
		var data T
		if errDecode := json.Unmarshal(raw, &data); errDecode != nil {
			skipped = append(skipped, fmt.Errorf("%s: %w", file.Name, errDecode))
			continue
		}
		accounts = append(accounts, Account[T]{AuthIndex: file.AuthIndex, Name: file.Name, Label: file.Label, Data: data})
	}
	return accounts, skipped, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
