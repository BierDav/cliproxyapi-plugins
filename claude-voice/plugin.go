// Package main is the Claude Voice provider plugin: speech to text with the
// dictation Claude Code uses (Anthropic's voice_stream WebSocket), on any
// Claude subscription account the host already holds. Clients send audio to
// Chat Completions as the model claude-voice and get the transcript as the
// answer; the plugin picks an account per request from the host's Claude
// credentials and never refreshes or stores one itself.
package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/abi"
	"github.com/BierDav/cliproxyapi-plugins/framework/speech"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const providerKey = "claude-voice"
const pluginVersion = "0.1.0"

// modelID is the model clients name to transcribe.
const modelID = "claude-voice"

// hostCall reaches the host; tests replace it.
var hostCall framework.Caller = abi.Call

func host() framework.Host { return framework.Host{Call: hostCall} }

var plugin = newPlugin()

func init() { abi.Serve(plugin) }

func main() {}

const logoSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect width="64" height="64" rx="14" fill="#d97757"/><rect x="25" y="12" width="14" height="26" rx="7" fill="#fff"/><path d="M18 30a14 14 0 0 0 28 0" fill="none" stroke="#fff" stroke-width="4" stroke-linecap="round"/><path d="M32 44v8" stroke="#fff" stroke-width="4" stroke-linecap="round"/></svg>`

// pluginConfig mirrors plugins.configs.cliproxyapi-claude-voice.
type pluginConfig struct {
	// Language is the language tag used when a request names none.
	Language string
	// Provider is the host credential provider whose accounts transcribe.
	Provider string
}

var configMu sync.Mutex
var config = defaultConfig()

func defaultConfig() pluginConfig { return pluginConfig{Language: "en", Provider: "claude"} }

func currentConfig() pluginConfig {
	configMu.Lock()
	defer configMu.Unlock()
	return config
}

func parseConfig(configYAML []byte) (pluginConfig, error) {
	var doc struct {
		Language string `yaml:"default_language"`
		Provider string `yaml:"credential_provider"`
	}
	if yaml.Unmarshal(configYAML, &doc) != nil {
		return pluginConfig{}, fmt.Errorf("Invalid Claude Voice configuration")
	}
	cfg := defaultConfig()
	if lang := strings.TrimSpace(doc.Language); lang != "" {
		if !speech.ValidLanguage(lang) {
			return pluginConfig{}, fmt.Errorf("Invalid Claude Voice default_language %q", lang)
		}
		cfg.Language = lang
	}
	if p := strings.ToLower(strings.TrimSpace(doc.Provider)); p != "" {
		cfg.Provider = p
	}
	return cfg, nil
}

func configure(configYAML []byte) error {
	cfg, err := parseConfig(configYAML)
	if err != nil {
		return err
	}
	configMu.Lock()
	config = cfg
	configMu.Unlock()
	return nil
}

// statusError carries an HTTP status to the host without exposing upstream
// bodies or credentials.
type statusError struct {
	status  int
	message string
}

func (e *statusError) Error() string { return e.message }

// StatusCode gives the error's HTTP status to the framework.
func (e *statusError) StatusCode() int { return e.status }

func newStatusError(status int, format string, args ...any) error {
	return &statusError{status: status, message: fmt.Sprintf(format, args...)}
}

func encode(v any) []byte { b, _ := json.Marshal(v); return b }

func modelInfo() pluginapi.ModelInfo {
	return pluginapi.ModelInfo{
		ID: modelID, Object: "model", OwnedBy: "anthropic", Type: "claude", DisplayName: "Claude Voice (speech to text)",
		Description:               "Transcribes input_audio with Claude's dictation on a Claude subscription account",
		SupportedInputModalities:  []string{"audio"},
		SupportedOutputModalities: []string{"text"},
		SupportedParameters:       []string{"language", "keyterms"},
	}
}

// modelRoute is the host's model route decision (pluginapi.ModelRouteResponse).
type modelRoute struct {
	Handled    bool
	TargetKind string
	Target     string `json:",omitempty"`
	Reason     string `json:",omitempty"`
}

// routeModel claims claude-voice (also as claude-voice/claude-voice) for this
// plugin's own executor and leaves every other model to the host.
func routeModel(requested string) modelRoute {
	m := strings.ToLower(strings.TrimSpace(requested))
	if m == modelID || m == providerKey+"/"+modelID {
		return modelRoute{Handled: true, TargetKind: "self", Reason: "Claude Voice transcribes on the host's Claude accounts"}
	}
	return modelRoute{}
}

func newPlugin() *framework.Plugin {
	p := &framework.Plugin{
		Identifier: providerKey,
		Metadata: pluginapi.Metadata{Name: "Claude Voice", Version: pluginVersion, Author: "Prox",
			GitHubRepository: "https://github.com/BierDav/cliproxyapi-plugins/tree/main/claude-voice",
			Logo:             "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(logoSVG)),
			ConfigFields: []pluginapi.ConfigField{
				{Name: "default_language", Type: pluginapi.ConfigFieldTypeString, Default: "en", Description: "Language tag (for example en or de) for requests that name none. German also transcribes English and mixed speech well."},
				{Name: "credential_provider", Type: pluginapi.ConfigFieldTypeString, Default: "claude", Description: "Host credential provider whose OAuth accounts transcribe."},
			}},
		// The model router sends claude-voice to this executor without a
		// credential of its own: the executor picks a Claude account itself.
		Capabilities: framework.Capabilities{ModelProvider: true, ModelRouter: true, Executor: true,
			ExecutorModelScope:    pluginapi.ExecutorModelScopeStatic,
			ExecutorInputFormats:  []string{"openai"},
			ExecutorOutputFormats: []string{"openai"}},
		Configure:               configure,
		ErrorCode:               "claude_voice_error",
		InternalErrorsRetryable: true,
	}
	p.Handle(pluginabi.MethodModelStatic, func([]byte) (any, error) {
		return pluginapi.ModelResponse{Provider: providerKey, Models: []pluginapi.ModelInfo{modelInfo()}}, nil
	})
	p.Handle(pluginabi.MethodModelForAuth, func([]byte) (any, error) {
		return pluginapi.ModelResponse{Provider: providerKey, Models: []pluginapi.ModelInfo{}}, nil
	})
	p.Handle(pluginabi.MethodModelRoute, func(raw []byte) (any, error) {
		var req struct{ RequestedModel string }
		if json.Unmarshal(raw, &req) != nil {
			return nil, fmt.Errorf("Invalid model route request")
		}
		return routeModel(req.RequestedModel), nil
	})
	p.Handle(pluginabi.MethodExecutorExecute, func(raw []byte) (any, error) {
		return execute(pluginabi.MethodExecutorExecute, raw)
	})
	p.Handle(pluginabi.MethodExecutorExecuteStream, func(raw []byte) (any, error) {
		return execute(pluginabi.MethodExecutorExecuteStream, raw)
	})
	p.Handle(pluginabi.MethodExecutorCountTokens, func([]byte) (any, error) {
		return nil, newStatusError(501, "Claude Voice does not count tokens")
	})
	return p
}
