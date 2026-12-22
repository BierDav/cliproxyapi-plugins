package gws

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"html"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"
)

// Gmail-web style MIME composition (workspace-mcp gmail_web_mime.py). All
// messages, with or without attachments, use the Gmail web body layout:
// multipart/alternative with a plain part and a <div dir> HTML part, wrapped
// in multipart/related for inline images and multipart/mixed for files.

const blockquoteStyle = "margin:0px 0px 0px 0.8ex;border-left:1px solid rgb(204,204,204);padding-left:1ex"

const forwardSeparator = "---------- Forwarded message ---------"

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func gmailBoundary() string { return "000000000000" + randomHex(8) }

func stripHeaderControls(v string) string {
	return strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(v)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

const phraseSpecials = `()<>[]:;@\,."`

// formatAddr is Python's email.utils.formataddr for an ASCII name.
func formatAddr(name, addr string) string {
	if name == "" {
		return addr
	}
	if strings.ContainsAny(name, phraseSpecials) {
		name = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(name) + `"`
	}
	return name + " <" + addr + ">"
}

func formatDisplayAddress(name, email string) string {
	safeEmail := stripHeaderControls(email)
	if strings.TrimSpace(name) == "" {
		return safeEmail
	}
	safeName := stripHeaderControls(name)
	if isASCII(safeName) && len(safeName) <= 75 {
		return formatAddr(safeName, safeEmail)
	}
	return mime.BEncoding.Encode("utf-8", safeName) + " <" + safeEmail + ">"
}

// formatAddressList validates an address list and encodes non-ASCII names.
func formatAddressList(value string) (string, error) {
	list, err := mail.ParseAddressList(value)
	if err != nil || len(list) == 0 {
		return "", fmt.Errorf("Invalid address list: could not parse %s.", pyQuote(value))
	}
	if isASCII(value) && len(value) <= 998 {
		return value, nil
	}
	out := make([]string, len(list))
	for i, a := range list {
		out[i] = formatDisplayAddress(a.Name, a.Address)
	}
	return strings.Join(out, ", "), nil
}

// formatGmailDate renders "Mon, 2 Jan 2006 at 15:04" in the date's own zone.
func formatGmailDate(t time.Time) string {
	return fmt.Sprintf("%s, %d %s %d at %d:%02d", t.Format("Mon"), t.Day(), t.Format("Jan"), t.Year(), t.Hour(), t.Minute())
}

func formatAttributionPlain(name, email string, t time.Time) string {
	return fmt.Sprintf("On %s, %s <%s> wrote:", formatGmailDate(t), name, email)
}

func formatAttributionHTML(name, email string, t time.Time) string {
	safeEmail := html.EscapeString(email)
	return `<div dir="ltr" class="gmail_attr">On ` + formatGmailDate(t) + ", " + escapeBody(name) +
		` &lt;<a href="mailto:` + safeEmail + `">` + safeEmail + `</a>&gt; wrote:<br></div>`
}

func buildQuotePlain(parent string) string {
	lines := strings.Split(parent, "\n")
	for i, l := range lines {
		if l == "" {
			lines[i] = ">"
		} else {
			lines[i] = "> " + l
		}
	}
	return strings.Join(lines, "\n")
}

func buildQuoteContainerHTML(attribution, parent string) string {
	return `<div class="gmail_quote gmail_quote_container">` + attribution +
		`<blockquote class="gmail_quote" style="` + blockquoteStyle + `">` + parent + `</blockquote></div>`
}

func renderRecipientsHTML(raw string) string {
	var parts []string
	for _, a := range getAddresses(raw) {
		if a.addr == "" {
			continue
		}
		safe := html.EscapeString(a.addr)
		link := `<a href="mailto:` + safe + `">` + safe + `</a>`
		if strings.TrimSpace(a.name) != "" {
			parts = append(parts, escapeBody(a.name)+" &lt;"+link+"&gt;")
		} else {
			parts = append(parts, link)
		}
	}
	return strings.Join(parts, ", ")
}

type forwardHeader struct {
	fromName, fromEmail, date, subject, to string
}

func buildForwardedContainerHTML(h forwardHeader, origHTML string) string {
	var from []string
	if h.fromName != "" {
		from = append(from, `<strong class="gmail_sendername" dir="auto">`+escapeBody(h.fromName)+`</strong>`)
	}
	if h.fromEmail != "" {
		safe := html.EscapeString(h.fromEmail)
		from = append(from, `<span dir="auto">&lt;<a href="mailto:`+safe+`">`+safe+`</a>&gt;</span>`)
	}
	attr := `<div dir="ltr" class="gmail_attr">` + forwardSeparator + "<br>" +
		"From: " + strings.Join(from, " ") + "<br>" +
		"Date: " + escapeBody(h.date) + "<br>" +
		"Subject: " + escapeBody(h.subject) + "<br>" +
		"To: " + renderRecipientsHTML(h.to) + "<br></div>"
	return `<div class="gmail_quote gmail_quote_container">` + attr + origHTML + `</div>`
}

func buildForwardedPlain(h forwardHeader, origPlain string) string {
	from := h.fromName
	if h.fromName != "" && h.fromEmail != "" {
		from = h.fromName + " <" + h.fromEmail + ">"
	} else if from == "" {
		from = h.fromEmail
	}
	return forwardSeparator + "\nFrom: " + from + "\nDate: " + h.date + "\nSubject: " + h.subject + "\nTo: " + h.to + "\n\n" + origPlain
}

// --- encoding ----------------------------------------------------------------

func normalizeNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

func qpEncode(text string) string {
	var buf bytes.Buffer
	w := quotedprintable.NewWriter(&buf)
	_, _ = w.Write([]byte(strings.ReplaceAll(normalizeNewlines(text), "\n", "\r\n")))
	_ = w.Close()
	return strings.ReplaceAll(normalizeNewlines(buf.String()), "\n", "\r\n")
}

// b64Lines is base64 in 76-character CRLF lines.
func b64Lines(data []byte) string {
	enc := base64.StdEncoding.EncodeToString(data)
	var lines []string
	for len(enc) > 76 {
		lines = append(lines, enc[:76])
		enc = enc[76:]
	}
	lines = append(lines, enc)
	return strings.Join(lines, "\r\n")
}

// textPart encodes a text body with whichever of quoted-printable and base64
// is shorter.
func textPart(boundary, contentType, body string) string {
	cte, encoded := "quoted-printable", qpEncode(body)
	if b := b64Lines([]byte(body)); len(b) < len(encoded) {
		cte, encoded = "base64", b
	}
	return strings.Join([]string{"--" + boundary, contentType + `; charset="UTF-8"`, "Content-Transfer-Encoding: " + cte, "", encoded}, "\r\n")
}

// foldHeader folds an ASCII header value at spaces to 76-character lines.
func foldHeader(name, value string) string {
	if strings.Contains(value, "\r\n") || len(name)+2+len(value) <= 76 {
		return name + ": " + value
	}
	words := strings.Split(value, " ")
	var lines []string
	line := name + ":"
	for _, w := range words {
		if len(line)+1+len(w) > 76 && line != name+":" {
			lines = append(lines, line)
			line = ""
		}
		line += " " + w
	}
	lines = append(lines, line)
	return strings.Join(lines, "\r\n")
}

func encodeHeaderValue(value string) string {
	if isASCII(value) {
		return value
	}
	return mime.BEncoding.Encode("utf-8", value)
}

type mimeAttachment struct {
	data      []byte
	filename  string
	mimeType  string
	contentID string // inline when set
}

type composedMessage struct {
	subject, plain, html  string
	to, cc, bcc           string
	fromEmail, fromName   string
	inReplyTo, references string
	priority              string
	attachments           []mimeAttachment
}

var priorityHeaders = map[string][][2]string{
	"high":   {{"Importance", "High"}, {"X-Priority", "1 (Highest)"}, {"Priority", "urgent"}},
	"normal": {},
	"low":    {{"Importance", "Low"}, {"X-Priority", "5 (Lowest)"}, {"Priority", "non-urgent"}},
}

func checkedHeader(field, value string) (string, error) {
	if strings.ContainsAny(value, "\r\n") {
		return "", fmt.Errorf("Invalid %s header value: line breaks not allowed.", field)
	}
	return value, nil
}

func attachmentPart(boundary string, a mimeAttachment) string {
	mt := a.mimeType
	if !strings.Contains(mt, "/") {
		mt = "application/octet-stream"
	}
	ctype := mime.FormatMediaType(mt, map[string]string{"name": a.filename})
	if ctype == "" {
		ctype = mt
	}
	disposition := "attachment"
	id := a.contentID
	if id != "" {
		disposition = "inline"
	} else {
		id = "f_" + randomHex(5)
	}
	disp := mime.FormatMediaType(disposition, map[string]string{"filename": a.filename})
	if disp == "" {
		disp = disposition
	}
	return strings.Join([]string{"--" + boundary, "Content-Type: " + ctype, "Content-Disposition: " + disp,
		"Content-Transfer-Encoding: base64", "Content-ID: <" + id + ">", "X-Attachment-Id: " + id, "", b64Lines(a.data)}, "\r\n")
}

// buildRaw assembles the message and returns it base64url-encoded for the
// Gmail API.
func buildRaw(m composedMessage) (string, error) {
	subject, err := checkedHeader("Subject", m.subject)
	if err != nil {
		return "", err
	}
	if m.inReplyTo != "" && !replyPrefix.MatchString(subject) {
		subject = "Re: " + subject
	}
	headers := []string{"MIME-Version: 1.0"}
	if m.references != "" {
		refs, err := checkedHeader("References", m.references)
		if err != nil {
			return "", err
		}
		headers = append(headers, "References: "+strings.Join(strings.Fields(refs), "\r\n\t"))
	}
	if m.inReplyTo != "" {
		v, err := checkedHeader("In-Reply-To", m.inReplyTo)
		if err != nil {
			return "", err
		}
		headers = append(headers, foldHeader("In-Reply-To", v))
	}
	addrHeader := func(name, value string) error {
		if value == "" {
			return nil
		}
		v, err := checkedHeader(name, value)
		if err != nil {
			return err
		}
		if v, err = formatAddressList(v); err != nil {
			return err
		}
		headers = append(headers, foldHeader(name, v))
		return nil
	}
	if err := addrHeader("Bcc", m.bcc); err != nil {
		return "", err
	}
	headers = append(headers, foldHeader("Subject", encodeHeaderValue(subject)))
	if m.fromEmail != "" {
		headers = append(headers, foldHeader("From", formatDisplayAddress(m.fromName, m.fromEmail)))
	}
	if err := addrHeader("To", m.to); err != nil {
		return "", err
	}
	if err := addrHeader("Cc", m.cc); err != nil {
		return "", err
	}
	prio, ok := priorityHeaders[orDefault(m.priority, "normal")]
	if !ok {
		return "", fmt.Errorf("priority must be one of 'high', 'normal' or 'low'.")
	}
	for _, h := range prio {
		headers = append(headers, h[0]+": "+h[1])
	}
	for _, h := range headers {
		for _, line := range strings.Split(h, "\r\n") {
			if len(line) > 998 {
				return "", fmt.Errorf("Header contains a token too long to fit an RFC 5322 line.")
			}
		}
	}

	var inline, files []mimeAttachment
	for _, a := range m.attachments {
		if a.contentID != "" {
			inline = append(inline, a)
		} else {
			files = append(files, a)
		}
	}
	// HTML part, wrapped with its inline images.
	altBoundary := gmailBoundary()
	htmlPart := textPart(altBoundary, "Content-Type: text/html", m.html)
	if len(inline) > 0 {
		relBoundary := gmailBoundary()
		parts := []string{textPart(relBoundary, "Content-Type: text/html", m.html)}
		for _, a := range inline {
			parts = append(parts, attachmentPart(relBoundary, a))
		}
		htmlPart = "--" + altBoundary + "\r\nContent-Type: multipart/related; boundary=\"" + relBoundary + "\"\r\n\r\n" +
			strings.Join(parts, "\r\n") + "\r\n--" + relBoundary + "--"
	}
	alternative := strings.Join([]string{textPart(altBoundary, "Content-Type: text/plain", m.plain), htmlPart, "--" + altBoundary + "--", ""}, "\r\n")
	var message string
	if len(files) == 0 {
		message = strings.Join(headers, "\r\n") + "\r\nContent-Type: multipart/alternative; boundary=\"" + altBoundary + "\"\r\n\r\n" + alternative
	} else {
		mixed := gmailBoundary()
		parts := []string{"--" + mixed + "\r\nContent-Type: multipart/alternative; boundary=\"" + altBoundary + "\"\r\n\r\n" + alternative}
		for _, a := range files {
			parts = append(parts, attachmentPart(mixed, a))
		}
		message = strings.Join(headers, "\r\n") + "\r\nContent-Type: multipart/mixed; boundary=\"" + mixed + "\"\r\n\r\n" +
			strings.Join(parts, "\r\n") + "\r\n--" + mixed + "--\r\n"
	}
	return base64.URLEncoding.EncodeToString([]byte(message)), nil
}
