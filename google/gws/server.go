// Package gws is the Google MCP server of the google plugin: Gmail, Calendar,
// Tasks and Contacts tools ported from workspace-mcp 2.6.0 (taylorwilsdon/
// google_workspace_mcp, MIT) with the same tool names, input schemas and text
// results. It calls the Google REST APIs directly with the linked account's
// OAuth credentials.
package gws

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	_ "time/tzdata" // Calendar resolves IANA zones; the host image may lack zoneinfo.

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed tools.json
var toolsJSON []byte

// Credentials is the linked Google account a tool call acts as.
type Credentials struct {
	Email        string
	RefreshToken string
	ClientID     string
	ClientSecret string
}

// ErrNotLinked is returned by Options.Credentials when no account is linked.
var ErrNotLinked = errors.New("no Google account is linked; link one from the CLIProxyAPI dashboard (add an mcp-google credential)")

// Options configure the server.
type Options struct {
	// Credentials returns the linked account; it runs on every tool call.
	Credentials func(ctx context.Context) (Credentials, error)
	// HTTPClient calls Google; nil uses a client without timeouts.
	HTTPClient *http.Client
	// FetchClient downloads attachments given by URL; nil refuses private
	// and loopback addresses.
	FetchClient *http.Client
	Endpoints   Endpoints
	// AttachmentDir receives downloaded attachments; local attachment paths
	// must lie inside it.
	AttachmentDir string
	Version       string
}

type output struct {
	text       string
	structured any
}

func textOut(s string) (output, error) { return output{text: s}, nil }

type handler func(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error)

// toolCall is one tool invocation with its account.
type toolCall struct {
	name  string
	email string
	c     *client
	srv   *server
}

type server struct {
	opts   Options
	tokens *tokenCache
	// warmed records accounts whose People search cache was warmed.
	warmed sync.Map
}

type toolDef struct {
	Name        string               `json:"name"`
	Title       string               `json:"title"`
	Description string               `json:"description"`
	Annotations *mcp.ToolAnnotations `json:"annotations"`
	InputSchema json.RawMessage      `json:"inputSchema"`
}

func handlers() map[string]handler {
	return map[string]handler{
		"list_calendars":       listCalendars,
		"get_events":           getEvents,
		"manage_event":         manageEvent,
		"manage_out_of_office": manageOutOfOffice,
		"manage_focus_time":    manageFocusTime,
		"query_freebusy":       queryFreebusy,
		"manage_calendar":      manageCalendar,

		"list_task_lists":  tasksTool(listTaskLists),
		"get_task_list":    tasksTool(getTaskList),
		"manage_task_list": tasksTool(manageTaskList),
		"list_tasks":       tasksTool(listTasks),
		"get_task":         tasksTool(getTask),
		"manage_task":      tasksTool(manageTask),

		"list_contacts":         listContacts,
		"get_contact":           getContact,
		"search_contacts":       searchContacts,
		"manage_contact":        manageContact,
		"list_contact_groups":   listContactGroups,
		"get_contact_group":     getContactGroup,
		"manage_contacts_batch": manageContactsBatch,
		"manage_contact_group":  manageContactGroup,

		"search_gmail_messages":             searchGmailMessages,
		"get_gmail_message_content":         getGmailMessageContent,
		"get_gmail_messages_content_batch":  getGmailMessagesContentBatch,
		"get_gmail_attachment_content":      getGmailAttachmentContent,
		"send_gmail_message":                sendGmailMessage,
		"draft_gmail_message":               draftGmailMessage,
		"get_gmail_thread_content":          getGmailThreadContent,
		"get_gmail_threads_content_batch":   getGmailThreadsContentBatch,
		"list_gmail_labels":                 listGmailLabels,
		"manage_gmail_label":                manageGmailLabel,
		"list_gmail_filters":                listGmailFilters,
		"manage_gmail_filter":               manageGmailFilter,
		"modify_gmail_message_labels":       modifyGmailMessageLabels,
		"batch_modify_gmail_message_labels": batchModifyGmailMessageLabels,
	}
}

// NewServer builds the MCP server.
func NewServer(opts Options) (*mcp.Server, error) {
	if opts.Credentials == nil {
		return nil, errors.New("gws: Credentials is required")
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{}
	}
	if opts.FetchClient == nil {
		opts.FetchClient = safeFetchClient()
	}
	if opts.Endpoints == (Endpoints{}) {
		opts.Endpoints = DefaultEndpoints()
	}
	if opts.AttachmentDir == "" {
		opts.AttachmentDir = filepath.Join(os.TempDir(), "cliproxyapi-google")
	}
	var defs []toolDef
	if err := json.Unmarshal(toolsJSON, &defs); err != nil {
		return nil, fmt.Errorf("gws: tool definitions: %w", err)
	}
	s := &server{opts: opts, tokens: newTokenCache()}
	srv := mcp.NewServer(&mcp.Implementation{Name: "google", Title: "Google", Version: opts.Version}, nil)
	all := handlers()
	for _, def := range defs {
		h, ok := all[def.Name]
		if !ok {
			return nil, fmt.Errorf("gws: no handler for %s", def.Name)
		}
		tool := &mcp.Tool{Name: def.Name, Title: def.Title, Description: def.Description, Annotations: def.Annotations, InputSchema: def.InputSchema}
		srv.AddTool(tool, s.wrap(def.Name, h))
	}
	return srv, nil
}

func (s *server) wrap(name string, h handler) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		raw := req.Params.Arguments
		if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
			raw = json.RawMessage("{}")
		}
		creds, err := s.opts.Credentials(ctx)
		if err != nil {
			return errorResult(name, "", err), nil
		}
		call := &toolCall{name: name, email: creds.Email, srv: s,
			c: &client{hc: s.opts.HTTPClient, ep: s.opts.Endpoints, creds: creds, tokens: s.tokens}}
		out, err := h(ctx, call, raw)
		if err != nil {
			return errorResult(name, creds.Email, err), nil
		}
		res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out.text}}}
		if out.structured != nil {
			res.StructuredContent = out.structured
		}
		return res, nil
	}
}

// userError is invalid input; its text is returned as is.
type userError struct{ msg string }

func (e *userError) Error() string { return e.msg }

func userErrorf(format string, args ...any) error {
	if len(args) == 0 {
		return &userError{msg: format}
	}
	return &userError{msg: fmt.Sprintf(format, args...)}
}

func isUserError(err error) bool {
	var u *userError
	return errors.As(err, &u)
}

// errorResult renders err as a tool error the way workspace-mcp's
// handle_http_errors does.
func errorResult(tool, email string, err error) *mcp.CallToolResult {
	msg := err.Error()
	var api *apiError
	var refresh *RefreshError
	switch {
	case isUserError(err), errors.Is(err, ErrNotLinked), errors.As(err, &refresh):
	case !errors.As(err, &api):
		// workspace-mcp's handle_http_errors wraps unexpected exceptions.
		msg = fmt.Sprintf("An unexpected error occurred in %s: %s", tool, msg)
	}
	if api != nil {
		msg = fmt.Sprintf("API error in %s: %s", tool, api.Error())
		switch {
		case api.Status == http.StatusForbidden && api.hasReason("accessNotConfigured"):
			msg += ". The required API is not enabled for the OAuth client's Google Cloud project. Please check the Google Cloud Console to enable it."
		case api.Status == http.StatusUnauthorized || api.Status == http.StatusForbidden:
			msg += fmt.Sprintf(". You might need to re-authenticate for user '%s'. LLM: Ask the user to link the Google account again from the CLIProxyAPI dashboard.", email)
		}
	}
	var uncertain *uncertainError
	if errors.As(err, &uncertain) {
		msg += ". Google may have created it all the same: look before you try again."
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}

// decode reads tool arguments into v, a pointer to a struct that holds the
// defaults. Like workspace-mcp's pydantic validation, it accepts arrays and
// objects sent as JSON-encoded strings, and numbers and booleans sent as
// strings.
func decode(raw json.RawMessage, v any) error {
	if err := json.Unmarshal(coerceArgs(raw, v), v); err != nil {
		return userErrorf("Invalid arguments: %v", err)
	}
	return nil
}

func coerceArgs(raw json.RawMessage, v any) json.RawMessage {
	t := reflect.TypeOf(v)
	if t.Kind() != reflect.Pointer || t.Elem().Kind() != reflect.Struct {
		return raw
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(raw, &args) != nil {
		return raw
	}
	kinds := map[string]reflect.Kind{}
	var collect func(st reflect.Type)
	collect = func(st reflect.Type) {
		for i := 0; i < st.NumField(); i++ {
			f := st.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct {
				collect(f.Type)
				continue
			}
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			kinds[name] = ft.Kind()
		}
	}
	collect(t.Elem())
	changed := false
	for name, value := range args {
		kind, ok := kinds[name]
		if !ok || kind == reflect.String {
			continue
		}
		var s string
		if json.Unmarshal(value, &s) != nil {
			continue
		}
		s = strings.TrimSpace(s)
		var fixed string
		switch kind {
		case reflect.Slice, reflect.Map, reflect.Struct, reflect.Interface:
			if s != "" && (s[0] == '[' || s[0] == '{') && json.Valid([]byte(s)) {
				fixed = s
			}
		case reflect.Bool:
			switch strings.ToLower(s) {
			case "true", "1", "yes", "on", "t", "y":
				fixed = "true"
			case "false", "0", "no", "off", "f", "n":
				fixed = "false"
			}
		case reflect.Int, reflect.Int64, reflect.Int32:
			if _, err := strconv.ParseInt(s, 10, 64); err == nil {
				fixed = s
			}
		}
		if fixed != "" {
			args[name] = json.RawMessage(fixed)
			changed = true
		}
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(args)
	if err != nil {
		return raw
	}
	return out
}

// jsonText encodes v like Python's json.dumps(v, ensure_ascii=False).
func jsonText(v any, indent bool) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	_ = enc.Encode(v)
	return strings.TrimRight(buf.String(), "\n")
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

func joinNonEmpty(sep string, parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}
