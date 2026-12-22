package gws

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Gmail send, draft and forward tools.

var replyPrefix = regexp.MustCompile(`(?i)^\s*(?:\[[^\]]*\]\s*)*re\s*:`)

type composeInput struct {
	To                          *string           `json:"to"`
	Subject                     *string           `json:"subject"`
	Body                        *string           `json:"body"`
	BodyFormat                  string            `json:"body_format"`
	Cc                          *string           `json:"cc"`
	Bcc                         *string           `json:"bcc"`
	FromName                    *string           `json:"from_name"`
	FromEmail                   *string           `json:"from_email"`
	ThreadID                    string            `json:"thread_id"`
	InReplyTo                   *string           `json:"in_reply_to"`
	References                  *string           `json:"references"`
	Attachments                 []json.RawMessage `json:"attachments"`
	IncludeSignature            bool              `json:"include_signature"`
	QuoteOriginal               bool              `json:"quote_original"`
	ReplyAll                    bool              `json:"reply_all"`
	ForwardMessageID            string            `json:"forward_message_id"`
	IncludeForwardedAttachments bool              `json:"include_forwarded_attachments"`
	Direction                   string            `json:"direction"`
	Priority                    string            `json:"priority"`
}

func decodeCompose(raw json.RawMessage) (*composeInput, error) {
	in := &composeInput{BodyFormat: "plain", IncludeSignature: true, IncludeForwardedAttachments: true, Direction: "auto", Priority: "normal"}
	if err := decode(raw, in); err != nil {
		return nil, err
	}
	if in.BodyFormat != "plain" && in.BodyFormat != "html" {
		return nil, userErrorf("body_format must be either 'plain' or 'html'.")
	}
	switch in.Direction {
	case "auto", "ltr", "rtl":
	default:
		return nil, userErrorf("direction must be one of 'auto', 'ltr' or 'rtl'.")
	}
	return in, nil
}

// --- send-as identities --------------------------------------------------------

type sendAsEntry struct {
	SendAsEmail        string `json:"sendAsEmail"`
	DisplayName        string `json:"displayName"`
	Signature          string `json:"signature"`
	IsDefault          bool   `json:"isDefault"`
	IsPrimary          bool   `json:"isPrimary"`
	VerificationStatus string `json:"verificationStatus"`
}

func sendAsEntries(ctx context.Context, c *client) ([]sendAsEntry, error) {
	var resp struct {
		SendAs []sendAsEntry `json:"sendAs"`
	}
	err := c.get(ctx, c.gmail("settings/sendAs", nil), &resp)
	if err == nil {
		return resp.SendAs, nil
	}
	if s := statusOf(err); s == http.StatusUnauthorized || (s == http.StatusForbidden && !isQuotaError(err)) {
		return nil, nil
	}
	return nil, userErrorf("Failed to fetch Gmail send-as signatures: %v", err)
}

// sendAsIdentity returns the sender address, display name and signature.
func sendAsIdentity(ctx context.Context, c *client, fromEmail, fallback string, requireMatch bool) (string, string, string, error) {
	entries, err := sendAsEntries(ctx, c)
	if err != nil {
		return "", "", "", err
	}
	usable := func(e sendAsEntry) bool { return e.VerificationStatus != "pending" }
	var selected *sendAsEntry
	if fromEmail != "" {
		if len(entries) == 0 {
			return fromEmail, "", "", nil
		}
		want := strings.ToLower(strings.TrimSpace(fromEmail))
		for i := range entries {
			if strings.ToLower(strings.TrimSpace(entries[i].SendAsEmail)) == want {
				selected = &entries[i]
				break
			}
		}
		if !requireMatch {
			if selected == nil {
				selected = &entries[0]
				for i := range entries {
					if entries[i].IsPrimary {
						selected = &entries[i]
						break
					}
				}
			}
		} else if selected == nil || !usable(*selected) {
			var accepted []string
			for _, e := range entries {
				if usable(e) {
					accepted = append(accepted, e.SendAsEmail)
				}
			}
			return "", "", "", userErrorf("'%s' is not an accepted 'Send mail as' address for this mailbox, and Gmail would silently send from the default address instead. "+
				"Accepted: %s. Add the address under Gmail Settings > Accounts > Send mail as, or omit from_email to use the default sender.",
				fromEmail, orDefault(strings.Join(accepted, ", "), "(none)"))
		}
	} else {
		for _, pick := range []func(sendAsEntry) bool{func(e sendAsEntry) bool { return e.IsDefault }, func(e sendAsEntry) bool { return e.IsPrimary }} {
			for i := range entries {
				if selected == nil && pick(entries[i]) {
					selected = &entries[i]
				}
			}
		}
		if selected == nil && len(entries) > 0 {
			selected = &entries[0]
		}
	}
	sender := orDefault(fromEmail, fallback)
	name, signature := "", ""
	if selected != nil {
		if fromEmail == "" {
			sender = orDefault(selected.SendAsEmail, fallback)
		}
		name, signature = strings.TrimSpace(selected.DisplayName), selected.Signature
	}
	return sender, name, signature, nil
}

// --- reply context -------------------------------------------------------------

type replyTarget struct {
	messageID, inReplyTo, references, subject, from, replyTo, to, cc, date string
	textBody, htmlBody                                                     string
}

type replyContext struct {
	messageIDs []string
	target     *replyTarget
}

func isEmailReaction(p *gmailPart) bool {
	if p == nil {
		return false
	}
	if p.MimeType == "text/vnd.google.email-reaction+json" {
		return true
	}
	for _, c := range p.Parts {
		if isEmailReaction(c) {
			return true
		}
	}
	return false
}

func fetchReplyContext(ctx context.Context, c *client, threadID, inReplyTo string, includeBodies bool) (*replyContext, error) {
	var th gmailThread
	if err := c.get(ctx, c.gmail("threads/"+seg(threadID), url.Values{"format": {"full"}}), &th); err != nil {
		if s := statusOf(err); s == http.StatusBadRequest || s == http.StatusNotFound {
			return nil, userErrorf("Thread '%s' was not found, or is not a valid Gmail API thread ID. Use the Thread ID returned by search_gmail_messages or "+
				"get_gmail_thread_content (a hex string such as '18c2f3a4b5d6e7f8'). The token in a Gmail web URL is a different identifier and cannot be used here.", threadID)
		}
		return nil, nil
	}
	if len(th.Messages) == 0 {
		return nil, nil
	}
	names := []string{"Message-ID", "In-Reply-To", "References", "Subject", "From", "Reply-To", "To", "Cc", "Date"}
	all := make([]*replyTarget, len(th.Messages))
	var eligible []*replyTarget
	for i, m := range th.Messages {
		if m == nil {
			m = &gmailMessage{}
			th.Messages[i] = m
		}
		h := extractHeaders(m.payload(), names)
		rt := &replyTarget{messageID: h["Message-ID"], inReplyTo: h["In-Reply-To"], references: h["References"], subject: h["Subject"],
			from: h["From"], replyTo: h["Reply-To"], to: h["To"], cc: h["Cc"], date: h["Date"]}
		all[i] = rt
		skip := rt.messageID == "" || isEmailReaction(m.payload())
		for _, l := range m.LabelIDs {
			skip = skip || l == "DRAFT" || l == "TRASH"
		}
		if !skip {
			eligible = append(eligible, rt)
		}
	}
	rc := &replyContext{}
	for _, e := range eligible {
		rc.messageIDs = append(rc.messageIDs, e.messageID)
	}
	targetIndex := -1
	if inReplyTo != "" {
		for i, rt := range all {
			if rt.messageID == inReplyTo {
				targetIndex = i
				break
			}
		}
	} else if len(eligible) > 0 {
		for i, rt := range all {
			if rt == eligible[len(eligible)-1] {
				targetIndex = i
			}
		}
	}
	if targetIndex >= 0 {
		rc.target = all[targetIndex]
		if includeBodies {
			msg := th.Messages[targetIndex]
			fetchAttachmentBackedBodies(ctx, c, msg)
			rc.target.textBody, rc.target.htmlBody = extractMessageBodies(msg.payload())
		}
	}
	return rc, nil
}

var angleIDs = regexp.MustCompile(`<[^>]+>`)

func parseMessageIDChain(v string) []string {
	if v == "" {
		return nil
	}
	if ids := angleIDs.FindAllString(v, -1); len(ids) > 0 {
		return ids
	}
	return strings.Fields(v)
}

func deriveReplyHeaders(ids []string, inReplyTo, references string, target *replyTarget) (string, string) {
	if len(ids) == 0 && target == nil {
		return inReplyTo, references
	}
	targetID := ""
	if target != nil {
		targetID = target.messageID
	}
	if inReplyTo == "" {
		inReplyTo = targetID
		if inReplyTo == "" {
			inReplyTo = ids[len(ids)-1]
		}
		references = ""
	}
	if references == "" {
		index := -1
		for i, id := range ids {
			if id == inReplyTo {
				index = i
				break
			}
		}
		switch {
		case targetID != "" && inReplyTo == targetID:
			chain := parseMessageIDChain(target.references)
			if len(chain) == 0 {
				if parents := parseMessageIDChain(target.inReplyTo); len(parents) == 1 {
					chain = parents
				}
			}
			found := false
			for _, id := range chain {
				found = found || id == targetID
			}
			if !found {
				chain = append(chain, targetID)
			}
			references = strings.Join(chain, " ")
		case inReplyTo != "" && index >= 0:
			references = strings.Join(ids[:index+1], " ")
		case inReplyTo != "":
			references = inReplyTo
		default:
			references = strings.Join(ids, " ")
		}
	}
	return inReplyTo, references
}

func deriveReplyAllRecipients(target *replyTarget, exclude []string, to, cc *string) (*string, *string) {
	excluded := map[string]bool{}
	for _, e := range exclude {
		if e != "" {
			excluded[strings.ToLower(e)] = true
		}
	}
	sender := target.replyTo
	if sender == "" {
		sender = target.from
	}
	derivedTo := deref(to)
	if derivedTo == "" {
		var list []string
		for _, a := range getAddresses(sender) {
			if a.addr != "" && !excluded[strings.ToLower(a.addr)] {
				list = append(list, a.addr)
			}
		}
		derivedTo = strings.Join(list, ", ")
	}
	derivedCc := cc
	if cc == nil {
		seen := map[string]bool{}
		for _, a := range getAddresses(derivedTo) {
			if a.addr != "" {
				seen[strings.ToLower(a.addr)] = true
			}
		}
		for e := range excluded {
			seen[e] = true
		}
		var others []string
		for _, a := range getAddresses(sender, target.to, target.cc) {
			if a.addr != "" && !seen[strings.ToLower(a.addr)] {
				seen[strings.ToLower(a.addr)] = true
				others = append(others, a.addr)
			}
		}
		derivedCc = nil
		if len(others) > 0 {
			s := strings.Join(others, ", ")
			derivedCc = &s
		}
	}
	if derivedTo == "" {
		return nil, derivedCc
	}
	return &derivedTo, derivedCc
}

func fillMissingBody(plain, htmlBody string) (string, string) {
	if plain == "" && htmlBody != "" {
		plain = strings.TrimSpace(htmlToTextPreservingBreaks(htmlBody))
	}
	if htmlBody == "" && plain != "" {
		htmlBody = plainBodyToHTML(plain)
	}
	return plain, htmlBody
}

func buildWebReplyBodies(plain, htmlBody string, target *replyTarget) (string, string) {
	parent := parseAddr(target.from)
	when, err := mail.ParseDate(target.date)
	if !strings.Contains(parent.addr, "@") || err != nil {
		return plain, htmlBody
	}
	name := strings.TrimSpace(parent.name)
	if name == "" {
		name = parent.addr
	}
	parentText, parentHTML := fillMissingBody(target.textBody, target.htmlBody)
	return plain + "\n\n" + formatAttributionPlain(name, parent.addr, when) + "\n\n" + buildQuotePlain(parentText),
		htmlBody + "<br>" + buildQuoteContainerHTML(formatAttributionHTML(name, parent.addr, when), parentHTML)
}

// --- attachments -------------------------------------------------------------

const maxEmailAttachmentBytes = 25 * 1024 * 1024

var contentIDSafe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+\-@]*$`)

func normalizeContentID(raw json.RawMessage) (string, error) {
	s := pyValue(raw)
	for _, r := range s {
		if r < 32 || r == 127 {
			return "", errors.New("content_id contains invalid control characters")
		}
	}
	v := strings.TrimSpace(strings.Trim(strings.TrimSpace(s), "<>"))
	if v == "" {
		return "", errors.New("content_id must not be empty")
	}
	if !contentIDSafe.MatchString(v) {
		return "", errors.New("content_id contains invalid characters; use letters, digits, '.', '_', '+', '-', or '@'")
	}
	return v, nil
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme == "" && u.Host == "") {
		if err == nil && u.Path != "" {
			return u.Path
		}
		return raw
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

func (s *server) downloadAttachment(ctx context.Context, rawURL string) ([]byte, string, error) {
	redacted := redactURL(rawURL)
	if u, errParse := url.Parse(rawURL); errParse != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, "", fmt.Errorf("Unsupported attachment URL %s: only http and https are allowed", redacted)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := s.opts.FetchClient.Do(req)
	if err != nil {
		return nil, "", cleanURLError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("Failed to fetch attachment URL %s (status %d)", redacted, resp.StatusCode)
	}
	data, over, err := readAllLimit(resp.Body, maxEmailAttachmentBytes)
	if err != nil {
		return nil, "", err
	}
	if over {
		return nil, "", fmt.Errorf("Attachment from %s exceeds 25 MB Gmail limit (%d bytes)", redacted, len(data))
	}
	return data, resp.Header.Get("Content-Type"), nil
}

func (s *server) insideAttachmentDir(p string) (string, error) {
	dir, err := filepath.Abs(s.opts.AttachmentDir)
	if err != nil {
		return "", err
	}
	if resolved, errEval := filepath.EvalSymlinks(dir); errEval == nil {
		dir = resolved
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if resolved, errEval := filepath.EvalSymlinks(abs); errEval == nil {
		abs = resolved
	}
	if rel, errRel := filepath.Rel(dir, abs); errRel != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("local file access is limited to the attachment directory %s, so '%s' could not be read. Save the file there first.", s.opts.AttachmentDir, p)
	}
	return abs, nil
}

// resolveAttachments turns the tool's attachment dicts into MIME parts and
// error messages, like _resolve_url_attachments plus _prepare_gmail_message.
func (s *server) resolveAttachments(ctx context.Context, items []json.RawMessage) ([]mimeAttachment, []string) {
	var out []mimeAttachment
	var errs []string
	for _, raw := range items {
		var a jobj
		if json.Unmarshal(raw, &a) != nil {
			errs = append(errs, "attachment: attachment must be an object")
			continue
		}
		filename, mimeType := a.s("filename", ""), a.s("mime_type", "")
		filePath, content, rawURL := a.s("path", ""), a.s("content", ""), a.s("url", "")
		label := orDefault(filename, orDefault(filePath, "attachment"))
		var data []byte
		switch {
		case a.has("url"):
			fetched, ctype, err := s.downloadAttachment(ctx, rawURL)
			if err != nil {
				errs = append(errs, orDefault(filename, redactURL(rawURL))+": "+err.Error())
				continue
			}
			data = fetched
			if filename == "" {
				u, _ := url.Parse(rawURL)
				candidate := ""
				if u != nil && u.Path != "" {
					candidate, _ = url.PathUnescape(path.Base(u.Path))
				}
				filename = "attachment"
				if strings.Contains(candidate, ".") {
					filename = candidate
				}
			}
			if mimeType == "" {
				base, _, _ := strings.Cut(ctype, ";")
				if base = strings.TrimSpace(base); base != "" && base != "application/octet-stream" {
					mimeType = base
				} else {
					mimeType = mime.TypeByExtension(filepath.Ext(filename))
				}
			}
		case filePath != "":
			abs, err := s.insideAttachmentDir(filePath)
			if err != nil {
				errs = append(errs, label+": "+err.Error())
				continue
			}
			info, err := os.Stat(abs)
			if err != nil {
				continue
			}
			if info.Size() > maxEmailAttachmentBytes {
				errs = append(errs, fmt.Sprintf("%s: Attachment exceeds %d bytes: %s", label, maxEmailAttachmentBytes, filepath.Base(abs)))
				continue
			}
			if data, err = os.ReadFile(abs); err != nil {
				errs = append(errs, label+": "+err.Error())
				continue
			}
			if filename == "" {
				filename = filepath.Base(abs)
			}
			if mimeType == "" {
				mimeType = mime.TypeByExtension(filepath.Ext(abs))
			}
		case content != "":
			if filename == "" {
				continue
			}
			var err error
			if data, err = base64.StdEncoding.DecodeString(content); err != nil {
				if data, err = decodeB64URL(content); err != nil {
					errs = append(errs, label+": "+err.Error())
					continue
				}
			}
		default:
			continue
		}
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		mimeType, _, _ = strings.Cut(mimeType, ";")
		filename = orDefault(stripHeaderControls(orDefault(filename, "attachment")), "attachment")
		part := mimeAttachment{data: data, filename: filename, mimeType: strings.TrimSpace(mimeType)}
		if cid, ok := a["content_id"]; ok && present(cid) {
			v, err := normalizeContentID(cid)
			if err != nil {
				errs = append(errs, label+": "+err.Error())
				continue
			}
			part.contentID = v
		}
		out = append(out, part)
	}
	return out, errs
}

func attachmentResult(attached, requested int) string {
	switch {
	case requested <= 0:
		return ""
	case attached == requested:
		return fmt.Sprintf(" with %d attachment(s)", attached)
	}
	return fmt.Sprintf(" with %d/%d attachment(s) attached", attached, requested)
}

// --- sending -------------------------------------------------------------------

// sendOnce sends without retries; failures that may have delivered the
// message are flagged.
func sendOnce(ctx context.Context, c *client, body map[string]any) (jobj, error) {
	var sent jobj
	err := c.do(ctx, http.MethodPost, c.gmail("messages/send", nil), body, &sent)
	if err == nil {
		return sent, nil
	}
	if s := statusOf(err); s != 0 && s < 500 || errors.Is(err, context.Canceled) {
		return nil, err
	}
	return nil, userErrorf("Gmail send failed with an ambiguous error (%v), so the message may already have been delivered. Check the Sent folder before sending again.", err)
}

func createDraft(ctx context.Context, c *client, message map[string]any) (jobj, error) {
	var draft jobj
	if err := c.doRetry(ctx, http.MethodPost, c.gmail("drafts", nil), map[string]any{"message": message}, &draft); err != nil {
		return nil, err
	}
	return draft, nil
}

func sendGmailMessage(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in, err := decodeCompose(raw)
	if err != nil {
		return output{}, err
	}
	if err := rejectEscapedHTMLBody(deref(in.Body), in.BodyFormat); err != nil {
		return output{}, err
	}
	if in.ForwardMessageID != "" {
		if deref(in.To) == "" {
			return output{}, userErrorf("'to' is required when forwarding via 'forward_message_id'.")
		}
		fromName := deref(in.FromName)
		if deref(in.FromEmail) != "" || (in.IncludeSignature && fromName == "") {
			_, display, _, err := sendAsIdentity(ctx, t.c, orDefault(deref(in.FromEmail), t.email), t.email, deref(in.FromEmail) != "")
			if err != nil {
				return output{}, err
			}
			fromName = orDefault(fromName, display)
		}
		return forwardMessage(ctx, t, in, orDefault(deref(in.FromEmail), t.email), fromName, false)
	}
	subject := deref(in.Subject)
	if in.Body == nil || (in.ThreadID == "" && strings.TrimSpace(subject) == "") {
		return output{}, userErrorf("'body' is required, and 'subject' is required unless replying with thread_id (it is then inherited from the parent message) or forwarding via 'forward_message_id'.")
	}
	if in.ReplyAll && in.ThreadID == "" {
		return output{}, userErrorf("'reply_all' requires a thread_id: the recipients are derived from the message being replied to.")
	}
	if deref(in.To) == "" && !(in.ThreadID != "" && in.ReplyAll) {
		return output{}, userErrorf("'to' is required unless replying with reply_all=True and a thread_id, which derives the recipients from the thread.")
	}
	sender := orDefault(deref(in.FromEmail), t.email)
	display, signature := "", ""
	if in.IncludeSignature {
		if _, display, signature, err = sendAsIdentity(ctx, t.c, sender, t.email, deref(in.FromEmail) != ""); err != nil {
			return output{}, err
		}
	}
	fromName := orDefault(deref(in.FromName), display)
	inReplyTo, references := deref(in.InReplyTo), deref(in.References)
	to, cc := in.To, in.Cc
	var rc *replyContext
	if in.ThreadID != "" && (in.QuoteOriginal || in.ReplyAll || strings.TrimSpace(subject) == "" || inReplyTo == "" || references == "") {
		if rc, err = fetchReplyContext(ctx, t.c, in.ThreadID, inReplyTo, in.QuoteOriginal); err != nil {
			return output{}, err
		}
	}
	var target *replyTarget
	var ids []string
	if rc != nil {
		target, ids = rc.target, rc.messageIDs
	}
	if in.ThreadID != "" && (inReplyTo == "" || references == "") {
		inReplyTo, references = deriveReplyHeaders(ids, inReplyTo, references, target)
	}
	if in.ReplyAll {
		if target == nil {
			return output{}, userErrorf("Could not load the message to reply to in thread '%s', so reply-all recipients cannot be derived. Retry, or pass 'to' and 'cc' explicitly without 'reply_all'.", in.ThreadID)
		}
		to, cc = deriveReplyAllRecipients(target, []string{t.email, sender}, to, cc)
	}
	if deref(to) == "" {
		return output{}, userErrorf("Could not derive a recipient from thread '%s'. Pass 'to' explicitly.", in.ThreadID)
	}
	if in.ThreadID != "" && strings.TrimSpace(subject) == "" {
		if target == nil || strings.TrimSpace(target.subject) == "" {
			return output{}, userErrorf("Could not inherit a subject from thread '%s'. Pass 'subject' explicitly.", in.ThreadID)
		}
		subject = target.subject
	}
	body := *in.Body
	if in.BodyFormat == "html" {
		body = htmlNewlinesToBr(body)
	}
	var quote *replyTarget
	if in.QuoteOriginal {
		quote = target
	}
	parts, attachErrs := t.srv.resolveAttachments(ctx, in.Attachments)
	if len(in.Attachments) > 0 && len(parts) == 0 {
		return output{}, noAttachmentsError(attachErrs)
	}
	rawMsg, err := composeRaw(in, subject, appendSignature(body, in.BodyFormat, signature), deref(to), deref(cc), sender, fromName, inReplyTo, references, quote, parts)
	if err != nil {
		return output{}, err
	}
	send := map[string]any{"raw": rawMsg}
	if in.ThreadID != "" {
		send["threadId"] = in.ThreadID
	}
	sent, err := sendOnce(ctx, t.c, send)
	if err != nil {
		return output{}, err
	}
	if len(in.Attachments) > 0 {
		return textOut(fmt.Sprintf("Email sent%s! Message ID: %s", attachmentResult(len(parts), len(in.Attachments)), sent.s("id", "None")))
	}
	return textOut("Email sent! Message ID: " + sent.s("id", "None"))
}

func noAttachmentsError(errs []string) error {
	details := ""
	if len(errs) > 0 {
		details = " Details: " + strings.Join(errs, "; ")
	}
	return userErrorf("No valid attachments were added. Verify each attachment path/content and retry.%s", details)
}

func composeRaw(in *composeInput, subject, body, to, cc, sender, fromName, inReplyTo, references string, quote *replyTarget, parts []mimeAttachment) (string, error) {
	plain, htmlBody := deriveWebBodies(body, in.BodyFormat, in.Direction)
	if quote != nil {
		plain, htmlBody = buildWebReplyBodies(plain, htmlBody, quote)
	}
	return buildRaw(composedMessage{subject: subject, plain: plain, html: htmlBody, to: to, cc: cc, bcc: deref(in.Bcc),
		fromEmail: sender, fromName: fromName, inReplyTo: inReplyTo, references: references, priority: in.Priority, attachments: parts})
}

func draftGmailMessage(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in, err := decodeCompose(raw)
	if err != nil {
		return output{}, err
	}
	if err := rejectEscapedHTMLBody(deref(in.Body), in.BodyFormat); err != nil {
		return output{}, err
	}
	if in.ForwardMessageID != "" {
		sender, display, _, err := sendAsIdentity(ctx, t.c, deref(in.FromEmail), t.email, true)
		if err != nil {
			return output{}, err
		}
		return forwardMessage(ctx, t, in, sender, orDefault(deref(in.FromName), display), true)
	}
	subject := deref(in.Subject)
	if in.Body == nil || (in.ThreadID == "" && strings.TrimSpace(subject) == "") {
		return output{}, userErrorf("Both 'subject' and 'body' are required when drafting a message. 'subject' may be omitted when replying with thread_id, " +
			"where it is inherited from the parent message; both are optional only when forwarding via 'forward_message_id'.")
	}
	if in.ReplyAll && in.ThreadID == "" {
		return output{}, userErrorf("'reply_all' requires a thread_id: the recipients are derived from the message being replied to.")
	}
	sender, display, signature := deref(in.FromEmail), "", ""
	if sender == "" || in.IncludeSignature {
		if sender, display, signature, err = sendAsIdentity(ctx, t.c, deref(in.FromEmail), t.email, true); err != nil {
			return output{}, err
		}
	}
	fromName := orDefault(deref(in.FromName), display)
	body := *in.Body
	if in.BodyFormat == "html" {
		body = htmlNewlinesToBr(body)
	}
	if !in.IncludeSignature {
		signature = ""
	}
	inReplyTo, references := deref(in.InReplyTo), deref(in.References)
	to, cc := in.To, in.Cc
	var rc *replyContext
	if in.ThreadID != "" && (in.QuoteOriginal || in.ReplyAll || strings.TrimSpace(subject) == "" || inReplyTo == "" || references == "" || deref(to) == "") {
		if rc, err = fetchReplyContext(ctx, t.c, in.ThreadID, inReplyTo, in.QuoteOriginal); err != nil {
			return output{}, err
		}
	}
	var target *replyTarget
	var ids []string
	if rc != nil {
		target, ids = rc.target, rc.messageIDs
	}
	if in.ThreadID != "" && (inReplyTo == "" || references == "") {
		inReplyTo, references = deriveReplyHeaders(ids, inReplyTo, references, target)
	}
	if in.ReplyAll {
		if target == nil {
			return output{}, userErrorf("Could not load the message to reply to in thread '%s', so reply-all recipients cannot be derived. Retry, or pass 'to' and 'cc' explicitly without 'reply_all'.", in.ThreadID)
		}
		to, cc = deriveReplyAllRecipients(target, []string{t.email, sender}, to, cc)
	} else if in.ThreadID != "" && deref(to) == "" && target != nil {
		if v := orDefault(target.replyTo, target.from); v != "" {
			to = &v
		}
	}
	if in.ThreadID != "" && strings.TrimSpace(subject) == "" {
		if target == nil || strings.TrimSpace(target.subject) == "" {
			return output{}, userErrorf("Could not inherit a subject from thread '%s'. Pass 'subject' explicitly.", in.ThreadID)
		}
		subject = target.subject
	}
	var quote *replyTarget
	if in.QuoteOriginal {
		quote = target
	}
	parts, attachErrs := t.srv.resolveAttachments(ctx, in.Attachments)
	if len(in.Attachments) > 0 && len(parts) == 0 {
		return output{}, noAttachmentsError(attachErrs)
	}
	rawMsg, err := composeRaw(in, subject, appendSignature(body, in.BodyFormat, signature), deref(to), deref(cc), sender, fromName, inReplyTo, references, quote, parts)
	if err != nil {
		return output{}, err
	}
	message := map[string]any{"raw": rawMsg}
	if in.ThreadID != "" && inReplyTo != "" && references != "" {
		message["threadId"] = in.ThreadID
	}
	draft, err := createDraft(ctx, t.c, message)
	if err != nil {
		return output{}, err
	}
	return textOut(fmt.Sprintf("Draft created%s! Draft ID: %s", attachmentResult(len(parts), len(in.Attachments)), draft.s("id", "None")))
}

// forwardMessage ports _forward_gmail_message_impl.
func forwardMessage(ctx context.Context, t *toolCall, in *composeInput, sender, fromName string, asDraft bool) (output, error) {
	original, err := getMessage(ctx, t.c, in.ForwardMessageID, "full")
	if err != nil {
		return output{}, err
	}
	if errs := fetchAttachmentBackedBodies(ctx, t.c, original); len(errs) > 0 {
		return output{}, userErrorf("Failed to include the original message body: %s", strings.Join(errs, "; "))
	}
	payload := original.payload()
	var parts []mimeAttachment
	if in.IncludeForwardedAttachments {
		var failed []string
		for _, a := range extractAttachments(payload) {
			var att struct {
				Data string `json:"data"`
			}
			err := t.c.getRetry(ctx, t.c.gmail("messages/"+seg(in.ForwardMessageID)+"/attachments/"+seg(a.AttachmentID), nil), &att)
			var data []byte
			if err == nil {
				data, err = decodeB64URL(att.Data)
			}
			if err != nil {
				failed = append(failed, a.Filename)
				continue
			}
			parts = append(parts, mimeAttachment{data: data, filename: a.Filename, mimeType: a.MimeType})
		}
		if len(failed) > 0 {
			return output{}, fmt.Errorf("Failed to include requested attachment(s): %s", strings.Join(failed, ", "))
		}
	}
	extra, attachErrs := t.srv.resolveAttachments(ctx, in.Attachments)
	requested := len(parts) + len(in.Attachments)
	parts = append(parts, extra...)
	if requested > 0 && len(parts) != requested {
		details := ""
		if len(attachErrs) > 0 {
			details = " Details: " + strings.Join(attachErrs, "; ")
		}
		return output{}, userErrorf("Failed to include requested attachment(s): %d/%d attached.%s", len(parts), requested, details)
	}
	subject, plain, htmlBody := buildForwardContent(extractHeaders(payload, []string{"Subject", "From", "Date", "To"}), payload,
		in.Body, in.BodyFormat, deref(in.Subject), in.Direction)
	rawMsg, err := buildRaw(composedMessage{subject: subject, plain: plain, html: htmlBody, to: deref(in.To), cc: deref(in.Cc), bcc: deref(in.Bcc),
		fromEmail: sender, fromName: fromName, priority: in.Priority, attachments: parts})
	if err != nil {
		return output{}, err
	}
	info := ""
	if requested > 0 {
		info = attachmentResult(len(parts), requested)
	}
	if asDraft {
		draft, err := createDraft(ctx, t.c, map[string]any{"raw": rawMsg})
		if err != nil {
			return output{}, err
		}
		return textOut(fmt.Sprintf("Forward draft created%s! Draft ID: %s", info, draft.s("id", "None")))
	}
	sent, err := sendOnce(ctx, t.c, map[string]any{"raw": rawMsg})
	if err != nil {
		return output{}, err
	}
	return textOut(fmt.Sprintf("Email forwarded%s! Message ID: %s", info, sent.s("id", "None")))
}

func buildForwardContent(h map[string]string, payload *gmailPart, note *string, noteFormat, subjectOverride, direction string) (string, string, string) {
	origSubject := headerOr(h, "Subject", "(no subject)")
	origFrom := headerOr(h, "From", "(unknown sender)")
	origDate := headerOr(h, "Date", "(unknown date)")
	subject := subjectOverride
	if subject == "" {
		lower := strings.TrimLeft(strings.ToLower(origSubject), " \t\r\n\f\v")
		if strings.HasPrefix(lower, "fwd:") || strings.HasPrefix(lower, "fw:") {
			subject = origSubject
		} else {
			subject = "Fwd: " + origSubject
		}
	}
	from := parseAddr(origFrom)
	if !strings.Contains(from.addr, "@") {
		from = addrPair{origFrom, ""}
	}
	date := origDate
	if when, err := mail.ParseDate(origDate); err == nil {
		date = formatGmailDate(when)
	}
	header := forwardHeader{fromName: strings.TrimSpace(from.name), fromEmail: from.addr, date: date, subject: origSubject, to: h["To"]}
	text, htmlBody := extractMessageBodies(payload)
	origPlain, origHTML := fillMissingBody(text, htmlBody)
	forwardPlain := buildForwardedPlain(header, origPlain)
	container := buildForwardedContainerHTML(header, origHTML)
	if deref(note) == "" {
		resolved := direction
		if resolved == "auto" {
			resolved = "ltr"
		}
		return subject, forwardPlain, newMessageHTML("<br>"+container, resolved)
	}
	var notePlain, noteHTML string
	if noteFormat == "html" {
		noteHTML = htmlNewlinesToBr(*note)
		notePlain = strings.TrimSpace(htmlToTextPreservingBreaks(noteHTML))
		if direction != "auto" {
			noteHTML = forceLeadingDir(noteHTML, direction)
		}
	} else {
		notePlain, noteHTML = *note, plainBodyToHTML(*note)
	}
	if notePlain != "" {
		forwardPlain = notePlain + "\n\n" + forwardPlain
	}
	return subject, forwardPlain, newMessageHTML(noteHTML+"<br><br>"+container, resolveDirection(direction, notePlain))
}

// --- SSRF-safe fetch client ----------------------------------------------------

func blockedIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() ||
		ip.Equal(net.IPv4bcast) || (ip.To4() == nil && len(ip) == net.IPv6len && ip[0] == 0x64 && ip[1] == 0xff && ip[2] == 0x9b) ||
		(ip.To4() != nil && ip.To4()[0] == 100 && ip.To4()[1]&0xc0 == 64) // carrier-grade NAT
}

// safeFetchClient downloads attachment URLs and refuses to connect to
// loopback, private, link-local and other internal addresses, including
// after redirects.
func safeFetchClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(network, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		if ip := net.ParseIP(host); ip == nil || blockedIP(ip) {
			return fmt.Errorf("refusing to fetch from internal address %s", host)
		}
		return nil
	}}
	transport := &http.Transport{DialContext: dialer.DialContext, Proxy: nil, TLSHandshakeTimeout: 10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second}
	return &http.Client{Transport: transport, Timeout: 2 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return fmt.Errorf("unsupported redirect scheme %q", req.URL.Scheme)
		}
		return nil
	}}
}
