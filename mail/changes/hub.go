// Package changes implements the mail_changes tool: new-mail events for every
// linked mailbox (Gmail through a linked Google account, IMAP and JMAP
// mailboxes), with an opaque cursor that holds all state. It is the former
// gateway hub tool of the same name, moved unchanged in behavior; its contract
// is documented in the plugin's README.md.
package changes

import (
	"context"
	"crypto/tls"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Accounts is the credential snapshot one call works with.
type Accounts struct {
	// Google are the linked Google accounts, read for Gmail.
	Google []GoogleAccount
	// Mailboxes are the linked IMAP and JMAP mailboxes.
	Mailboxes []Mailbox
}

// GoogleAccount is a linked Google account with the OAuth client that issued
// its refresh token.
type GoogleAccount struct {
	Email        string
	RefreshToken string
	ClientID     string
	ClientSecret string
}

// Mailbox is one linked IMAP or JMAP mailbox.
type Mailbox struct {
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

// Options tunes the tool. Zero values use defaults.
type Options struct {
	// Accounts returns the linked accounts; it is called on every tool call,
	// so linking or removing an account takes effect at once.
	Accounts func(ctx context.Context) (Accounts, error)
	// HTTPClient is used for every outbound HTTP request. Nil uses a default
	// client.
	HTTPClient *http.Client
	// Now returns the current time. Nil uses time.Now. Tests set a fixed clock.
	Now func() time.Time
	// ToolTimeout bounds one tool call, including every outbound request it
	// makes. Zero uses 14 seconds.
	ToolTimeout time.Duration
	// GoogleTokenURL and GmailBaseURL override the Google endpoints (tests).
	// Empty uses the public Google endpoints.
	GoogleTokenURL string
	GmailBaseURL   string
	// IMAPTLSConfig is the base TLS configuration for IMAP connections. Nil
	// uses the system roots. ServerName is set from the account host when
	// empty.
	IMAPTLSConfig *tls.Config
}

const (
	defaultGoogleTokenURL = "https://oauth2.googleapis.com/token"
	defaultGmailBaseURL   = "https://gmail.googleapis.com"

	// defaultToolTimeout bounds every call. Clients of mail_changes sit
	// behind a credential proxy that gives up after 20 seconds, so the tool
	// must answer (possibly with per-account errors) within about 15
	// seconds. Every outbound call runs under the request context narrowed
	// to this budget.
	defaultToolTimeout = 14 * time.Second
	// accountMargin is kept from the tool budget for assembling the answer
	// after the per-account work, so a slow account becomes an "error" entry
	// instead of failing the whole call.
	accountMargin = 1500 * time.Millisecond
)

// service holds the options and the caches shared by the tool calls.
type service struct {
	accountsFunc func(ctx context.Context) (Accounts, error)
	client       *http.Client
	now          func() time.Time
	timeout      time.Duration

	tokenURL string
	gmailURL string
	imapTLS  *tls.Config

	tokenMu sync.Mutex
	// tokens caches access tokens by refresh token.
	tokens map[string]cachedToken
}

type cachedToken struct {
	accessToken string
	expiry      time.Time
}

// Register adds mail_changes to server.
func Register(server *mcp.Server, opts Options) {
	newService(opts).registerMail(server)
}

func newService(opts Options) *service {
	h := &service{
		accountsFunc: opts.Accounts,
		client:       opts.HTTPClient,
		now:          opts.Now,
		timeout:      opts.ToolTimeout,
		tokenURL:     opts.GoogleTokenURL,
		gmailURL:     opts.GmailBaseURL,
		imapTLS:      opts.IMAPTLSConfig,
		tokens:       map[string]cachedToken{},
	}
	if h.accountsFunc == nil {
		h.accountsFunc = func(context.Context) (Accounts, error) { return Accounts{}, nil }
	}
	if h.client == nil {
		h.client = &http.Client{}
	}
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
	return h
}

// toolContext narrows ctx to the tool budget (see defaultToolTimeout).
func (h *service) toolContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, h.timeout)
}

// textResult is the short human-readable summary sent next to the structured
// content. It never contains mail text.
func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}
