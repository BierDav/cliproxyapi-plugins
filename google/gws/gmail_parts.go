package gws

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime"
	"net/url"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/htmlindex"
)

// Gmail message payloads (format=full) and the helpers that read them
// (workspace-mcp gmail_tools.py / gmail_helpers.py).

const (
	htmlBodyTruncateLimit = 20000
	rawBodyTruncateLimit  = 20000
)

var gmailMetadataHeaders = []string{"Subject", "From", "To", "Cc", "Reply-To", "Message-ID", "In-Reply-To",
	"References", "Date", "List-Unsubscribe", "Precedence", "List-Id"}

type gmailHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type gmailBody struct {
	AttachmentID string `json:"attachmentId,omitempty"`
	Size         int64  `json:"size"`
	Data         string `json:"data,omitempty"`
}

type gmailPart struct {
	PartID   string        `json:"partId,omitempty"`
	MimeType string        `json:"mimeType"`
	Filename string        `json:"filename"`
	Headers  []gmailHeader `json:"headers"`
	Body     gmailBody     `json:"body"`
	Parts    []*gmailPart  `json:"parts"`
}

type gmailMessage struct {
	ID           string     `json:"id"`
	ThreadID     string     `json:"threadId"`
	LabelIDs     []string   `json:"labelIds"`
	Snippet      string     `json:"snippet"`
	SizeEstimate *int64     `json:"sizeEstimate"`
	InternalDate string     `json:"internalDate"`
	Payload      *gmailPart `json:"payload"`
	Raw          string     `json:"raw"`
}

func (m *gmailMessage) payload() *gmailPart {
	if m.Payload == nil {
		return &gmailPart{}
	}
	return m.Payload
}

// decodeB64URL decodes Gmail base64url data with or without padding,
// skipping characters outside the alphabet like Python's urlsafe_b64decode.
func decodeB64URL(data string) ([]byte, error) {
	clean := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		switch c := data[i]; {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
			clean = append(clean, c)
		case c == '+':
			clean = append(clean, '-')
		case c == '/':
			clean = append(clean, '_')
		}
	}
	return base64.RawURLEncoding.DecodeString(string(clean))
}

func (p *gmailPart) header(name string) (string, bool) {
	for _, h := range p.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value, true
		}
	}
	return "", false
}

func (p *gmailPart) contentParam(header, param string) string {
	v, ok := p.header(header)
	if !ok {
		return ""
	}
	_, params, err := mime.ParseMediaType(v)
	if err != nil {
		return ""
	}
	return params[param]
}

func (p *gmailPart) disposition() string {
	v, ok := p.header("Content-Disposition")
	if !ok {
		return ""
	}
	d, _, _ := strings.Cut(v, ";")
	return strings.ToLower(strings.TrimSpace(d))
}

// decodeCharset decodes body bytes like workspace-mcp's decode_part_body:
// Gmail converts inline format=full data to UTF-8 but serves
// attachment-backed bodies in their declared charset.
func decodeCharset(raw []byte, charset string, attachmentBacked bool) string {
	if charset == "" {
		charset = "utf-8"
	}
	enc, err := htmlindex.Get(charset)
	name := ""
	if err == nil {
		name, _ = htmlindex.Name(enc)
	}
	utf8First := err != nil || name == "utf-8" || name == "windows-1252" || (!attachmentBacked && !strings.HasPrefix(name, "iso-2022"))
	if utf8First && utf8.Valid(raw) {
		return string(raw)
	}
	if err == nil && name != "utf-8" {
		if out, errDecode := enc.NewDecoder().Bytes(raw); errDecode == nil {
			return string(out)
		}
	}
	return strings.ToValidUTF8(string(raw), "")
}

// decodePartBody decodes a part's inline body data.
func decodePartBody(p *gmailPart) (string, error) {
	raw, err := decodeB64URL(p.Body.Data)
	if err != nil {
		return "", err
	}
	return decodeCharset(raw, p.contentParam("Content-Type", "charset"), p.Body.AttachmentID != ""), nil
}

// extractMessageBodies returns the first text/plain and text/html bodies.
func extractMessageBodies(payload *gmailPart) (text, html string) {
	if payload == nil {
		return "", ""
	}
	take := func(p *gmailPart) {
		if p.Body.Data == "" {
			return
		}
		decoded, err := decodePartBody(p)
		if err != nil {
			return
		}
		if p.MimeType == "text/plain" && text == "" {
			text = decoded
		} else if p.MimeType == "text/html" && html == "" {
			html = decoded
		}
	}
	queue := []*gmailPart{payload}
	if payload.Parts != nil {
		queue = append([]*gmailPart{}, payload.Parts...)
	}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if p == nil {
			continue
		}
		take(p)
		if strings.HasPrefix(p.MimeType, "multipart/") && p.Parts != nil {
			queue = append(queue, p.Parts...)
		}
	}
	take(payload)
	return text, html
}

type attachmentInfo struct {
	Filename          string
	MimeType          string
	Size              int64
	AttachmentID      string
	InAttachedMessage bool
}

// extractAttachments lists file parts depth first.
func extractAttachments(payload *gmailPart) []attachmentInfo {
	var out []attachmentInfo
	var walk func(p *gmailPart, nested bool)
	walk = func(p *gmailPart, nested bool) {
		if p == nil {
			return
		}
		if p.Filename != "" && p.Body.AttachmentID != "" {
			out = append(out, attachmentInfo{Filename: p.Filename, MimeType: orDefault(p.MimeType, "application/octet-stream"),
				Size: p.Body.Size, AttachmentID: p.Body.AttachmentID, InAttachedMessage: nested})
		}
		childNested := nested || strings.ToLower(p.MimeType) == "message/rfc822"
		for _, c := range p.Parts {
			walk(c, childNested)
		}
	}
	walk(payload, false)
	return out
}

// extractHeaders returns the named headers with their requested casing; To
// and Cc repeated headers are joined.
func extractHeaders(p *gmailPart, names []string) map[string]string {
	out := map[string]string{}
	if p == nil {
		return out
	}
	target := map[string]string{}
	for _, n := range names {
		target[strings.ToLower(n)] = n
	}
	for _, h := range p.Headers {
		lower := strings.ToLower(h.Name)
		name, ok := target[lower]
		if !ok {
			continue
		}
		if prev, seen := out[name]; seen && (lower == "to" || lower == "cc") {
			out[name] = joinNonEmpty(", ", prev, h.Value)
		} else {
			out[name] = h.Value
		}
	}
	return out
}

func headerOr(h map[string]string, name, def string) string {
	if v, ok := h[name]; ok {
		return v
	}
	return def
}

func formatMessageHeaderLines(h map[string]string, messageID string) []string {
	var lines []string
	if messageID != "" {
		lines = append(lines, "Message ID: "+messageID)
	}
	lines = append(lines, "Subject: "+headerOr(h, "Subject", "(no subject)"), "From: "+headerOr(h, "From", "(unknown sender)"),
		"Date: "+headerOr(h, "Date", "(unknown date)"))
	optional := func(name, label string) {
		if v := h[name]; v != "" {
			lines = append(lines, label+": "+v)
		}
	}
	optional("Reply-To", "Reply-To")
	optional("Message-ID", "Message-ID")
	optional("In-Reply-To", "In-Reply-To")
	optional("References", "References")
	for _, n := range []string{"To", "Cc"} {
		if v, ok := h[n]; ok {
			lines = append(lines, n+": "+v)
		} else {
			lines = append(lines, n+": [not present in Gmail response]")
		}
	}
	optional("List-Unsubscribe", "List-Unsubscribe")
	optional("Precedence", "Precedence")
	optional("List-Id", "List-Id")
	return lines
}

const (
	attachedMessageMaxDepth    = 3
	attachedMessageMaxCount    = 5
	attachedMessageHeaderLimit = 1000
)

// renderAttachedMessages renders message/rfc822 parts with their bodies.
func renderAttachedMessages(payload *gmailPart, bodyFormat string, includeHeaders, includeLinks bool) string {
	var blocks []string
	shown, overLimit, tooDeep := 0, 0, 0
	var names []string
	if includeHeaders {
		names = []string{"From", "To", "Cc", "Subject", "Date"}
	}
	type item struct {
		part  *gmailPart
		depth int
	}
	var stack []item
	push := func(parts []*gmailPart, depth int) {
		for i := len(parts) - 1; i >= 0; i-- {
			stack = append(stack, item{parts[i], depth})
		}
	}
	push(payload.Parts, 1)
	for len(stack) > 0 {
		it := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		child, depth := it.part, it.depth
		if child == nil {
			continue
		}
		if strings.ToLower(child.MimeType) == "message/rfc822" && len(child.Parts) > 0 {
			if depth > attachedMessageMaxDepth {
				tooDeep++
				continue
			}
			if shown >= attachedMessageMaxCount {
				overLimit++
				continue
			}
			shown++
			inner := child.Parts[0]
			headers := extractHeaders(inner, names)
			if len(headers) == 0 {
				headers = extractHeaders(child, names)
			}
			text, html := extractMessageBodies(inner)
			body := truncateRunes(formatBodyContent(text, html, bodyFormat, false, htmlBodyTruncateLimit), htmlBodyTruncateLimit)
			if includeLinks && bodyFormat == "text" {
				body += formatHTMLLinks(html, body, htmlBodyTruncateLimit)
			}
			lines := []string{fmt.Sprintf("--- ATTACHED MESSAGE %d (headers as claimed by the attachment, unverified) ---", shown)}
			for _, n := range names {
				if v, ok := headers[n]; ok {
					if runeLen(v) > attachedMessageHeaderLimit {
						v = string([]rune(v)[:attachedMessageHeaderLimit]) + " [truncated]"
					}
					lines = append(lines, n+": "+v)
				}
			}
			lines = append(lines, "", body)
			blocks = append(blocks, strings.Join(lines, "\n"))
			child = inner
			depth++
			if child == nil {
				continue
			}
		}
		push(child.Parts, depth)
	}
	if overLimit > 0 {
		blocks = append(blocks, fmt.Sprintf("--- %d more attached message(s) not shown (limit %d) ---", overLimit, attachedMessageMaxCount))
	}
	if tooDeep > 0 {
		blocks = append(blocks, fmt.Sprintf("--- %d attached message(s) nested more than %d deep not shown ---", tooDeep, attachedMessageMaxDepth))
	}
	var b strings.Builder
	for _, block := range blocks {
		b.WriteString("\n\n" + block)
	}
	return b.String()
}

type attachmentMeta struct {
	Filename string
	MimeType string
	Size     *int64
}

func findAttachmentMetadata(p *gmailPart, attachmentID string) *attachmentMeta {
	if p == nil {
		return nil
	}
	if p.Body.AttachmentID == attachmentID {
		size := p.Body.Size
		return &attachmentMeta{Filename: p.Filename, MimeType: orDefault(p.MimeType, "application/octet-stream"), Size: &size}
	}
	for _, c := range p.Parts {
		if m := findAttachmentMetadata(c, attachmentID); m != nil {
			return m
		}
	}
	return nil
}

// fetchAttachmentBackedBodies fills in the text bodies Gmail stores behind
// an attachmentId and returns why a body is still missing.
func fetchAttachmentBackedBodies(ctx context.Context, c *client, msg *gmailMessage) []string {
	if msg == nil || msg.Payload == nil {
		return nil
	}
	wanted := map[string]bool{"text/plain": true, "text/html": true}
	failures := map[string]string{}
	var order []string
	queue := []*gmailPart{msg.Payload}
	for len(queue) > 0 && len(wanted) > 0 {
		p := queue[0]
		queue = queue[1:]
		if p == nil {
			continue
		}
		if wanted[p.MimeType] && p.Body.Data == "" && p.Filename == "" && p.Body.AttachmentID != "" {
			if errText := fetchBodyData(ctx, c, msg.ID, p); errText != "" {
				if _, seen := failures[p.MimeType]; !seen {
					order = append(order, p.MimeType)
				}
				failures[p.MimeType] = errText
			}
		}
		if wanted[p.MimeType] && p.Body.Data != "" {
			delete(wanted, p.MimeType)
			delete(failures, p.MimeType)
		}
		if strings.HasPrefix(p.MimeType, "multipart/") {
			queue = append(queue, p.Parts...)
		}
	}
	var out []string
	for _, k := range order {
		if v, ok := failures[k]; ok {
			out = append(out, v)
		}
	}
	return out
}

func fetchBodyData(ctx context.Context, c *client, messageID string, p *gmailPart) string {
	var resp struct {
		Data string `json:"data"`
	}
	id := p.Body.AttachmentID
	if err := c.getRetry(ctx, c.gmail("messages/"+seg(messageID)+"/attachments/"+seg(id), nil), &resp); err != nil {
		return fmt.Sprintf("Could not fetch message body %s: %v", id, err)
	}
	if decoded, err := decodeB64URL(resp.Data); err != nil || len(decoded) == 0 {
		return fmt.Sprintf("Message body %s came back empty or undecodable", id)
	}
	p.Body.Data = resp.Data
	return ""
}

// gmailWebURL links a message or thread in Gmail's web UI.
func gmailWebURL(id, email string) string {
	return "https://mail.google.com/mail/?authuser=" + urlQuote(email, "@") + "#all/" + id
}

// urlQuote is Python's urllib.parse.quote(s, safe).
func urlQuote(s, safe string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("_.-~", c) >= 0 || strings.IndexByte(safe, c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// getMessage reads one message with retries.
func getMessage(ctx context.Context, c *client, id, format string) (*gmailMessage, error) {
	q := url.Values{"format": {format}}
	if format == "metadata" {
		q["metadataHeaders"] = gmailMetadataHeaders
	}
	var msg gmailMessage
	if err := c.getRetry(ctx, c.gmail("messages/"+seg(id), q), &msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

// --- search_gmail_messages ---------------------------------------------------

func searchGmailMessages(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		Query          string `json:"query"`
		PageSize       int    `json:"page_size"`
		PageToken      string `json:"page_token"`
		IncludeHeaders bool   `json:"include_headers"`
	}{PageSize: 10}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	q := url.Values{"q": {in.Query}, "maxResults": {fmt.Sprint(in.PageSize)}}
	if in.PageToken != "" {
		q.Set("pageToken", in.PageToken)
	}
	var resp struct {
		Messages      []*struct{ ID, ThreadID string } `json:"messages"`
		NextPageToken string                           `json:"nextPageToken"`
	}
	if err := t.c.get(ctx, t.c.gmail("messages", q), &resp); err != nil {
		return output{}, err
	}
	if len(resp.Messages) == 0 {
		return textOut(fmt.Sprintf("No messages found for query: '%s'", in.Query))
	}
	var headers []map[string]string
	if in.IncludeHeaders {
		headers = make([]map[string]string, len(resp.Messages))
		parallel(len(resp.Messages), 10, func(i int) {
			m := resp.Messages[i]
			if m == nil || m.ID == "" {
				return
			}
			msg, err := getMessage(ctx, t.c, m.ID, "metadata")
			if err != nil {
				return
			}
			h := extractHeaders(msg.payload(), gmailMetadataHeaders)
			if len(msg.LabelIDs) > 0 {
				h["Labels"] = strings.Join(msg.LabelIDs, ", ")
			}
			headers[i] = h
		})
	}
	lines := []string{fmt.Sprintf("Found %d messages matching '%s':", len(resp.Messages), in.Query), "", "📧 MESSAGES:"}
	for i, m := range resp.Messages {
		n := i + 1
		if m == nil {
			lines = append(lines, fmt.Sprintf("  %d. Message: Invalid message data", n), "     Error: Message object is null or malformed", "")
			continue
		}
		id, threadID := orDefault(m.ID, "unknown"), orDefault(m.ThreadID, "unknown")
		messageURL, threadURL := "N/A", "N/A"
		if id != "unknown" {
			messageURL = gmailWebURL(id, t.email)
		}
		if threadID != "unknown" {
			threadURL = gmailWebURL(threadID, t.email)
		}
		lines = append(lines, fmt.Sprintf("  %d. Message ID: %s", n, id))
		if headers != nil {
			if h := headers[i]; h == nil {
				lines = append(lines, "     Headers: unavailable (metadata fetch failed)")
			} else {
				lines = append(lines, "     Subject: "+headerOr(h, "Subject", "(no subject)"), "     From: "+headerOr(h, "From", "(unknown sender)"),
					"     Date: "+headerOr(h, "Date", "(unknown date)"))
				if h["Labels"] != "" {
					lines = append(lines, "     Labels: "+h["Labels"])
				}
			}
		}
		lines = append(lines, "     Web Link: "+messageURL, "     Thread ID: "+threadID, "     Thread Link: "+threadURL, "")
	}
	lines = append(lines, "💡 USAGE:",
		"  • Pass the Message IDs **as a list** to get_gmail_messages_content_batch()",
		"    e.g. get_gmail_messages_content_batch(message_ids=[...])",
		"  • Pass the Thread IDs to get_gmail_thread_content() (single) or get_gmail_threads_content_batch() (batch)")
	if resp.NextPageToken != "" {
		lines = append(lines, "", fmt.Sprintf("📄 PAGINATION: To get the next page, call search_gmail_messages again with page_token='%s'", resp.NextPageToken))
	}
	return textOut(strings.Join(lines, "\n"))
}
