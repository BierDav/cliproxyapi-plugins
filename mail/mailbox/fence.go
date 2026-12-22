package mailbox

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Untrusted mail text is wrapped in fence markers whose nonce is fresh for
// every tool response, so content cannot open or close a fence (mailbox-mcp's
// src/security/sanitize.ts).

func isInvisible(r rune) bool {
	return r >= 0x200B && r <= 0x200F || r >= 0x202A && r <= 0x202E || r >= 0x2060 && r <= 0x2064 ||
		r >= 0x2066 && r <= 0x2069 || r == 0xFEFF
}

// stripInvisible removes zero-width and bidirectional control characters.
func stripInvisible(text string) (string, int) {
	removed := 0
	cleaned := strings.Map(func(r rune) rune {
		if isInvisible(r) {
			removed++
			return -1
		}
		return r
	}, text)
	return cleaned, removed
}

// confusables maps characters that read as the letters of UNTRUSTED, an
// opening bracket or a slash; NFKC covers the fullwidth and mathematical
// forms.
var confusables = map[rune]rune{
	'Т': 'T', 'Τ': 'T', 'Ѕ': 'S', 'ѕ': 'S', 'Е': 'E', 'е': 'E', 'Ε': 'E',
	'Ν': 'N', 'Ԁ': 'D', 'ԁ': 'D', 'Α': 'A', 'А': 'A', 'а': 'A',
	'【': '[', '❲': '[', '⁅': '[', '∕': '/', '⁄': '/', '⧸': '/',
}

func canonicalRune(r rune) rune {
	if c, ok := confusables[r]; ok {
		return c
	}
	folded := []rune(norm.NFKC.String(string(r)))
	if len(folded) == 1 {
		r = folded[0]
	}
	upper := []rune(strings.ToUpper(string(r)))
	if len(upper) == 1 {
		return upper[0]
	}
	return unicode.ReplacementChar
}

// escapeFenceTags replaces the opening bracket of anything that looks like
// a fence marker (case variants and lookalikes included) with U+27E6.
func escapeFenceTags(content string) string {
	runes := []rune(content)
	canon := make([]rune, len(runes))
	for i, r := range runes {
		canon[i] = canonicalRune(r)
	}
	changed := false
	for i := range canon {
		if canon[i] != '[' {
			continue
		}
		j := i + 1
		for j < len(canon) && unicode.IsSpace(canon[j]) {
			j++
		}
		if j < len(canon) && canon[j] == '/' {
			j++
		}
		for j < len(canon) && unicode.IsSpace(canon[j]) {
			j++
		}
		if j+9 <= len(canon) && string(canon[j:j+9]) == "UNTRUSTED" {
			runes[i] = '⟦'
			changed = true
		}
	}
	if !changed {
		return content
	}
	return string(runes)
}

func newNonce() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// fence wraps the untrusted text of one tool response.
type fence struct {
	nonce          string
	hiddenChars    int
	invisibleChars int
}

func newFence() *fence { return &fence{nonce: newNonce()} }

func (f *fence) wrap(tag, content string) string {
	text, removed := stripInvisible(content)
	f.invisibleChars += removed
	full := tag + "_" + f.nonce
	return "[" + full + "]\n" + escapeFenceTags(text) + "\n[/" + full + "]"
}

// content fences body text, or a subject when subject is true.
func (f *fence) content(text string, subject bool) string {
	if subject {
		return f.wrap("UNTRUSTED_SUBJECT", text)
	}
	return f.wrap("UNTRUSTED_EMAIL_CONTENT", text)
}

func (f *fence) subject(text string) string { return f.content(text, true) }

// body fences a message body; HTML is reduced to the text a mail client
// shows.
func (f *fence) body(text string, isHTML bool) string {
	if !isHTML {
		return f.content(text, false)
	}
	visible, hidden := htmlToVisibleText(text)
	f.hiddenChars += hidden
	return f.content(visible, false)
}

// header fences a header value such as "to", "date" or "filename".
func (f *fence) header(value, field string) string {
	return f.wrap("UNTRUSTED_"+strings.ToUpper(field), value)
}

// sender fences a From value.
func (f *fence) sender(from string) string { return f.wrap("UNTRUSTED_FROM", from) }

// warnings are appended to the response when hidden or invisible text was
// removed.
func (f *fence) warnings() []string {
	var out []string
	if f.hiddenChars > 0 {
		out = append(out, fmt.Sprintf("Warning: this email contained %d characters of hidden text (not visible in a mail client), which were removed. Hidden text is a common prompt-injection technique.", f.hiddenChars))
	}
	if f.invisibleChars > 0 {
		out = append(out, fmt.Sprintf("Warning: %d invisible characters (zero-width or bidirectional controls) were removed from this email. Invisible characters are a common prompt-injection technique.", f.invisibleChars))
	}
	return out
}

var (
	fenceMarker  = regexp.MustCompile(`(?:\[UNTRUSTED_[A-Z_]+?(?:_[0-9a-f]{6,})?\]\n?|\n?\[/UNTRUSTED_[A-Z_]+?(?:_[0-9a-f]{6,})?\])`)
	fenceEscaped = regexp.MustCompile(`(?i)⟦(\s*/?\s*UNTRUSTED)`)
)

// stripFencing removes fence markers and undoes the bracket escaping, so
// nothing fence-related reaches a real recipient. Applied to every outgoing
// subject and body.
func stripFencing(text string) string {
	return fenceEscaped.ReplaceAllString(fenceMarker.ReplaceAllString(text, ""), "[$1")
}

var (
	pathLike     = regexp.MustCompile(`/[^\s:,'"]+/`)
	bearerToken  = regexp.MustCompile(`Bearer\s+[^\s"']+`)
	basicToken   = regexp.MustCompile(`Basic\s+[A-Za-z0-9+/=]+`)
	googleTokens = regexp.MustCompile(`ya29\.[^\s"']+|eyJ[A-Za-z0-9_-]+\.`)
)

// sanitizeError hides tokens and host paths in error text.
func sanitizeError(message string) string {
	message = googleTokens.ReplaceAllString(message, "[REDACTED]")
	message = bearerToken.ReplaceAllString(message, "Bearer [REDACTED]")
	message = basicToken.ReplaceAllString(message, "Basic [REDACTED]")
	return pathLike.ReplaceAllString(message, "[path]/")
}
