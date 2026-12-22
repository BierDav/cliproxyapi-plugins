package main

/*
// The Rust archive itself comes through $CGO_LDFLAGS (see the Makefile): the
// go command refuses archives named in #cgo LDFLAGS that carry LLVM bitcode,
// and Rust's prebuilt standard library always does.
#cgo darwin LDFLAGS: -framework CoreFoundation -framework Security -liconv -lm
#cgo linux LDFLAGS: -lgcc_s -lutil -lrt -lpthread -lm -ldl -lc
#include <stdlib.h>

// The C API of rust/ (src/ffi.rs).
char* cpmx_call(const char* request);
void cpmx_free(char* answer);
void cpmx_shutdown(void);
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"unsafe"
)

// engineAccount is a linked account as the Rust library takes it.
type engineAccount struct {
	UserID      string `json:"user_id"`
	DeviceID    string `json:"device_id"`
	AccessToken string `json:"access_token"`
	// HomeserverURL is what matrix-sdk talks to: the account's sync relay.
	HomeserverURL string `json:"homeserver_url"`
}

// engineSettings is the configuration the Rust library takes.
type engineSettings struct {
	StateDir              string `json:"state_dir"`
	StorePepper           string `json:"store_pepper"`
	SetupURL              string `json:"setup_url"`
	RateLimitReadsPerMin  uint32 `json:"rate_limit_reads_per_min"`
	RateLimitWritesPerMin uint32 `json:"rate_limit_writes_per_min"`
	DownloadMaxBytes      uint64 `json:"download_max_bytes"`
	UploadMaxBytes        uint64 `json:"upload_max_bytes"`
	TTSBaseURL            string `json:"tts_base_url"`
	TTSBearerToken        string `json:"tts_bearer_token"`
}

// engine is matrix-mcp's Matrix client and tools. rustEngine is the real
// one; tests substitute fakes.
type engine interface {
	Init(logFilter string) error
	ListTools() ([]json.RawMessage, error)
	CallTool(account engineAccount, settings engineSettings, name string, arguments json.RawMessage) (json.RawMessage, error)
	Warm(account engineAccount, settings engineSettings) error
	Recover(account engineAccount, settings engineSettings, recoveryKey string) (json.RawMessage, error)
	Stop(userID string) error
	Shutdown()
}

type rustEngine struct{}

type rustRequest struct {
	Op          string          `json:"op"`
	Account     *engineAccount  `json:"account,omitempty"`
	Settings    *engineSettings `json:"settings,omitempty"`
	Name        string          `json:"name,omitempty"`
	Arguments   json.RawMessage `json:"arguments,omitempty"`
	RecoveryKey string          `json:"recovery_key,omitempty"`
	UserID      string          `json:"user_id,omitempty"`
	LogFilter   string          `json:"log_filter,omitempty"`
}

func (rustEngine) call(req rustRequest) (json.RawMessage, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	request := C.CString(string(data))
	defer C.free(unsafe.Pointer(request))
	answer := C.cpmx_call(request)
	if answer == nil {
		return nil, errors.New("the Matrix library returned nothing")
	}
	defer C.cpmx_free(answer)
	var out struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if err := json.Unmarshal([]byte(C.GoString(answer)), &out); err != nil {
		return nil, fmt.Errorf("invalid answer from the Matrix library: %w", err)
	}
	if !out.OK {
		return nil, errors.New(out.Error)
	}
	return out.Result, nil
}

func (e rustEngine) Init(logFilter string) error {
	_, err := e.call(rustRequest{Op: "init", LogFilter: logFilter})
	return err
}

func (e rustEngine) ListTools() ([]json.RawMessage, error) {
	raw, err := e.call(rustRequest{Op: "list_tools"})
	if err != nil {
		return nil, err
	}
	var list struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("invalid tool list: %w", err)
	}
	return list.Tools, nil
}

func (e rustEngine) CallTool(account engineAccount, settings engineSettings, name string, arguments json.RawMessage) (json.RawMessage, error) {
	return e.call(rustRequest{Op: "call_tool", Account: &account, Settings: &settings, Name: name, Arguments: arguments})
}

func (e rustEngine) Warm(account engineAccount, settings engineSettings) error {
	_, err := e.call(rustRequest{Op: "warm", Account: &account, Settings: &settings})
	return err
}

func (e rustEngine) Recover(account engineAccount, settings engineSettings, recoveryKey string) (json.RawMessage, error) {
	return e.call(rustRequest{Op: "recover", Account: &account, Settings: &settings, RecoveryKey: recoveryKey})
}

func (e rustEngine) Stop(userID string) error {
	_, err := e.call(rustRequest{Op: "stop", UserID: userID})
	return err
}

func (rustEngine) Shutdown() { C.cpmx_shutdown() }
