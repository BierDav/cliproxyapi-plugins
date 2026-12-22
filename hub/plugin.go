// Package main is the hub plugin: the MCP server "hub", formerly the
// gateway's in-process tools, which gives machine clients (the Prism app,
// client scripts) structured contracts over the linked accounts: mail change
// events, Google contacts and Moodle assignments (package hubmcp).
//
// It links no accounts. Each tool call reads the mcp-google, mcp-mailbox and
// mcp-moodle credentials that the google, mail and moodle plugins link.
//
// It needs a host with the "plugin-mcp" fork patch; other hosts load it but
// never expose its tools.
package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/abi"
	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/BierDav/cliproxyapi-plugins/hub/hubmcp"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const pluginVersion = "0.1.0"

const serverName = "hub"

// Credential types this plugin reads (linked by other plugins).
const (
	typeGoogle  = "mcp-google"
	typeMailbox = "mcp-mailbox"
	typeMoodle  = "mcp-moodle"
)

var server = mcpserver.New(mcpserver.Info{
	Name:        serverName,
	Title:       "Hub",
	Description: "Structured contracts over the linked accounts: new-mail events, Google contacts and Moodle assignments.",
})

var hostCall framework.Caller = abi.Call

func host() framework.Host { return framework.Host{Call: hostCall} }

var plugin = newPlugin()

func init() { abi.Serve(plugin) }

func main() {}

// googleCredential is an mcp-google credential.
type googleCredential struct {
	Email        string `json:"email"`
	RefreshToken string `json:"refresh_token"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	LinkedAt     string `json:"linked_at"`
}

// mailboxCredential is an mcp-mailbox credential. The send guards
// (read_only, drafts_only, ...) do not concern the read-only hub.
type mailboxCredential struct {
	Alias      string `json:"alias"`
	Provider   string `json:"provider"`
	Email      string `json:"email"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	SMTPHost   string `json:"smtp_host"`
	SessionURL string `json:"session_url"`
	Username   string `json:"username"`
	Password   string `json:"password"`
}

// moodleCredential is an mcp-moodle credential.
type moodleCredential struct {
	URL      string `json:"url"`
	Token    string `json:"token"`
	LinkedAt string `json:"linked_at"`
}

// loadAccounts reads the linked accounts for one tool call. Credentials that
// cannot be read or are incomplete are skipped and logged, as the gateway
// skipped invalid connector accounts.
func loadAccounts(ctx context.Context) (hubmcp.Accounts, error) {
	h := host()
	callbackID := mcpserver.CallbackID(ctx)
	warn := func(kind string, err error) {
		h.Log(callbackID, "warn", "hub: skipped a linked "+kind+" account", map[string]any{"component": "mcp-hub", "error": err.Error()})
	}
	var out hubmcp.Accounts

	google, skipped, err := framework.Accounts[googleCredential](h, typeGoogle)
	if err != nil {
		return hubmcp.Accounts{}, fmt.Errorf("list Google accounts: %w", err)
	}
	for _, e := range skipped {
		warn("Google", e)
	}
	// Most recently linked first: the contacts tools use the first.
	sort.SliceStable(google, func(i, j int) bool {
		if google[i].Data.LinkedAt != google[j].Data.LinkedAt {
			return google[i].Data.LinkedAt > google[j].Data.LinkedAt
		}
		return google[i].Name < google[j].Name
	})
	for _, a := range google {
		g := a.Data
		if strings.TrimSpace(g.RefreshToken) == "" || strings.TrimSpace(g.Email) == "" {
			warn("Google", fmt.Errorf("%s has no email or refresh token", a.Name))
			continue
		}
		out.Google = append(out.Google, hubmcp.GoogleAccount{
			Email: g.Email, RefreshToken: g.RefreshToken,
			ClientID: strings.TrimSpace(g.ClientID), ClientSecret: strings.TrimSpace(g.ClientSecret),
		})
	}

	mailboxes, skipped, err := framework.Accounts[mailboxCredential](h, typeMailbox)
	if err != nil {
		return hubmcp.Accounts{}, fmt.Errorf("list mailbox accounts: %w", err)
	}
	for _, e := range skipped {
		warn("mailbox", e)
	}
	sort.SliceStable(mailboxes, func(i, j int) bool { return mailboxes[i].Name < mailboxes[j].Name })
	for _, a := range mailboxes {
		m := a.Data
		if errValid := validateMailbox(m); errValid != nil {
			warn("mailbox", fmt.Errorf("%s: %w", a.Name, errValid))
			continue
		}
		out.Mailboxes = append(out.Mailboxes, hubmcp.MailboxAccount{
			Alias: m.Alias, Provider: m.Provider, Email: m.Email, Host: m.Host, Port: m.Port,
			SessionURL: m.SessionURL, Username: m.Username, Password: m.Password,
		})
	}

	moodle, skipped, err := framework.Accounts[moodleCredential](h, typeMoodle)
	if err != nil {
		return hubmcp.Accounts{}, fmt.Errorf("list Moodle accounts: %w", err)
	}
	for _, e := range skipped {
		warn("Moodle", e)
	}
	// One Moodle site: the most recently linked, as in the moodle plugin.
	var moodleLinkedAt string
	for _, a := range moodle {
		m := a.Data
		if strings.TrimSpace(m.URL) == "" || strings.TrimSpace(m.Token) == "" {
			continue
		}
		if out.Moodle == nil || m.LinkedAt > moodleLinkedAt {
			out.Moodle = &hubmcp.MoodleAccount{URL: m.URL, Token: m.Token}
			moodleLinkedAt = m.LinkedAt
		}
	}
	return out, nil
}

// validateMailbox applies the gateway's rules for mailbox accounts
// (validateMailboxAccount in internal/mcpgateway/connectors.go).
func validateMailbox(m mailboxCredential) error {
	if !validAlias(m.Alias) {
		return fmt.Errorf("alias %q must be letters, digits, '_' or '-'", m.Alias)
	}
	switch m.Provider {
	case "imap":
		if strings.TrimSpace(m.SMTPHost) == "" {
			return fmt.Errorf("mailbox %q needs an smtp_host", m.Alias)
		}
	case "jmap":
		if url := strings.TrimSpace(m.SessionURL); url != "" && !strings.HasPrefix(url, "https://") {
			return fmt.Errorf("mailbox %q: the JMAP session URL must be https", m.Alias)
		}
	default:
		return fmt.Errorf("mailbox %q has unknown provider %q (imap or jmap)", m.Alias, m.Provider)
	}
	// A JMAP account may name its session URL instead of a host, as the mail
	// plugin allows (Account.Validate in mail/mailbox/account.go).
	noHost := strings.TrimSpace(m.Host) == "" && (m.Provider != "jmap" || strings.TrimSpace(m.SessionURL) == "")
	if noHost || strings.TrimSpace(m.Email) == "" || m.Password == "" {
		return fmt.Errorf("mailbox %q needs email, host and password", m.Alias)
	}
	return nil
}

func validAlias(alias string) bool {
	if alias == "" || len(alias) > 64 {
		return false
	}
	for _, r := range alias {
		if !(r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return false
		}
	}
	return true
}

var (
	configureMu sync.Mutex
	configured  bool
)

// configure starts the MCP server once. The hub has no settings, so a
// reconfiguration keeps the running server and its cached Google tokens.
func configure([]byte) error {
	configureMu.Lock()
	defer configureMu.Unlock()
	if configured {
		return nil
	}
	if err := server.Set(hubmcp.NewServer(loadAccounts, hubmcp.Options{})); err != nil {
		return err
	}
	configured = true
	return nil
}

func shutdown() {
	configureMu.Lock()
	defer configureMu.Unlock()
	server.Close()
	configured = false
}

func newPlugin() *framework.Plugin {
	p := &framework.Plugin{
		Metadata: pluginapi.Metadata{
			Name:             "Hub",
			Version:          pluginVersion,
			Author:           "BierDav",
			GitHubRepository: "https://github.com/BierDav/cliproxyapi-plugins/tree/main/hub",
		},
		ErrorCode: "hub_error",
		Configure: configure,
		Shutdown:  shutdown,
	}
	mcpserver.Register(p, server)
	return p
}
