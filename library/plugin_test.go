package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
)

func TestParseConfig(t *testing.T) {
	// download_dir and the size limits of earlier versions are ignored.
	cfg, err := parseConfig([]byte("download_dir: /data/lib\nmax_download_mb: 2\nzlibrary_base_urls: ' https://a.example , https://b.example '\nzlibrary_email: me@example.com\nzlibrary_password: pw\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ZLibrary.BaseURLs) != 2 || cfg.ZLibrary.BaseURLs[1] != "https://b.example" || cfg.ZLibrary.Email != "me@example.com" {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func call(t *testing.T, method, request string) string {
	t.Helper()
	raw, failed := plugin.Call(method, []byte(request))
	if failed {
		t.Fatalf("%s failed: %s", method, raw)
	}
	return string(raw)
}

func TestRegisterServesLibraryTools(t *testing.T) {
	request, _ := json.Marshal(map[string][]byte{"config_yaml": []byte("enabled: true")})
	reg := call(t, "plugin.register", string(request))
	if !strings.Contains(reg, `"mcp_servers":[{"name":"library"`) || !strings.Contains(reg, `"GitHubRepository"`) {
		t.Fatalf("registration = %s", reg)
	}
	list := call(t, mcpserver.MethodToolsList, `{"server":"library"}`)
	var env struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(list), &env); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range env.Result.Tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "library_download,library_get,library_search,library_sources" {
		t.Fatalf("tools = %v", names)
	}
	// A call that needs no network: an invalid item ID is a tool error.
	res := call(t, mcpserver.MethodToolsCall, `{"server":"library","name":"library_get","arguments":{"id":"nope"}}`)
	if !strings.Contains(res, `"isError":true`) || !strings.Contains(res, "invalid item ID") {
		t.Fatalf("library_get = %s", res)
	}
}
