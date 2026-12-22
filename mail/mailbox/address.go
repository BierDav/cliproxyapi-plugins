package mailbox

import (
	"regexp"
	"strings"
)

// formatAddress renders an address as "Name <addr>" or "addr".
func formatAddress(name, address string) string {
	if address == "" {
		return ""
	}
	if name != "" {
		return name + " <" + address + ">"
	}
	return address
}

var angled = regexp.MustCompile(`<([^>]*)>`)

// extractAddress pulls the bare lower-case addr-spec out of a header value,
// so "Name <user@example.com>" and "user@example.com" compare equal.
func extractAddress(raw string) string {
	if m := angled.FindStringSubmatch(raw); m != nil {
		raw = m[1]
	}
	return strings.ToLower(strings.TrimSpace(raw))
}

var (
	addrSpec   = regexp.MustCompile(`^[^\s@<>"(),;:]+@[^\s@<>"(),;:]+\.[^\s@<>"(),;:.]+$`)
	allAngled  = regexp.MustCompile(`<([^<>]*)>`)
	controlChr = regexp.MustCompile(`[\x00-\x1f\x7f]`)
)

// strictAddress reduces a header value to one bare lower-case address, or
// returns false when a parser could read it two ways: several addresses, a
// display name carrying its own angle brackets or @, invisible or control
// characters, or no usable address at all. Every address that feeds a guard
// decision goes through it, so each ambiguity lands on the safe side.
func strictAddress(raw string) (string, bool) {
	text, removed := stripInvisible(raw)
	if removed > 0 || controlChr.MatchString(text) {
		return "", false
	}
	parts := splitAddressList(text)
	if len(parts) != 1 {
		return "", false
	}
	part := parts[0]
	matches := allAngled.FindAllStringSubmatchIndex(part, -1)
	if len(matches) > 1 {
		return "", false
	}
	address := strings.TrimSpace(part)
	if len(matches) == 1 {
		m := matches[0]
		address = strings.TrimSpace(part[m[2]:m[3]])
		display := part[:m[0]] + part[m[1]:]
		if strings.ContainsAny(display, "<>@") {
			return "", false
		}
	}
	if !addrSpec.MatchString(address) {
		return "", false
	}
	return strings.ToLower(address), true
}

// splitAddressList splits a header value like `"Smith, John" <j@x>, Other
// <o@y>` into the individual addresses, keeping commas inside quoted names
// and angle brackets.
func splitAddressList(raw string) []string {
	var out []string
	var buf strings.Builder
	inQuotes := false
	depth := 0
	runes := []rune(raw)
	for i := 0; i < len(runes); i++ {
		ch := runes[i]
		if ch == '\\' && inQuotes && i+1 < len(runes) {
			buf.WriteRune(ch)
			buf.WriteRune(runes[i+1])
			i++
			continue
		}
		if ch == '"' {
			inQuotes = !inQuotes
			buf.WriteRune(ch)
			continue
		}
		if !inQuotes {
			if ch == '<' {
				depth++
			} else if ch == '>' {
				depth = max(0, depth-1)
			}
		}
		if !inQuotes && depth == 0 && ch == ',' {
			if s := strings.TrimSpace(buf.String()); s != "" {
				out = append(out, s)
			}
			buf.Reset()
			continue
		}
		buf.WriteRune(ch)
	}
	if s := strings.TrimSpace(buf.String()); s != "" {
		out = append(out, s)
	}
	return out
}

// replyAllRecipients returns the To and Cc of a reply-all: the reply address
// and the original recipients, without the account's own addresses and
// without duplicates.
func replyAllRecipients(replyAddress string, to, cc, self []string) ([]string, []string) {
	own := map[string]bool{}
	for _, a := range self {
		own[extractAddress(a)] = true
	}
	seen := map[string]bool{}
	keep := func(list []string) []string {
		var out []string
		for _, a := range list {
			key := extractAddress(a)
			if a == "" || key == "" || own[key] || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, a)
		}
		return out
	}
	primary := keep(append([]string{replyAddress}, to...))
	if len(primary) == 0 {
		primary = []string{replyAddress}
	}
	return primary, keep(cc)
}

var (
	replyPrefix   = regexp.MustCompile(`(?i)^\s*re\s*:`)
	forwardPrefix = regexp.MustCompile(`(?i)^\s*fwd?\s*:`)
)

// ensureReplyPrefix adds "Re: " unless the subject already has it.
func ensureReplyPrefix(subject string) string {
	if replyPrefix.MatchString(subject) {
		return subject
	}
	return "Re: " + subject
}

// ensureForwardPrefix adds "Fwd: " unless the subject already has it.
func ensureForwardPrefix(subject string) string {
	if forwardPrefix.MatchString(subject) {
		return subject
	}
	return "Fwd: " + subject
}

// stripCRLF removes line breaks from a header value.
func stripCRLF(value string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(value)
}

// domainOf returns the lower-case domain of a bare address.
func domainOf(address string) string {
	at := strings.LastIndexByte(address, '@')
	if at < 0 {
		return ""
	}
	return strings.ToLower(address[at+1:])
}

// isAllowedRecipient reports whether address matches an allowlist entry: an
// exact address or an "@domain" pattern.
func isAllowedRecipient(address string, allowlist []string) bool {
	bare := extractAddress(address)
	domain := domainOf(bare)
	for _, entry := range allowlist {
		e := strings.ToLower(strings.TrimSpace(entry))
		if strings.HasPrefix(e, "@") {
			if domain == e[1:] {
				return true
			}
		} else if bare == e {
			return true
		}
	}
	return false
}

var allowedRecipientPattern = regexp.MustCompile(`(?i)^(@[a-z0-9.-]+\.[a-z]{2,}|[^\s@]+@[a-z0-9.-]+\.[a-z]{2,})$`)

// ValidAllowedRecipient reports whether entry is an exact address or an
// "@domain" pattern.
func ValidAllowedRecipient(entry string) bool {
	return allowedRecipientPattern.MatchString(strings.TrimSpace(entry))
}
