package framework

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

func TestAccountsFiltersAndDecodes(t *testing.T) {
	stored := map[string]string{
		"1": `{"type":"moodle","url":"https://a.example","token":"t1"}`,
		"3": `not json`,
	}
	host := Host{Call: func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostAuthList:
			return json.RawMessage(`{"files":[
				{"auth_index":"1","name":"moodle-a.json","type":"moodle","label":"a"},
				{"auth_index":"2","name":"moodle-off.json","type":"moodle","disabled":true},
				{"auth_index":"3","name":"moodle-bad.json","provider":"moodle"},
				{"auth_index":"4","name":"codex.json","type":"codex"}]}`), nil
		case pluginabi.MethodHostAuthGet:
			index := payload.(map[string]string)["auth_index"]
			raw, ok := stored[index]
			if !ok {
				return nil, errors.New("not found")
			}
			body, _ := json.Marshal(map[string]json.RawMessage{"json": json.RawMessage(raw)})
			if raw == "not json" {
				body = []byte(`{"json":"not json"}`)
			}
			return body, nil
		}
		return nil, errors.New("unexpected " + method)
	}}
	type moodle struct {
		URL   string `json:"url"`
		Token string `json:"token"`
	}
	accounts, skipped, err := Accounts[moodle](host, "moodle")
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || accounts[0].Name != "moodle-a.json" || accounts[0].Data.Token != "t1" || accounts[0].Label != "a" {
		t.Fatalf("accounts = %+v", accounts)
	}
	if len(skipped) != 1 {
		t.Fatalf("skipped = %v, want the undecodable one", skipped)
	}
}
