package gws

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Gmail thread tools.

type gmailThread struct {
	ID       string          `json:"id"`
	Messages []*gmailMessage `json:"messages"`
}

func getThread(ctx context.Context, c *client, id string) (*gmailThread, error) {
	var th gmailThread
	if err := c.getRetry(ctx, c.gmail("threads/"+seg(id), url.Values{"format": {"full"}}), &th); err != nil {
		return nil, err
	}
	return &th, nil
}

func threadMessageStatus(m *gmailMessage) string {
	var parts []string
	for _, want := range []struct{ label, text string }{{"DRAFT", "DRAFT, NOT SENT"}, {"TRASH", "IN TRASH"}} {
		for _, l := range m.LabelIDs {
			if l == want.label {
				parts = append(parts, want.text)
				break
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " [" + strings.Join(parts, ", ") + "]"
}

// loadThreadBodies fetches raw MIME per message for body_format=raw, or the
// attachment-backed bodies otherwise.
func loadThreadBodies(ctx context.Context, c *client, th *gmailThread, bodyFormat string) map[string]string {
	if bodyFormat != "raw" {
		for _, m := range th.Messages {
			fetchAttachmentBackedBodies(ctx, c, m)
		}
		return nil
	}
	raw := map[string]string{}
	for _, m := range th.Messages {
		if m == nil || m.ID == "" {
			continue
		}
		if msg, err := getMessage(ctx, c, m.ID, "raw"); err != nil {
			raw[m.ID] = fmt.Sprintf("[Failed to fetch raw MIME: %v]", err)
		} else {
			raw[m.ID] = decodeRawMIME(msg.Raw)
		}
	}
	return raw
}

func formatThreadContent(th *gmailThread, threadID, bodyFormat string, rawContents map[string]string, includeLinks bool) string {
	if len(th.Messages) == 0 {
		return fmt.Sprintf("No messages found in thread '%s'.", threadID)
	}
	threadSubject := headerOr(extractHeaders(th.Messages[0].payload(), []string{"Subject"}), "Subject", "(no subject)")
	lines := []string{"Thread ID: " + threadID, "Subject: " + threadSubject, fmt.Sprintf("Messages: %d", len(th.Messages)), ""}
	for i, m := range th.Messages {
		if m == nil {
			m = &gmailMessage{}
		}
		payload := m.payload()
		h := extractHeaders(payload, gmailMetadataHeaders)
		var body string
		if bodyFormat == "raw" {
			var ok bool
			if body, ok = rawContents[m.ID]; !ok {
				body = "[No raw content found]"
			}
		} else {
			text, html := extractMessageBodies(payload)
			body = formatBodyContent(text, html, bodyFormat, includeLinks, htmlBodyTruncateLimit) +
				renderAttachedMessages(payload, bodyFormat, true, includeLinks)
		}
		lines = append(lines, fmt.Sprintf("=== Message %d%s ===", i+1, threadMessageStatus(m)),
			"From: "+headerOr(h, "From", "(unknown sender)"), "Date: "+headerOr(h, "Date", "(unknown date)"))
		if v := h["Reply-To"]; v != "" {
			lines = append(lines, "Reply-To: "+v)
		}
		for _, n := range []string{"To", "Cc"} {
			if v, ok := h[n]; ok {
				lines = append(lines, n+": "+v)
			} else {
				lines = append(lines, n+": [not present in Gmail response]")
			}
		}
		for _, n := range []string{"Message-ID", "In-Reply-To", "References"} {
			if v := h[n]; v != "" {
				lines = append(lines, n+": "+v)
			}
		}
		if subject := headerOr(h, "Subject", "(no subject)"); subject != threadSubject {
			lines = append(lines, "Subject: "+subject)
		}
		if bodyFormat == "raw" {
			lines = append(lines, "", "--- RAW MIME ---", body, "")
		} else {
			lines = append(lines, "", body, "")
		}
		if attachments := extractAttachments(payload); len(attachments) > 0 {
			lines = append(lines, "--- ATTACHMENTS ---")
			for j, a := range attachments {
				lines = append(lines, formatAttachmentEntry(j, a, m.ID))
			}
			lines = append(lines, "")
		}
	}
	return strings.Join(lines, "\n")
}

func getGmailThreadContent(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		ThreadID        string `json:"thread_id"`
		BodyFormat      string `json:"body_format"`
		IncludeAnalysis bool   `json:"include_analysis"`
		IncludeLinks    bool   `json:"include_links"`
	}{BodyFormat: "text"}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	var th gmailThread
	if err := t.c.get(ctx, t.c.gmail("threads/"+seg(in.ThreadID), url.Values{"format": {"full"}}), &th); err != nil {
		return output{}, err
	}
	content := formatThreadContent(&th, in.ThreadID, in.BodyFormat, loadThreadBodies(ctx, t.c, &th, in.BodyFormat), in.IncludeLinks)
	if !in.IncludeAnalysis {
		return textOut(content)
	}
	contentJSON, _ := json.Marshal(content)
	doc := orderedObject([]string{"content", "analysis"}, map[string]json.RawMessage{
		"content": contentJSON, "analysis": analyzeThreadOwnership(&th, t.email)})
	var structured any
	_ = json.Unmarshal(doc, &structured)
	var indented bytes.Buffer
	_ = json.Indent(&indented, doc, "", "  ")
	return output{text: indented.String(), structured: structured}, nil
}

func getGmailThreadsContentBatch(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		ThreadIDs    []string `json:"thread_ids"`
		BodyFormat   string   `json:"body_format"`
		IncludeLinks bool     `json:"include_links"`
	}{BodyFormat: "text"}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	if len(in.ThreadIDs) == 0 {
		return output{}, fmt.Errorf("No thread IDs provided")
	}
	outputs := make([]string, len(in.ThreadIDs))
	parallel(len(in.ThreadIDs), 5, func(i int) {
		id := in.ThreadIDs[i]
		th, err := getThread(ctx, t.c, id)
		if err != nil {
			outputs[i] = fmt.Sprintf("⚠️ Thread %s: %v\n", id, err)
			return
		}
		outputs[i] = formatThreadContent(th, id, in.BodyFormat, loadThreadBodies(ctx, t.c, th, in.BodyFormat), in.IncludeLinks)
	})
	return textOut(fmt.Sprintf("Retrieved %d threads:", len(in.ThreadIDs)) + "\n\n" + strings.Join(outputs, "\n---\n\n"))
}

// --- addresses ---------------------------------------------------------------

type addrPair struct{ name, addr string }

// splitAddressList splits a header on commas outside quotes, comments and
// angle brackets.
func splitAddressList(s string) []string {
	var out []string
	depth, angle, quoted, start := 0, false, false, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && quoted:
			i++
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == '(':
			depth++
		case c == ')' && depth > 0:
			depth--
		case c == '<':
			angle = true
		case c == '>':
			angle = false
		case c == ',' && depth == 0 && !angle:
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

// parseAddr is a lenient email.utils.parseaddr.
func parseAddr(s string) addrPair {
	s = strings.TrimSpace(s)
	if s == "" {
		return addrPair{}
	}
	if a, err := mail.ParseAddress(s); err == nil {
		return addrPair{a.Name, a.Address}
	}
	if i := strings.LastIndexByte(s, '<'); i >= 0 {
		if j := strings.IndexByte(s[i:], '>'); j > 0 {
			name := strings.Trim(strings.TrimSpace(s[:i]), `"`)
			return addrPair{name, strings.TrimSpace(s[i+1 : i+j])}
		}
	}
	return addrPair{"", strings.Trim(s, `"`)}
}

// getAddresses is a lenient email.utils.getaddresses.
func getAddresses(values ...string) []addrPair {
	var out []addrPair
	for _, v := range values {
		if strings.TrimSpace(v) == "" {
			continue
		}
		if list, err := mail.ParseAddressList(v); err == nil {
			for _, a := range list {
				out = append(out, addrPair{a.Name, a.Address})
			}
			continue
		}
		for _, part := range splitAddressList(v) {
			if p := parseAddr(part); p.addr != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// normalizeEmail lowercases an address and drops plus-addressing.
func normalizeEmail(address string) string {
	addr := strings.ToLower(strings.TrimSpace(parseAddr(address).addr))
	local, domain, ok := strings.Cut(addr, "@")
	if addr == "" || !ok {
		return addr
	}
	local, _, _ = strings.Cut(local, "+")
	return local + "@" + domain
}

// --- ownership analysis --------------------------------------------------------

func orderedObject(keys []string, values map[string]json.RawMessage) json.RawMessage {
	var b bytes.Buffer
	b.WriteString("{")
	for i, k := range keys {
		if i > 0 {
			b.WriteString(",")
		}
		kj, _ := json.Marshal(k)
		b.Write(kj)
		b.WriteString(":")
		b.Write(values[k])
	}
	b.WriteString("}")
	return b.Bytes()
}

func messageTime(m *gmailMessage, dateHeader string) (time.Time, bool) {
	if m.InternalDate != "" {
		if ms, err := strconv.ParseInt(m.InternalDate, 10, 64); err == nil {
			return time.UnixMilli(ms).UTC(), true
		}
	}
	if dateHeader != "" {
		if t, err := mail.ParseDate(dateHeader); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

var analysisKeys = []string{"thread_id", "thread_subject", "last_sender", "last_timestamp", "ball_in_court_of",
	"message_count_by_sender", "participants", "excluded_drafts", "message_count"}

func analyzeThreadOwnership(th *gmailThread, userEmail string) json.RawMessage {
	enc := func(v any) json.RawMessage {
		var buf bytes.Buffer
		e := json.NewEncoder(&buf)
		e.SetEscapeHTML(false)
		_ = e.Encode(v)
		return bytes.TrimRight(buf.Bytes(), "\n")
	}
	values := map[string]json.RawMessage{"thread_id": enc(th.ID), "thread_subject": enc(nil), "last_sender": enc(nil),
		"last_timestamp": enc(nil), "ball_in_court_of": enc(nil), "message_count_by_sender": json.RawMessage("{}"),
		"participants": json.RawMessage("[]"), "excluded_drafts": enc(0), "message_count": enc(0)}
	if len(th.Messages) == 0 {
		return orderedObject(analysisKeys, values)
	}
	lowerHeaders := func(m *gmailMessage) map[string]string {
		h := map[string]string{}
		for _, x := range m.payload().Headers {
			h[strings.ToLower(x.Name)] = x.Value
		}
		return h
	}
	user := normalizeEmail(userEmail)
	if subject := lowerHeaders(th.Messages[0])["subject"]; subject != "" {
		values["thread_subject"] = enc(subject)
	}
	counts := map[string]int{}
	var senderOrder []string
	participants, nonDraft := map[string]bool{}, map[string]bool{}
	excluded := 0
	var lastTime time.Time
	var lastHeaders map[string]string
	for _, m := range th.Messages {
		if m == nil {
			continue
		}
		draft := false
		for _, l := range m.LabelIDs {
			draft = draft || l == "DRAFT"
		}
		h := lowerHeaders(m)
		fromNorm := ""
		if from := parseAddr(h["from"]).addr; from != "" {
			fromNorm = normalizeEmail(from)
		}
		var values []string
		for _, x := range m.payload().Headers {
			if n := strings.ToLower(x.Name); (n == "from" || n == "to" || n == "cc") && x.Value != "" {
				values = append(values, x.Value)
			}
		}
		msgParticipants := map[string]bool{}
		for _, a := range getAddresses(values...) {
			if n := normalizeEmail(a.addr); n != "" && strings.Contains(n, "@") {
				participants[n] = true
				msgParticipants[n] = true
			}
		}
		if draft {
			excluded++
			continue
		}
		for p := range msgParticipants {
			nonDraft[p] = true
		}
		if fromNorm != "" && strings.Contains(fromNorm, "@") {
			if counts[fromNorm] == 0 {
				senderOrder = append(senderOrder, fromNorm)
			}
			counts[fromNorm]++
		}
		if ts, ok := messageTime(m, h["date"]); ok && (lastHeaders == nil || !ts.Before(lastTime)) {
			lastTime, lastHeaders = ts, h
		}
	}
	countValues := map[string]json.RawMessage{}
	for _, s := range senderOrder {
		countValues[s] = enc(counts[s])
	}
	values["message_count_by_sender"] = orderedObject(senderOrder, countValues)
	sorted := sortedKeys(participants)
	if sorted == nil {
		sorted = []string{}
	}
	values["participants"] = enc(sorted)
	values["excluded_drafts"] = enc(excluded)
	values["message_count"] = enc(len(th.Messages))
	if lastHeaders == nil {
		return orderedObject(analysisKeys, values)
	}
	lastSenderRaw := lastHeaders["from"]
	lastSender := ""
	if a := parseAddr(lastSenderRaw).addr; a != "" {
		lastSender = normalizeEmail(a)
	}
	external := 0
	for p := range nonDraft {
		if user == "" || p != user {
			external++
		}
	}
	var ball any
	switch {
	case user == "" || !strings.Contains(user, "@") || !strings.Contains(lastSender, "@"):
	case external == 0:
	case lastSender == user:
		ball = "them"
	default:
		ball = "user"
	}
	if lastSenderRaw != "" {
		values["last_sender"] = enc(lastSenderRaw)
	}
	values["last_timestamp"] = enc(pyISO(lastTime))
	values["ball_in_court_of"] = enc(ball)
	return orderedObject(analysisKeys, values)
}
