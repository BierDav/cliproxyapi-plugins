// Package hubmcp implements the hub MCP tools (the "hub" server, formerly the
// gateway's in-process tools). They give machine clients structured contracts
// over the linked accounts: mail change events, contacts and Moodle
// assignments. See ../README.md.
package hubmcp

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Accounts is the credential snapshot one tool call works with. An empty
// field means the account is not linked; tools that need it return an error.
type Accounts struct {
	// Google lists the linked Google accounts. Every one is a mail_changes
	// source; the contacts tools use the first.
	Google    []GoogleAccount
	Mailboxes []MailboxAccount
	Moodle    *MoodleAccount
}

// AccountSource returns the accounts for one tool call. The hub calls it at
// the start of every call, so linking or removing an account takes effect on
// the next call.
type AccountSource func(ctx context.Context) (Accounts, error)

// StaticAccounts returns an AccountSource that always returns accounts.
func StaticAccounts(accounts Accounts) AccountSource {
	return func(context.Context) (Accounts, error) { return accounts, nil }
}

// GoogleAccount is a linked Google account with the OAuth client that issued
// its refresh token.
type GoogleAccount struct {
	Email        string
	RefreshToken string
	ClientID     string
	ClientSecret string
}

// MailboxAccount is a linked IMAP or JMAP mailbox.
type MailboxAccount struct {
	// Alias names the account: letters, digits, '_' and '-'. The
	// mail_changes account id is "mailbox:<alias>".
	Alias string
	// Provider is "imap" or "jmap".
	Provider string
	Email    string
	// Host is the IMAP server, or for JMAP the host serving /.well-known/jmap.
	Host string
	// Port is the IMAP port (default 993).
	Port int
	// SessionURL overrides the JMAP session URL.
	SessionURL string
	// Username defaults to Email.
	Username string
	Password string
}

// MoodleAccount is a linked Moodle site.
type MoodleAccount struct {
	URL   string
	Token string
}

// Options tunes the hub. Zero values use defaults.
type Options struct {
	// HTTPClient is used for every outbound HTTP request. Nil uses a default
	// client.
	HTTPClient *http.Client
	// Now returns the current time. Nil uses time.Now. Tests set a fixed clock.
	Now func() time.Time
	// ToolTimeout bounds one tool call, including every outbound request it
	// makes. Zero uses 14 seconds.
	ToolTimeout time.Duration
	// GoogleTokenURL, GmailBaseURL and PeopleBaseURL override the Google
	// endpoints (tests). Empty uses the public Google endpoints.
	GoogleTokenURL string
	GmailBaseURL   string
	PeopleBaseURL  string
	// IMAPTLSConfig is the base TLS configuration for IMAP connections. Nil
	// uses the system roots. ServerName is set from the account host when
	// empty.
	IMAPTLSConfig *tls.Config
}

const (
	defaultGoogleTokenURL = "https://oauth2.googleapis.com/token"
	defaultGmailBaseURL   = "https://gmail.googleapis.com"
	defaultPeopleBaseURL  = "https://people.googleapis.com"

	// defaultToolTimeout bounds every hub tool call. This is a deliberate
	// exception to the AGENTS.md rule against timeouts after a connection is
	// established: hub clients sit behind a credential proxy that gives up
	// after 20 seconds, so each tool must answer (possibly with per-account
	// errors) within about 15 seconds. Every outbound call runs under the
	// request context narrowed to this budget.
	defaultToolTimeout = 14 * time.Second
	// accountMargin is kept from the tool budget for assembling the answer
	// after the per-account work, so a slow account becomes an "error" entry
	// instead of failing the whole call.
	accountMargin = 1500 * time.Millisecond
)

// hub is the view of one tool call: the shared state of the server instance
// and the accounts loaded for the call.
type hub struct {
	*shared
	accounts Accounts
}

// shared holds the settings and the caches of one server instance, used by
// every tool call.
type shared struct {
	load   AccountSource
	client *http.Client
	// moodleClient is client without redirects to other sites.
	moodleClient *http.Client
	now          func() time.Time
	timeout      time.Duration

	tokenURL  string
	gmailURL  string
	peopleURL string
	imapTLS   *tls.Config

	// tokenMu guards tokens, the cached Google access tokens by account
	// (see googleTokenKey), so a relinked account gets its own token.
	tokenMu sync.Mutex
	tokens  map[string]cachedToken
}

// NewServer returns an MCP server exposing the hub tools for the accounts
// that accounts returns on each call.
func NewServer(accounts AccountSource, opts Options) *mcp.Server {
	h := newShared(accounts, opts)
	server := mcp.NewServer(&mcp.Implementation{Name: "cliproxy-hub", Version: "1"}, nil)
	h.register(server)
	return server
}

// newHub returns a call view with fixed accounts (tests).
func newHub(accounts Accounts, opts Options) *hub {
	return newShared(StaticAccounts(accounts), opts).withAccounts(accounts)
}

func newShared(accounts AccountSource, opts Options) *hub {
	h := &hub{shared: &shared{
		load:      accounts,
		client:    opts.HTTPClient,
		now:       opts.Now,
		timeout:   opts.ToolTimeout,
		tokenURL:  opts.GoogleTokenURL,
		gmailURL:  opts.GmailBaseURL,
		peopleURL: opts.PeopleBaseURL,
		imapTLS:   opts.IMAPTLSConfig,
		tokens:    map[string]cachedToken{},
	}}
	if h.client == nil {
		h.client = &http.Client{}
	}
	h.moodleClient = sameSiteClient(h.client)
	if h.now == nil {
		h.now = time.Now
	}
	if h.timeout <= 0 {
		h.timeout = defaultToolTimeout
	}
	if h.tokenURL == "" {
		h.tokenURL = defaultGoogleTokenURL
	}
	if h.gmailURL == "" {
		h.gmailURL = defaultGmailBaseURL
	}
	if h.peopleURL == "" {
		h.peopleURL = defaultPeopleBaseURL
	}
	return h
}

// toolContext narrows ctx to the tool budget (see defaultToolTimeout).
func (h *hub) toolContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, h.timeout)
}

// call starts a tool call: it narrows ctx to the tool budget and returns a
// view with the accounts loaded now.
func (h *hub) call(ctx context.Context) (*hub, context.Context, context.CancelFunc, error) {
	ctx, cancel := h.toolContext(ctx)
	accounts, err := h.load(ctx)
	if err != nil {
		cancel()
		return nil, nil, nil, fmt.Errorf("read the linked accounts: %w", err)
	}
	return &hub{shared: h.shared, accounts: accounts}, ctx, cancel, nil
}

// withAccounts returns a view of the same server with other accounts.
func (h *hub) withAccounts(accounts Accounts) *hub {
	return &hub{shared: h.shared, accounts: accounts}
}

func (h *hub) register(server *mcp.Server) {
	h.registerMail(server)
	h.registerContacts(server)
	h.registerMoodle(server)
	h.registerMoodleSubmit(server)
	h.registerMoodleFiles(server)
}

// textResult is the short human-readable summary sent next to the structured
// content. It never contains mail or contact text.
func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}
