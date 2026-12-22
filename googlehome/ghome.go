package main

// The Rust static library in ghome/: google-home-cli's MCP tools behind a C
// API of JSON strings. ghome/src/lib.rs documents the functions.
//
// The Makefile builds it and links it through CGO_LDFLAGS (with the system
// libraries it needs), not a #cgo directive: the go command refuses archives
// named in directives when they carry LLVM bitcode, which the Rust standard
// library's objects do. Build and test through the Makefile.

/*
#include <stdlib.h>

char *ghome_describe(void);
char *ghome_call(const char *params, const char *account);
char *ghome_login(const char *request);
void ghome_free(char *ptr);
*/
import "C"

import (
	"encoding/json"
	"errors"
	"unsafe"
)

// take copies an answer of the library and frees it.
func take(out *C.char) []byte {
	if out == nil {
		return nil
	}
	defer C.ghome_free(out)
	return []byte(C.GoString(out))
}

func cString(b []byte) *C.char {
	if b == nil {
		return nil
	}
	return C.CString(string(b))
}

// ghomeDescription is ghome_describe's answer.
type ghomeDescription struct {
	Server struct {
		Name    string `json:"name"`
		Title   string `json:"title"`
		Version string `json:"version"`
	} `json:"server"`
	Instructions string            `json:"instructions"`
	Tools        []json.RawMessage `json:"tools"`
}

func ghomeDescribe() (ghomeDescription, error) {
	var d ghomeDescription
	err := json.Unmarshal(take(C.ghome_describe()), &d)
	return d, err
}

// ghomeError is the error of an answer: a JSON-RPC code for a call, or a kind
// ("usage", "auth", "upstream", "other") for a login.
type ghomeError struct {
	Code    int    `json:"code"`
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

func (e *ghomeError) Error() string { return e.Message }

// ghomeCall runs one tools/call. account is the linked account's credential
// JSON, or nil when none is linked. It blocks until the tool is done.
func ghomeCall(name string, arguments json.RawMessage, account []byte) (json.RawMessage, error) {
	params, err := json.Marshal(map[string]any{"name": name, "arguments": arguments})
	if err != nil {
		return nil, err
	}
	cParams, cAccount := cString(params), cString(account)
	defer C.free(unsafe.Pointer(cParams))
	if cAccount != nil {
		defer C.free(unsafe.Pointer(cAccount))
	}
	var answer struct {
		Result json.RawMessage `json:"result"`
		Error  *ghomeError     `json:"error"`
	}
	if err := json.Unmarshal(take(C.ghome_call(cParams, cAccount)), &answer); err != nil {
		return nil, err
	}
	if answer.Error != nil {
		return nil, answer.Error
	}
	if len(answer.Result) == 0 {
		return nil, errors.New("the ghome library gave no result")
	}
	return answer.Result, nil
}

// loginRequest is ghome_login's request.
type loginRequest struct {
	Email     string `json:"email"`
	Token     string `json:"token"`
	AndroidID string `json:"android_id,omitempty"`
	// Test endpoints in place of Google's.
	AuthURL   string `json:"auth_url,omitempty"`
	FoyerBase string `json:"foyer_base,omitempty"`
}

// loginResult is ghome_login's answer.
type loginResult struct {
	Account struct {
		Email       string `json:"email"`
		MasterToken string `json:"master_token"`
		AndroidID   string `json:"android_id"`
	} `json:"account"`
	Homes []string    `json:"homes"`
	Error *ghomeError `json:"error"`
}

// ghomeLogin exchanges or checks a token with Google; see ghome/src/lib.rs.
func ghomeLogin(req loginRequest) (loginResult, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return loginResult{}, err
	}
	cReq := cString(raw)
	defer C.free(unsafe.Pointer(cReq))
	var out loginResult
	if err := json.Unmarshal(take(C.ghome_login(cReq)), &out); err != nil {
		return loginResult{}, err
	}
	if out.Error != nil {
		return loginResult{}, out.Error
	}
	return out, nil
}
