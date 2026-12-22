package gws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// Gmail message read tools.

func formatAttachmentEntry(i int, a attachmentInfo, messageID string) string {
	nested := ""
	if a.InAttachedMessage {
		nested = " [in attached message]"
	}
	return fmt.Sprintf("%d. %s (%s, %.1f KB)%s\n   Attachment ID: %s\n   Use get_gmail_attachment_content(message_id='%s', attachment_id='%s', attachment_index=%d) to download",
		i+1, a.Filename, a.MimeType, float64(a.Size)/1024, nested, a.AttachmentID, messageID, a.AttachmentID, i)
}

// formatAttachmentList renders the attachments one per line, with a newline
// after each entry when trailingNewline is set.
func formatAttachmentList(attachments []attachmentInfo, messageID string, trailingNewline bool) string {
	entries := make([]string, len(attachments))
	for i, a := range attachments {
		entries[i] = formatAttachmentEntry(i, a, messageID)
	}
	if trailingNewline {
		return strings.Join(entries, "\n") + "\n"
	}
	return strings.Join(entries, "\n")
}

func decodeRawMIME(rawData string) string {
	if rawData == "" {
		return "[No raw content found]"
	}
	decoded, err := decodeB64URL(rawData)
	if err != nil {
		return fmt.Sprintf("[Failed to decode raw MIME: %v]", err)
	}
	return truncateRunes(strings.ToValidUTF8(string(decoded), "\uFFFD"), rawBodyTruncateLimit)
}

func getGmailMessageContent(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		MessageID      string  `json:"message_id"`
		BodyFormat     string  `json:"body_format"`
		Full           bool    `json:"full"`
		Format         string  `json:"format"`
		IncludeHeaders bool    `json:"include_headers"`
		IncludeLinks   bool    `json:"include_links"`
		PageOffset     *int    `json:"page_offset"`
		PageSize       int     `json:"page_size"`
		ExpectedSHA256 *string `json:"expected_sha256"`
	}{BodyFormat: "text", Format: "full", IncludeHeaders: true, PageSize: 20000}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	if in.Format == "metadata" && in.BodyFormat != "text" {
		return output{}, userErrorf("body_format='html' and body_format='raw' require format='full'.")
	}
	if in.PageOffset != nil {
		if in.Full || in.Format != "full" || in.BodyFormat == "raw" {
			return output{}, userErrorf("Body pagination requires full=False, format='full', and body_format='text' or 'html'.")
		}
		if *in.PageOffset < 0 || in.PageSize < 1 || in.PageSize > 20000 {
			return output{}, userErrorf("page_offset must be >= 0 and page_size between 1 and 20000.")
		}
	} else if in.ExpectedSHA256 != nil || in.PageSize != 20000 {
		return output{}, userErrorf("expected_sha256 and page_size require page_offset.")
	}
	if in.Format == "metadata" && in.Full {
		return output{}, userErrorf("full=True requires format='full'.")
	}
	if in.Format == "metadata" && !in.IncludeHeaders {
		return output{}, userErrorf("include_headers=False requires format='full'.")
	}
	// Full exports are returned inline (workspace-mcp's stateless mode), so
	// raw MIME always shows its headers.
	if !in.IncludeHeaders && in.BodyFormat == "raw" {
		return output{}, userErrorf("include_headers=False cannot hide the headers in inline raw MIME; use body_format='text' or a full=True file export.")
	}
	meta, err := getMessage(ctx, t.c, in.MessageID, "metadata")
	if err != nil {
		return output{}, err
	}
	headers := extractHeaders(meta.payload(), gmailMetadataHeaders)
	if in.PageOffset != nil {
		return messagePage(ctx, t, in.MessageID, meta, in.BodyFormat, *in.PageOffset, in.PageSize, in.ExpectedSHA256, in.IncludeLinks, in.IncludeHeaders)
	}
	var lines []string
	if in.IncludeHeaders {
		lines = formatMessageHeaderLines(headers, "")
	}
	if in.Format == "metadata" {
		return textOut(strings.Join(lines, "\n"))
	}
	if in.Full {
		return exportFullMessage(ctx, t, in.MessageID, headers, in.BodyFormat, in.IncludeHeaders, in.IncludeLinks)
	}
	if in.BodyFormat == "raw" {
		msg, err := getMessage(ctx, t.c, in.MessageID, "raw")
		if err != nil {
			return output{}, err
		}
		lines = append(lines, "\n--- RAW MIME ---\n"+decodeRawMIME(msg.Raw))
		return textOut(strings.Join(lines, "\n"))
	}
	msg, err := getMessage(ctx, t.c, in.MessageID, "full")
	if err != nil {
		return output{}, err
	}
	fetchAttachmentBackedBodies(ctx, t.c, msg)
	payload := msg.payload()
	text, html := extractMessageBodies(payload)
	body := formatBodyContent(text, html, in.BodyFormat, in.IncludeLinks, htmlBodyTruncateLimit)
	if body == "" {
		body = "[No text/plain body found]"
	}
	lines = append(lines, "\n--- BODY ---\n"+body+renderAttachedMessages(payload, in.BodyFormat, in.IncludeHeaders, in.IncludeLinks))
	if attachments := extractAttachments(payload); len(attachments) > 0 {
		lines = append(lines, "\n--- ATTACHMENTS ---", formatAttachmentList(attachments, in.MessageID, false))
	}
	return textOut(strings.Join(lines, "\n"))
}

// exportFullMessage returns the complete, untruncated body inline, like
// workspace-mcp's stateless mode.
func exportFullMessage(ctx context.Context, t *toolCall, messageID string, headers map[string]string, bodyFormat string, includeHeaders, includeLinks bool) (output, error) {
	var notes []string
	var content []byte
	var extension string
	if bodyFormat == "raw" {
		msg, err := getMessage(ctx, t.c, messageID, "raw")
		if err != nil {
			return output{}, err
		}
		if msg.Raw == "" {
			return textOut("Error: message has no raw content to export.")
		}
		if content, err = decodeB64URL(msg.Raw); err != nil {
			return textOut(fmt.Sprintf("Error: failed to decode raw MIME content: %v", err))
		}
		extension = "eml"
	} else {
		msg, err := getMessage(ctx, t.c, messageID, "full")
		if err != nil {
			return output{}, err
		}
		fetchAttachmentBackedBodies(ctx, t.c, msg)
		text, html := extractMessageBodies(msg.payload())
		var body string
		if bodyFormat == "html" {
			extension = "html"
			switch {
			case strings.TrimSpace(html) != "":
				body = html
			case strings.TrimSpace(text) != "":
				body, extension = text, "txt"
				notes = append(notes, "No HTML body present; exported the plaintext body instead.")
			}
		} else {
			switch {
			case strings.TrimSpace(text) != "":
				body = text
			case strings.TrimSpace(html) != "":
				body = htmlToText(html)
			}
			if includeLinks {
				body += formatHTMLLinks(html, body, -1)
			}
			extension = "txt"
		}
		if strings.TrimSpace(body) == "" {
			return textOut("Error: message has no readable body content to export.")
		}
		content = []byte(body)
	}
	var lines []string
	if includeHeaders {
		lines = formatMessageHeaderLines(headers, "")
	}
	lines = append(lines, "\n--- FULL MESSAGE ---", "Format: "+extension, fmt.Sprintf("Size: %.1f KB (%d bytes)", float64(len(content))/1024, len(content)))
	for _, n := range notes {
		lines = append(lines, "Note: "+n)
	}
	lines = append(lines, "\nStateless mode: no file storage available, so the complete message is included inline below instead of as a download URL. It is NOT truncated.",
		"\n--- BODY (COMPLETE, NOT TRUNCATED) ---\n"+strings.ToValidUTF8(string(content), "\uFFFD"))
	return textOut(strings.Join(lines, "\n"))
}

// --- body pagination ---------------------------------------------------------

const maxPaginatedMessageBytes = 64 * 1024 * 1024

// findBody ports email.message.MIMEPart.get_body for one subtype.
func findBody(p *gmailPart, subtype string) *gmailPart {
	if p == nil || p.disposition() == "attachment" {
		return nil
	}
	maintype, sub, _ := strings.Cut(strings.ToLower(p.MimeType), "/")
	switch {
	case maintype == "text":
		if sub == subtype {
			return p
		}
		return nil
	case maintype != "multipart" || len(p.Parts) == 0:
		return nil
	case sub != "related":
		for _, c := range p.Parts {
			if b := findBody(c, subtype); b != nil {
				return b
			}
		}
		return nil
	}
	return findBody(relatedRoot(p), subtype)
}

func relatedRoot(p *gmailPart) *gmailPart {
	if len(p.Parts) == 0 {
		return nil
	}
	if start := p.contentParam("Content-Type", "start"); start != "" {
		for _, c := range p.Parts {
			if id, _ := c.header("Content-ID"); id == start {
				return c
			}
		}
	}
	return p.Parts[0]
}

func partText(p *gmailPart) string {
	if p == nil || p.Body.Data == "" {
		return ""
	}
	s, err := decodePartBody(p)
	if err != nil {
		return ""
	}
	return s
}

// renderPaginatedBody renders the outer message body without attachments
// or attached messages.
func renderPaginatedBody(p *gmailPart, bodyFormat string, includeLinks bool) string {
	if p == nil {
		return ""
	}
	maintype, _, _ := strings.Cut(strings.ToLower(p.MimeType), "/")
	if p.disposition() == "attachment" || maintype == "message" {
		return ""
	}
	switch mt := strings.ToLower(p.MimeType); {
	case mt == "multipart/alternative":
		return formatBodyContent(partText(findBody(p, "plain")), partText(findBody(p, "html")), bodyFormat, includeLinks, -1)
	case mt == "multipart/related":
		return renderPaginatedBody(relatedRoot(p), bodyFormat, includeLinks)
	case maintype == "multipart":
		var parts []string
		for _, c := range p.Parts {
			if s := renderPaginatedBody(c, bodyFormat, includeLinks); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n")
	case mt == "text/plain":
		return partText(p)
	case mt == "text/html":
		return formatBodyContent("", partText(p), bodyFormat, includeLinks, -1)
	}
	return ""
}

// fetchTextBodies fills every attachment-backed text body part.
func fetchTextBodies(ctx context.Context, c *client, messageID string, p *gmailPart) error {
	if p == nil {
		return nil
	}
	if strings.HasPrefix(strings.ToLower(p.MimeType), "text/") && p.Filename == "" && p.Body.Data == "" && p.Body.AttachmentID != "" {
		if msg := fetchBodyData(ctx, c, messageID, p); msg != "" {
			return userErrorf("%s", msg)
		}
	}
	for _, child := range p.Parts {
		if err := fetchTextBodies(ctx, c, messageID, child); err != nil {
			return err
		}
	}
	return nil
}

func messagePage(ctx context.Context, t *toolCall, messageID string, meta *gmailMessage, bodyFormat string, offset, size int,
	expected *string, includeLinks, includeHeaders bool) (output, error) {
	if meta.SizeEstimate != nil && *meta.SizeEstimate > maxPaginatedMessageBytes {
		return output{}, userErrorf("Message exceeds the paginated-read size limit.")
	}
	msg, err := getMessage(ctx, t.c, messageID, "full")
	if err != nil {
		return output{}, err
	}
	if err := fetchTextBodies(ctx, t.c, messageID, msg.Payload); err != nil {
		return output{}, err
	}
	text := []rune(renderPaginatedBody(msg.payload(), bodyFormat, includeLinks))
	sum := sha256.Sum256([]byte(string(text)))
	digest := hex.EncodeToString(sum[:])
	if expected != nil && *expected != digest {
		return output{}, userErrorf("Message representation changed; restart at page_offset=0.")
	}
	if offset > len(text) {
		return output{}, userErrorf("page_offset exceeds total_chars.")
	}
	end := min(offset+size, len(text))
	var b bytes.Buffer
	field := func(key string, v any, last bool) {
		k, _ := json.Marshal(key)
		val, _ := json.Marshal(v)
		b.Write(k)
		b.WriteString(": ")
		b.Write(val)
		if !last {
			b.WriteString(", ")
		}
	}
	var next any
	if end < len(text) {
		next = end
	}
	b.WriteString("{")
	field("message_id", messageID, false)
	field("body_format", bodyFormat, false)
	field("body", string(text[offset:end]), false)
	field("page_offset", offset, false)
	field("next_offset", next, false)
	field("total_chars", len(text), false)
	field("complete", end == len(text), false)
	field("body_sha256", digest, false)
	field("scope", "Decoded outer message body, excluding attachments and attached messages.", !includeHeaders)
	if includeHeaders {
		b.WriteString(`"headers": `)
		b.Write(orderedHeaderJSON(meta.payload(), gmailMetadataHeaders))
	}
	b.WriteString("}")
	return textOut(pyDumps(b.Bytes(), false))
}

// orderedHeaderJSON encodes extractHeaders' result in header order.
func orderedHeaderJSON(p *gmailPart, names []string) []byte {
	values := extractHeaders(p, names)
	target := map[string]string{}
	for _, n := range names {
		target[strings.ToLower(n)] = n
	}
	var b bytes.Buffer
	b.WriteString("{")
	seen := map[string]bool{}
	for _, h := range p.Headers {
		name, ok := target[strings.ToLower(h.Name)]
		if !ok || seen[name] {
			continue
		}
		if len(seen) > 0 {
			b.WriteString(", ")
		}
		seen[name] = true
		k, _ := json.Marshal(name)
		v, _ := json.Marshal(values[name])
		b.Write(k)
		b.WriteString(": ")
		b.Write(v)
	}
	b.WriteString("}")
	return b.Bytes()
}

// --- get_gmail_messages_content_batch ----------------------------------------

func getGmailMessagesContentBatch(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		MessageIDs   []string `json:"message_ids"`
		Format       string   `json:"format"`
		BodyFormat   string   `json:"body_format"`
		IncludeLinks bool     `json:"include_links"`
	}{Format: "full", BodyFormat: "text"}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	if len(in.MessageIDs) == 0 {
		return output{}, userErrorf("No message IDs provided")
	}
	if in.Format == "metadata" && in.BodyFormat != "text" {
		return output{}, userErrorf("body_format='html' and body_format='raw' require format='full'.")
	}
	format := "full"
	if in.Format == "metadata" || in.BodyFormat == "raw" {
		format = "metadata"
	}
	outputs := make([]string, len(in.MessageIDs))
	parallel(len(in.MessageIDs), 10, func(i int) {
		id := in.MessageIDs[i]
		msg, err := getMessage(ctx, t.c, id, format)
		if err != nil {
			outputs[i] = fmt.Sprintf("⚠️ Message %s: %v\n", id, err)
			return
		}
		payload := msg.payload()
		headers := extractHeaders(payload, gmailMetadataHeaders)
		text := strings.Join(formatMessageHeaderLines(headers, id), "\n") + "\nWeb Link: " + gmailWebURL(id, t.email) + "\n"
		if in.Format == "metadata" {
			outputs[i] = text
			return
		}
		label, body := "BODY", ""
		if in.BodyFormat == "raw" {
			label = "RAW MIME"
			if rawMsg, err := getMessage(ctx, t.c, id, "raw"); err != nil {
				body = fmt.Sprintf("[Failed to fetch raw MIME: %v]", err)
			} else {
				body = decodeRawMIME(rawMsg.Raw)
			}
		} else {
			fetchAttachmentBackedBodies(ctx, t.c, msg)
			plain, html := extractMessageBodies(payload)
			body = formatBodyContent(plain, html, in.BodyFormat, in.IncludeLinks, htmlBodyTruncateLimit) +
				renderAttachedMessages(payload, in.BodyFormat, true, in.IncludeLinks)
		}
		text += "\n--- " + label + " ---\n" + body + "\n"
		if attachments := extractAttachments(payload); len(attachments) > 0 {
			text += "\n--- ATTACHMENTS ---\n" + formatAttachmentList(attachments, id, true)
		}
		outputs[i] = text
	})
	return textOut(fmt.Sprintf("Retrieved %d messages:\n\n", len(in.MessageIDs)) + strings.Join(outputs, "\n---\n\n"))
}

// --- get_gmail_attachment_content --------------------------------------------

var mimeToExtension = map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif",
	"application/pdf": ".pdf", "application/zip": ".zip", "text/plain": ".txt", "text/html": ".html"}

var reservedFilenameChars = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)

var windowsReservedNames = func() map[string]bool {
	m := map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true}
	for i := 1; i <= 9; i++ {
		m[fmt.Sprintf("COM%d", i)] = true
		m[fmt.Sprintf("LPT%d", i)] = true
	}
	return m
}()

func sanitizeAttachmentFilename(name string) string {
	if name == "" {
		return "attachment"
	}
	name = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Zs, r) {
			return ' '
		}
		return r
	}, name)
	s := strings.TrimRight(reservedFilenameChars.ReplaceAllString(name, "_"), " .")
	if s == "" {
		return "attachment"
	}
	stem, _, _ := strings.Cut(s, ".")
	if windowsReservedNames[strings.ToUpper(stem)] {
		s = "_" + s
	}
	return s
}

// splitSuffix is Python's Path(name).stem and .suffix.
func splitSuffix(name string) (string, string) {
	i := strings.LastIndexByte(name, '.')
	if i <= 0 || i == len(name)-1 {
		return name, ""
	}
	return name[:i], name[i:]
}

func newUUID() string { return newRequestID() }

const attachmentExpiry = time.Hour

// saveAttachment writes data into the attachment directory and returns the
// file path. Files older than an hour are removed first.
func (s *server) saveAttachment(data []byte, filename, mimeType string) (string, error) {
	dir := s.opts.AttachmentDir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if info, errInfo := e.Info(); errInfo == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > attachmentExpiry {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
	id := newUUID()
	name := id + mimeToExtension[mimeType]
	if filename != "" {
		stem, suffix := splitSuffix(sanitizeAttachmentFilename(filename))
		tail := "_" + id + suffix
		if len(tail) >= 255 {
			tail = "_" + id
		}
		if budget := 255 - len(tail); len(stem) > budget {
			stem = strings.ToValidUTF8(stem[:budget], "")
		}
		name = stem + tail
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func base64ContentBlock(urlsafe string) []string {
	data, err := base64.URLEncoding.DecodeString(urlsafe)
	if err != nil {
		if data, err = decodeB64URL(urlsafe); err != nil {
			return []string{fmt.Sprintf("\n⚠️ Could not include base64 content: %v", err)}
		}
	}
	std := base64.StdEncoding.EncodeToString(data)
	return []string{fmt.Sprintf("\n📦 Base64 content (%d chars, standard base64):", len(std)), std}
}

func getGmailAttachmentContent(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	var in struct {
		MessageID       string `json:"message_id"`
		AttachmentID    string `json:"attachment_id"`
		ReturnBase64    bool   `json:"return_base64"`
		AttachmentIndex *int   `json:"attachment_index"`
	}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	var filename, mimeType string
	downloadID := in.AttachmentID
	var attachments []attachmentInfo
	metaLoaded := false
	loadMeta := func() {
		if metaLoaded {
			return
		}
		metaLoaded = true
		if msg, err := getMessage(ctx, t.c, in.MessageID, "full"); err == nil {
			attachments = extractAttachments(msg.payload())
			if m := findAttachmentMetadata(msg.payload(), in.AttachmentID); m != nil {
				filename, mimeType = m.Filename, m.MimeType
			}
		}
	}
	if in.AttachmentIndex != nil {
		loadMeta()
		if filename == "" && mimeType == "" {
			var matched *attachmentInfo
			if n := *in.AttachmentIndex; n < 0 || n >= len(attachments) {
				return textOut(fmt.Sprintf("Error: Invalid attachment_index %d. Message has %d downloadable attachment(s).", n, len(attachments)))
			}
			matched = &attachments[*in.AttachmentIndex]
			filename, mimeType, downloadID = matched.Filename, matched.MimeType, matched.AttachmentID
		}
	}
	var att struct {
		Size int64  `json:"size"`
		Data string `json:"data"`
	}
	if err := t.c.getRetry(ctx, t.c.gmail("messages/"+seg(in.MessageID)+"/attachments/"+seg(downloadID), nil), &att); err != nil {
		return textOut("Error: Failed to download attachment. The attachment ID may have changed.\n" +
			"Please fetch the message content again to get an updated attachment ID.\n\n" +
			"Error details: " + err.Error())
	}
	size := att.Size
	sizeLine := fmt.Sprintf("Size: %.1f KB (%d bytes)", float64(size)/1024, size)
	note := "\nNote: Attachment IDs are ephemeral. Always use IDs from the most recent message fetch."
	if filename == "" {
		loadMeta()
		for _, a := range attachments {
			if a.AttachmentID == in.AttachmentID {
				filename, mimeType = a.Filename, a.MimeType
				break
			}
		}
		if filename == "" && len(attachments) > 0 {
			var bySize []attachmentInfo
			for _, a := range attachments {
				if a.Size != 0 && abs64(a.Size-size) < 100 {
					bySize = append(bySize, a)
				}
			}
			if len(bySize) == 1 {
				filename, mimeType = bySize[0].Filename, bySize[0].MimeType
			}
		}
		if filename == "" && len(attachments) == 1 {
			filename, mimeType = attachments[0].Filename, attachments[0].MimeType
		}
	}
	data, err := decodeB64URL(att.Data)
	var path string
	if err == nil {
		path, err = t.srv.saveAttachment(data, filename, mimeType)
	}
	if err != nil {
		preview := att.Data
		if len(preview) > 100 {
			preview = preview[:100]
		}
		lines := []string{"Attachment downloaded successfully!", "Message ID: " + in.MessageID, sizeLine,
			"\n⚠️ Failed to save attachment file. Showing preview instead.", "\nBase64-encoded content (first 100 characters shown):",
			preview + "...", "\nError: " + err.Error(), note}
		if in.ReturnBase64 && att.Data != "" {
			lines = append(lines, base64ContentBlock(att.Data)...)
		}
		return textOut(strings.Join(lines, "\n"))
	}
	lines := []string{"Attachment downloaded successfully!", "Message ID: " + in.MessageID, "Filename: " + orDefault(filename, "unknown"),
		"Saved filename: " + filepath.Base(path), sizeLine, "\n📎 Saved to: " + path,
		"\nThe file has been saved to disk and can be accessed directly via the file path.", note}
	if in.ReturnBase64 && att.Data != "" {
		lines = append(lines, base64ContentBlock(att.Data)...)
	}
	return textOut(strings.Join(lines, "\n"))
}

func abs64(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}
