package mailbox

import (
	"errors"
	"fmt"
	"strings"
)

// CredentialType is the host credential type of a mailbox.
const CredentialType = "mcp-mailbox"

// Account is one linked mailbox: the JSON of an mcp-mailbox credential.
type Account struct {
	Type string `json:"type"`
	// Alias names the account in the tools: letters, digits, '_' and '-'.
	Alias string `json:"alias"`
	// Provider is "imap" or "jmap".
	Provider string `json:"provider"`
	Email    string `json:"email"`
	// Host is the IMAP server, or for JMAP the host serving /.well-known/jmap.
	Host string `json:"host"`
	// Port is the IMAP port (default 993, TLS).
	Port int `json:"port,omitempty"`
	// SMTPHost and SMTPPort send mail for IMAP accounts (default port 587
	// with STARTTLS; 465 is implicit TLS).
	SMTPHost string `json:"smtp_host,omitempty"`
	SMTPPort int    `json:"smtp_port,omitempty"`
	// SessionURL overrides the JMAP session URL.
	SessionURL string `json:"session_url,omitempty"`
	// Username defaults to Email.
	Username string `json:"username,omitempty"`
	Password string `json:"password"`
	// Guards (mailbox-mcp's per-account safety settings).
	ReadOnly          bool     `json:"read_only,omitempty"`
	DraftsOnly        bool     `json:"drafts_only,omitempty"`
	AllowedRecipients []string `json:"allowed_recipients,omitempty"`
	DailySendLimit    *int     `json:"daily_send_limit,omitempty"`
	LinkedAt          string   `json:"linked_at,omitempty"`
}

const (
	defaultIMAPPort       = 993
	defaultSMTPPort       = 587
	defaultDailySendLimit = 100
)

// ValidAlias reports whether alias is letters, digits, '_' or '-' (at most
// 64 characters).
func ValidAlias(alias string) bool {
	if alias == "" || len(alias) > 64 {
		return false
	}
	for _, r := range alias {
		if !(r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}

// Normalize trims the fields and fills in the default ports.
func (a *Account) Normalize() {
	a.Type = CredentialType
	a.Alias = strings.TrimSpace(a.Alias)
	a.Provider = strings.ToLower(strings.TrimSpace(a.Provider))
	a.Email = strings.TrimSpace(a.Email)
	a.Host = strings.TrimSpace(a.Host)
	a.SMTPHost = strings.TrimSpace(a.SMTPHost)
	a.SessionURL = strings.TrimSpace(a.SessionURL)
	a.Username = strings.TrimSpace(a.Username)
	if a.Provider == "imap" {
		if a.Port == 0 {
			a.Port = defaultIMAPPort
		}
		if a.SMTPPort == 0 {
			a.SMTPPort = defaultSMTPPort
		}
		a.SessionURL = ""
	} else {
		a.Port, a.SMTPHost, a.SMTPPort = 0, "", 0
	}
	var allowed []string
	for _, entry := range a.AllowedRecipients {
		if entry = strings.TrimSpace(entry); entry != "" {
			allowed = append(allowed, entry)
		}
	}
	a.AllowedRecipients = allowed
}

// Validate checks a normalized account.
func (a *Account) Validate() error {
	if !ValidAlias(a.Alias) {
		return fmt.Errorf("mailbox alias %q must be letters, digits, '_' or '-'", a.Alias)
	}
	switch a.Provider {
	case "imap":
		if a.SMTPHost == "" {
			return fmt.Errorf("mailbox %q needs an SMTP host", a.Alias)
		}
	case "jmap":
		if a.SessionURL != "" && !strings.HasPrefix(a.SessionURL, "https://") {
			return fmt.Errorf("mailbox %q: the JMAP session URL must be https", a.Alias)
		}
	default:
		return fmt.Errorf("mailbox %q has unknown provider %q (imap or jmap)", a.Alias, a.Provider)
	}
	if (a.Host == "" && a.SessionURL == "") || a.Email == "" || a.Password == "" {
		return fmt.Errorf("mailbox %q needs email, host and password", a.Alias)
	}
	if a.Port < 0 || a.Port > 65535 || a.SMTPPort < 0 || a.SMTPPort > 65535 {
		return fmt.Errorf("mailbox %q has an invalid port", a.Alias)
	}
	for _, entry := range a.AllowedRecipients {
		if !ValidAllowedRecipient(entry) {
			return fmt.Errorf("invalid allowed recipient %q: use an exact address (user@example.com) or a domain pattern (@example.com)", entry)
		}
	}
	if a.DailySendLimit != nil && *a.DailySendLimit < 0 {
		return errors.New("the daily send limit must not be negative")
	}
	return nil
}

func (a *Account) username() string {
	if a.Username != "" {
		return a.Username
	}
	return a.Email
}

func (a *Account) dailyLimit() int {
	if a.DailySendLimit != nil {
		return *a.DailySendLimit
	}
	return defaultDailySendLimit
}
