package mailbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	jmapCore       = "urn:ietf:params:jmap:core"
	jmapMail       = "urn:ietf:params:jmap:mail"
	jmapSubmission = "urn:ietf:params:jmap:submission"
	// maxJMAPResponse caps a JMAP API response.
	maxJMAPResponse = 64 << 20
)

var (
	jmapSummaryProps = []string{"id", "threadId", "from", "to", "subject", "preview", "receivedAt", "mailboxIds", "hasAttachment"}
	jmapMessageProps = []string{"id", "threadId", "from", "to", "cc", "bcc", "replyTo", "subject", "preview", "receivedAt",
		"mailboxIds", "hasAttachment", "textBody", "htmlBody", "bodyValues", "attachments", "messageId", "references"}
)

// jmapProvider is a JMAP mailbox (RFC 8620, RFC 8621). Every URL must be
// https and redirects are refused, so the password never leaves for another
// place.
type jmapProvider struct {
	acc    *Account
	client *http.Client

	session    *jmapSession
	mailboxes  []jmapMailbox
	identities []jmapIdentity
}

type jmapSession struct {
	apiURL, downloadURL, uploadURL, accountID string
}

type jmapMailbox struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Role         string `json:"role"`
	TotalEmails  int    `json:"totalEmails"`
	UnreadEmails int    `json:"unreadEmails"`
}

type jmapIdentity struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

type jmapAddress struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

type jmapBodyPart struct {
	PartID      string `json:"partId"`
	BlobID      string `json:"blobId"`
	Size        int64  `json:"size"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Disposition string `json:"disposition"`
}

type jmapEmail struct {
	ID            string                            `json:"id"`
	BlobID        string                            `json:"blobId"`
	ThreadID      string                            `json:"threadId"`
	MailboxIDs    map[string]bool                   `json:"mailboxIds"`
	Keywords      map[string]bool                   `json:"keywords"`
	From          []jmapAddress                     `json:"from"`
	To            []jmapAddress                     `json:"to"`
	Cc            []jmapAddress                     `json:"cc"`
	Bcc           []jmapAddress                     `json:"bcc"`
	ReplyTo       []jmapAddress                     `json:"replyTo"`
	Subject       string                            `json:"subject"`
	Preview       string                            `json:"preview"`
	ReceivedAt    string                            `json:"receivedAt"`
	HasAttachment bool                              `json:"hasAttachment"`
	TextBody      []jmapBodyPart                    `json:"textBody"`
	HTMLBody      []jmapBodyPart                    `json:"htmlBody"`
	BodyValues    map[string]struct{ Value string } `json:"bodyValues"`
	Attachments   []jmapBodyPart                    `json:"attachments"`
	MessageID     []string                          `json:"messageId"`
	References    []string                          `json:"references"`
}

func newJMAPProvider(acc *Account, opts *Options) *jmapProvider {
	base := opts.HTTPClient
	if base == nil {
		base = http.DefaultClient
	}
	client := *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &jmapProvider{acc: acc, client: &client}
}

func (j *jmapProvider) kind() string          { return "jmap" }
func (j *jmapProvider) supportsThreads() bool { return true }
func (j *jmapProvider) close()                {}

func requireHTTPS(raw, what string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("%s: invalid URL", what)
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("%s: HTTPS required, got %s", what, u.Scheme)
	}
	return u, nil
}

// do sends an authenticated request and returns the body of a 2xx answer.
func (j *jmapProvider) do(ctx context.Context, method, rawURL, contentType string, body []byte, what string) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	req.SetBasicAuth(j.acc.username(), j.acc.Password)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := j.client.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJMAPResponse+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if len(data) > maxJMAPResponse {
		return nil, fmt.Errorf("%s: response too large", what)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("%s failed: %d", what, resp.StatusCode)
	}
	return data, nil
}

func (j *jmapProvider) sessionURL() string {
	if j.acc.SessionURL != "" {
		return j.acc.SessionURL
	}
	return "https://" + j.acc.Host + "/.well-known/jmap"
}

func (j *jmapProvider) ensureSession(ctx context.Context) (*jmapSession, error) {
	if j.session != nil {
		return j.session, nil
	}
	base, err := requireHTTPS(j.sessionURL(), "JMAP session URL")
	if err != nil {
		return nil, err
	}
	data, err := j.do(ctx, http.MethodGet, base.String(), "", nil, "JMAP session discovery")
	if err != nil {
		return nil, err
	}
	var doc struct {
		APIURL          string            `json:"apiUrl"`
		DownloadURL     string            `json:"downloadUrl"`
		UploadURL       string            `json:"uploadUrl"`
		PrimaryAccounts map[string]string `json:"primaryAccounts"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, errors.New("JMAP session discovery: not a session object")
	}
	s := &jmapSession{accountID: doc.PrimaryAccounts[jmapMail]}
	if s.accountID == "" {
		return nil, errors.New("JMAP session has no mail account")
	}
	for _, f := range []struct {
		raw  string
		dst  *string
		what string
	}{{doc.APIURL, &s.apiURL, "JMAP apiUrl"}, {doc.DownloadURL, &s.downloadURL, "JMAP downloadUrl"}, {doc.UploadURL, &s.uploadURL, "JMAP uploadUrl"}} {
		if f.raw == "" {
			return nil, fmt.Errorf("JMAP session missing %s", strings.TrimPrefix(f.what, "JMAP "))
		}
		// Templates carry {placeholders}; resolve and check the origin.
		ref, errParse := url.Parse(strings.NewReplacer("{", "%7B", "}", "%7D").Replace(f.raw))
		if errParse != nil {
			return nil, fmt.Errorf("%s: invalid URL", f.what)
		}
		resolved := base.ResolveReference(ref).String()
		if _, errCheck := requireHTTPS(resolved, f.what); errCheck != nil {
			return nil, errCheck
		}
		*f.dst = strings.NewReplacer("%7B", "{", "%7D", "}").Replace(resolved)
	}
	j.session = s
	return s, nil
}

// jmapMethodError is a JMAP method-level error.
type jmapMethodError struct {
	Type        string `json:"type"`
	Description string `json:"description"`
}

func (e *jmapMethodError) Error() string {
	if e.Description != "" {
		return "JMAP error " + e.Type + ": " + e.Description
	}
	return "JMAP error " + e.Type
}

// call sends method calls ([name, args, callId]) and returns the response
// arguments by call id.
func (j *jmapProvider) call(ctx context.Context, calls ...[]any) (map[string]json.RawMessage, error) {
	return j.callWith(ctx, nil, calls...)
}

// callWith is call with further capabilities in "using".
func (j *jmapProvider) callWith(ctx context.Context, using []string, calls ...[]any) (map[string]json.RawMessage, error) {
	s, err := j.ensureSession(ctx)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{"using": append([]string{jmapCore, jmapMail, jmapSubmission}, using...), "methodCalls": calls})
	if err != nil {
		return nil, err
	}
	data, err := j.do(ctx, http.MethodPost, s.apiURL, "application/json", body, "JMAP API")
	if err != nil {
		return nil, err
	}
	var resp struct {
		MethodResponses [][]json.RawMessage `json:"methodResponses"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, errors.New("JMAP API: bad response")
	}
	out := map[string]json.RawMessage{}
	for _, r := range resp.MethodResponses {
		if len(r) != 3 {
			continue
		}
		var name, id string
		if json.Unmarshal(r[0], &name) != nil || json.Unmarshal(r[2], &id) != nil {
			continue
		}
		if name == "error" {
			var e jmapMethodError
			_ = json.Unmarshal(r[1], &e)
			return nil, &e
		}
		// onSuccessUpdateEmail adds an implicit Email/set response with the
		// same call id; keep the first (the method's own) response.
		if _, seen := out[id]; !seen {
			out[id] = r[1]
		}
	}
	return out, nil
}

// get decodes the list of a */get response.
func decodeList[T any](raw json.RawMessage) ([]T, error) {
	var resp struct {
		List []T `json:"list"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, errors.New("JMAP: bad get response")
	}
	return resp.List, nil
}

// setResult checks a */set response for items the server refused.
func setResult(raw json.RawMessage) (map[string]struct{ ID string }, error) {
	var resp struct {
		Created      map[string]struct{ ID string } `json:"created"`
		NotCreated   map[string]jmapMethodError     `json:"notCreated"`
		NotUpdated   map[string]jmapMethodError     `json:"notUpdated"`
		NotDestroyed map[string]jmapMethodError     `json:"notDestroyed"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, errors.New("JMAP: bad set response")
	}
	for _, m := range []map[string]jmapMethodError{resp.NotCreated, resp.NotUpdated, resp.NotDestroyed} {
		for id, e := range m {
			return nil, fmt.Errorf("JMAP refused %s: %s", id, e.Error())
		}
	}
	return resp.Created, nil
}

func (j *jmapProvider) accountID(ctx context.Context) (string, error) {
	s, err := j.ensureSession(ctx)
	if err != nil {
		return "", err
	}
	return s.accountID, nil
}

func (j *jmapProvider) loadMailboxes(ctx context.Context) ([]jmapMailbox, error) {
	if j.mailboxes != nil {
		return j.mailboxes, nil
	}
	acc, err := j.accountID(ctx)
	if err != nil {
		return nil, err
	}
	res, err := j.call(ctx, []any{"Mailbox/get", map[string]any{"accountId": acc,
		"properties": []string{"id", "name", "role", "totalEmails", "unreadEmails"}}, "0"})
	if err != nil {
		return nil, err
	}
	list, err := decodeList[jmapMailbox](res["0"])
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []jmapMailbox{}
	}
	j.mailboxes = list
	return list, nil
}

func (j *jmapProvider) mailboxByRole(ctx context.Context, role string) (*jmapMailbox, error) {
	list, err := j.loadMailboxes(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if strings.EqualFold(list[i].Role, role) {
			return &list[i], nil
		}
	}
	return nil, fmt.Errorf("Mailbox with role %q not found", role)
}

// mailboxByNameOrID resolves a mailbox by id, then name, then role.
func (j *jmapProvider) mailboxByNameOrID(ctx context.Context, nameOrID string) (*jmapMailbox, error) {
	list, err := j.loadMailboxes(ctx)
	if err != nil {
		return nil, err
	}
	for _, match := range []func(m jmapMailbox) bool{
		func(m jmapMailbox) bool { return m.ID == nameOrID },
		func(m jmapMailbox) bool { return strings.EqualFold(m.Name, nameOrID) },
		func(m jmapMailbox) bool { return m.Role != "" && strings.EqualFold(m.Role, nameOrID) },
	} {
		for i := range list {
			if match(list[i]) {
				return &list[i], nil
			}
		}
	}
	return nil, fmt.Errorf("Mailbox %q not found", nameOrID)
}

func jmapAddr(a jmapAddress) string { return formatAddress(a.Name, a.Email) }

func jmapAddrs(list []jmapAddress) []string {
	var out []string
	for _, a := range list {
		if s := jmapAddr(a); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func firstJMAP(list []jmapAddress) string {
	if len(list) == 0 {
		return ""
	}
	return jmapAddr(list[0])
}

func (e *jmapEmail) summary() summary {
	return summary{ID: e.ID, ThreadID: e.ThreadID, From: firstJMAP(e.From), To: jmapAddrs(e.To), Subject: e.Subject,
		Snippet: e.Preview, Date: e.ReceivedAt, HasAttachments: e.HasAttachment}
}

func (e *jmapEmail) message() *message {
	m := &message{summary: e.summary(), Cc: jmapAddrs(e.Cc), Bcc: jmapAddrs(e.Bcc), ReplyTo: firstJMAP(e.ReplyTo)}
	if len(e.TextBody) > 0 {
		if v, ok := e.BodyValues[e.TextBody[0].PartID]; ok && v.Value != "" && strings.HasPrefix(strings.ToLower(e.TextBody[0].Type), "text/plain") {
			m.Body = v.Value
		}
	}
	if m.Body == "" && len(e.HTMLBody) > 0 {
		if v, ok := e.BodyValues[e.HTMLBody[0].PartID]; ok && v.Value != "" {
			m.Body, m.BodyIsHTML = v.Value, strings.HasPrefix(strings.ToLower(e.HTMLBody[0].Type), "text/html")
		}
	}
	if m.Body == "" && len(e.TextBody) > 0 {
		m.Body = e.BodyValues[e.TextBody[0].PartID].Value
	}
	if len(e.MessageID) > 0 {
		m.MessageID = "<" + e.MessageID[0] + ">"
	}
	var refs []string
	for _, r := range e.References {
		refs = append(refs, "<"+r+">")
	}
	m.References = strings.Join(refs, " ")
	for _, a := range e.Attachments {
		m.Attachments = append(m.Attachments, attachmentInfo{ID: a.BlobID, Filename: cmpOr(a.Name, "attachment"),
			MimeType: cmpOr(a.Type, "application/octet-stream"), Size: a.Size})
	}
	return m
}

// queryAndGet runs Email/query with filter and returns the emails.
func (j *jmapProvider) queryAndGet(ctx context.Context, filter map[string]any, limit int, props []string) ([]jmapEmail, error) {
	acc, err := j.accountID(ctx)
	if err != nil {
		return nil, err
	}
	res, err := j.call(ctx,
		[]any{"Email/query", map[string]any{"accountId": acc, "filter": filter,
			"sort": []any{map[string]any{"property": "receivedAt", "isAscending": false}}, "limit": limit}, "0"},
		[]any{"Email/get", map[string]any{"accountId": acc, "#ids": map[string]any{"resultOf": "0", "name": "Email/query", "path": "/ids"},
			"properties": props}, "1"},
	)
	if err != nil {
		return nil, err
	}
	var query struct {
		IDs []string `json:"ids"`
	}
	_ = json.Unmarshal(res["0"], &query)
	list, err := decodeList[jmapEmail](res["1"])
	if err != nil {
		return nil, err
	}
	// Keep the query's order.
	order := map[string]int{}
	for i, id := range query.IDs {
		order[id] = i
	}
	slices.SortStableFunc(list, func(a, b jmapEmail) int { return order[a.ID] - order[b.ID] })
	return list, nil
}

func (j *jmapProvider) withFolder(ctx context.Context, filter map[string]any, folder string) (map[string]any, error) {
	if folder == "" {
		return filter, nil
	}
	mbox, err := j.mailboxByNameOrID(ctx, folder)
	if err != nil {
		return nil, err
	}
	if len(filter) == 0 {
		return map[string]any{"inMailbox": mbox.ID}, nil
	}
	return map[string]any{"operator": "AND", "conditions": []any{filter, map[string]any{"inMailbox": mbox.ID}}}, nil
}

func summaries(list []jmapEmail) []summary {
	out := make([]summary, 0, len(list))
	for i := range list {
		out = append(out, list[i].summary())
	}
	return out
}

func (j *jmapProvider) search(ctx context.Context, query string, max int, folder string) ([]summary, error) {
	filter := map[string]any{}
	if q := strings.TrimSpace(query); q != "" && q != "*" {
		filter["text"] = q
	}
	filter, err := j.withFolder(ctx, filter, folder)
	if err != nil {
		return nil, err
	}
	list, err := j.queryAndGet(ctx, filter, max, jmapSummaryProps)
	if err != nil {
		return nil, err
	}
	return summaries(list), nil
}

func (j *jmapProvider) getEmails(ctx context.Context, ids []string, props []string, bodies bool) ([]jmapEmail, error) {
	acc, err := j.accountID(ctx)
	if err != nil {
		return nil, err
	}
	args := map[string]any{"accountId": acc, "ids": ids, "properties": props}
	if bodies {
		args["fetchTextBodyValues"] = true
		args["fetchHTMLBodyValues"] = true
	}
	res, err := j.call(ctx, []any{"Email/get", args, "0"})
	if err != nil {
		return nil, err
	}
	return decodeList[jmapEmail](res["0"])
}

func (j *jmapProvider) getEmail(ctx context.Context, id string, props []string, bodies bool) (*jmapEmail, error) {
	list, err := j.getEmails(ctx, []string{id}, props, bodies)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("Message %s not found", id)
	}
	return &list[0], nil
}

func (j *jmapProvider) read(ctx context.Context, id string) (*message, error) {
	e, err := j.getEmail(ctx, id, jmapMessageProps, true)
	if err != nil {
		return nil, err
	}
	return e.message(), nil
}

func (j *jmapProvider) readThread(ctx context.Context, id string) (*thread, error) {
	acc, err := j.accountID(ctx)
	if err != nil {
		return nil, err
	}
	res, err := j.call(ctx,
		[]any{"Thread/get", map[string]any{"accountId": acc, "ids": []string{id}}, "0"},
		[]any{"Email/get", map[string]any{"accountId": acc, "#ids": map[string]any{"resultOf": "0", "name": "Thread/get", "path": "/list/*/emailIds"},
			"properties": jmapMessageProps, "fetchTextBodyValues": true, "fetchHTMLBodyValues": true}, "1"},
	)
	if err != nil {
		return nil, err
	}
	threads, err := decodeList[struct {
		EmailIDs []string `json:"emailIds"`
	}](res["0"])
	if err != nil {
		return nil, err
	}
	if len(threads) == 0 {
		return nil, fmt.Errorf("Thread %s not found", id)
	}
	list, err := decodeList[jmapEmail](res["1"])
	if err != nil {
		return nil, err
	}
	t := &thread{ID: id}
	for i := range list {
		t.Messages = append(t.Messages, list[i].message())
	}
	if len(t.Messages) > 0 {
		t.Subject = t.Messages[0].Subject
	}
	return t, nil
}

func (j *jmapProvider) since(ctx context.Context, t time.Time, folder string, max int) ([]summary, error) {
	filter, err := j.withFolder(ctx, map[string]any{"after": t.UTC().Format(time.RFC3339)}, folder)
	if err != nil {
		return nil, err
	}
	list, err := j.queryAndGet(ctx, filter, max, jmapSummaryProps)
	if err != nil {
		return nil, err
	}
	return summaries(list), nil
}

func (j *jmapProvider) inboxSummary(ctx context.Context) (int, int, []summary, error) {
	inbox, err := j.mailboxByRole(ctx, "inbox")
	if err != nil {
		return 0, 0, nil, nil
	}
	list, err := j.queryAndGet(ctx, map[string]any{"inMailbox": inbox.ID}, 5, jmapSummaryProps)
	if err != nil {
		return 0, 0, nil, err
	}
	return inbox.TotalEmails, inbox.UnreadEmails, summaries(list), nil
}

func (j *jmapProvider) countUnread(ctx context.Context) ([]unreadCount, error) {
	list, err := j.loadMailboxes(ctx)
	if err != nil {
		return nil, err
	}
	var out []unreadCount
	for _, m := range list {
		if m.UnreadEmails > 0 {
			out = append(out, unreadCount{Name: m.Name, Unread: m.UnreadEmails})
		}
	}
	slices.SortStableFunc(out, func(a, b unreadCount) int { return b.Unread - a.Unread })
	return out, nil
}

func (j *jmapProvider) headerValues(ctx context.Context, id, name string) (string, []string, error) {
	prop := "header:" + name + ":asText:all"
	acc, err := j.accountID(ctx)
	if err != nil {
		return "", nil, err
	}
	res, err := j.call(ctx, []any{"Email/get", map[string]any{"accountId": acc, "ids": []string{id}, "properties": []string{"id", "from", prop}}, "0"})
	if err != nil {
		return "", nil, err
	}
	list, err := decodeList[map[string]json.RawMessage](res["0"])
	if err != nil {
		return "", nil, err
	}
	if len(list) == 0 {
		return "", nil, fmt.Errorf("Message %s not found", id)
	}
	var from []jmapAddress
	_ = json.Unmarshal(list[0]["from"], &from)
	var values []string
	_ = json.Unmarshal(list[0][prop], &values)
	return firstJMAP(from), values, nil
}

func (j *jmapProvider) download(ctx context.Context, blobID, name, mimeType string) ([]byte, error) {
	s, err := j.ensureSession(ctx)
	if err != nil {
		return nil, err
	}
	u := strings.NewReplacer("{accountId}", url.PathEscape(s.accountID), "{blobId}", url.PathEscape(blobID),
		"{name}", url.PathEscape(name), "{type}", url.QueryEscape(mimeType)).Replace(s.downloadURL)
	if _, err := requireHTTPS(u, "JMAP download URL"); err != nil {
		return nil, err
	}
	return j.do(ctx, http.MethodGet, u, "", nil, "JMAP download")
}

func (j *jmapProvider) attachment(ctx context.Context, messageID, attachmentID string) (*file, error) {
	msg, err := j.read(ctx, messageID)
	if err != nil {
		return nil, err
	}
	var found *attachmentInfo
	for i, a := range msg.Attachments {
		if a.ID == attachmentID || (found == nil && a.Filename == attachmentID) {
			found = &msg.Attachments[i]
			if a.ID == attachmentID {
				break
			}
		}
	}
	if found == nil {
		return nil, fmt.Errorf("Attachment %s not found", attachmentID)
	}
	data, err := j.download(ctx, found.ID, found.Filename, found.MimeType)
	if err != nil {
		return nil, err
	}
	return &file{Filename: found.Filename, MimeType: found.MimeType, Data: data}, nil
}

func (j *jmapProvider) export(ctx context.Context, id string) (*file, error) {
	e, err := j.getEmail(ctx, id, []string{"id", "blobId"}, false)
	if err != nil {
		return nil, err
	}
	if e.BlobID == "" {
		return nil, fmt.Errorf("Message %s has no blobId", id)
	}
	data, err := j.download(ctx, e.BlobID, id+".eml", "message/rfc822")
	if err != nil {
		return nil, err
	}
	return &file{Filename: id + ".eml", MimeType: "message/rfc822", Data: data}, nil
}

func (j *jmapProvider) loadIdentities(ctx context.Context) ([]jmapIdentity, error) {
	if j.identities != nil {
		return j.identities, nil
	}
	acc, err := j.accountID(ctx)
	if err != nil {
		return nil, err
	}
	res, err := j.call(ctx, []any{"Identity/get", map[string]any{"accountId": acc}, "0"})
	if err != nil {
		return nil, err
	}
	list, err := decodeList[jmapIdentity](res["0"])
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []jmapIdentity{}
	}
	j.identities = list
	return list, nil
}

// resolveIdentity finds the identity to send as: from, or the account's
// address. A server only accepts a submission whose From matches one of
// the account's identities.
func (j *jmapProvider) resolveIdentity(ctx context.Context, from string) (jmapIdentity, error) {
	list, err := j.loadIdentities(ctx)
	if err != nil {
		return jmapIdentity{}, err
	}
	address := extractAddress(cmpOr(from, j.acc.Email))
	for _, i := range list {
		if strings.EqualFold(i.Email, address) {
			return i, nil
		}
	}
	if from == "" && len(list) > 0 {
		return list[0], nil
	}
	var known []string
	for _, i := range list {
		known = append(known, strings.ToLower(i.Email))
	}
	return jmapIdentity{}, fmt.Errorf("Cannot send as %q. Identities on this account: %s.", address, cmpOr(strings.Join(known, ", "), "none"))
}

func jmapAddressList(list []string) []jmapAddress {
	out := []jmapAddress{}
	for _, raw := range list {
		raw = stripCRLF(raw)
		if a, err := mail.ParseAddress(raw); err == nil {
			out = append(out, jmapAddress{Name: a.Name, Email: a.Address})
		} else if bare := extractAddress(raw); bare != "" {
			out = append(out, jmapAddress{Email: bare})
		}
	}
	return out
}

func messageIDList(header string) []string {
	var out []string
	for _, f := range strings.Fields(header) {
		if id := strings.Trim(f, "<>"); id != "" {
			out = append(out, id)
		}
	}
	return out
}

func (j *jmapProvider) upload(ctx context.Context, a attachment) (string, error) {
	s, err := j.ensureSession(ctx)
	if err != nil {
		return "", err
	}
	u := strings.ReplaceAll(s.uploadURL, "{accountId}", url.PathEscape(s.accountID))
	if _, err := requireHTTPS(u, "JMAP upload URL"); err != nil {
		return "", err
	}
	data, err := j.do(ctx, http.MethodPost, u, a.MimeType, a.Data, "JMAP upload")
	if err != nil {
		return "", err
	}
	var resp struct {
		BlobID string `json:"blobId"`
	}
	if json.Unmarshal(data, &resp) != nil || resp.BlobID == "" {
		return "", errors.New("JMAP upload response missing blobId")
	}
	return resp.BlobID, nil
}

// emailObject builds the Email/set create object of m.
func (j *jmapProvider) emailObject(ctx context.Context, m outgoing, identity jmapIdentity, mailboxID string) (map[string]any, error) {
	from := jmapAddress{Name: identity.Name, Email: identity.Email}
	if a, err := mail.ParseAddress(stripCRLF(m.From)); err == nil && a.Name != "" {
		from.Name = a.Name
	}
	bodyType := "text/plain"
	if m.HTML {
		bodyType = "text/html"
	}
	email := map[string]any{
		"mailboxIds": map[string]bool{mailboxID: true},
		"keywords":   map[string]bool{"$draft": true, "$seen": true},
		"from":       []jmapAddress{from},
		"to":         jmapAddressList(m.To),
		"subject":    stripCRLF(m.Subject),
		"bodyValues": map[string]any{"body": map[string]string{"value": m.Body}},
	}
	part := []map[string]string{{"partId": "body", "type": bodyType}}
	if m.HTML {
		email["htmlBody"] = part
	} else {
		email["textBody"] = part
	}
	if len(m.Cc) > 0 {
		email["cc"] = jmapAddressList(m.Cc)
	}
	if len(m.Bcc) > 0 {
		email["bcc"] = jmapAddressList(m.Bcc)
	}
	if ids := messageIDList(m.InReplyTo); len(ids) > 0 {
		email["inReplyTo"] = ids
	}
	if ids := messageIDList(m.References); len(ids) > 0 {
		email["references"] = ids
	}
	var attachments []map[string]any
	for _, a := range m.Attachments {
		blobID, err := j.upload(ctx, a)
		if err != nil {
			return nil, err
		}
		attachments = append(attachments, map[string]any{"blobId": blobID, "type": a.MimeType, "name": stripCRLF(a.Filename),
			"disposition": "attachment", "size": len(a.Data)})
	}
	if attachments != nil {
		email["attachments"] = attachments
	}
	return email, nil
}

// afterSend moves a submitted email from Drafts to Sent and clears $draft.
func (j *jmapProvider) afterSend(ctx context.Context, drafts string) map[string]any {
	update := map[string]any{"keywords/$draft": nil}
	if sent, err := j.mailboxByRole(ctx, "sent"); err == nil {
		update["mailboxIds/"+drafts] = nil
		update["mailboxIds/"+sent.ID] = true
	}
	return update
}

func (j *jmapProvider) send(ctx context.Context, m outgoing) (string, error) {
	acc, err := j.accountID(ctx)
	if err != nil {
		return "", err
	}
	identity, err := j.resolveIdentity(ctx, m.From)
	if err != nil {
		return "", err
	}
	drafts, err := j.mailboxByRole(ctx, "drafts")
	if err != nil {
		return "", err
	}
	email, err := j.emailObject(ctx, m, identity, drafts.ID)
	if err != nil {
		return "", err
	}
	res, err := j.call(ctx,
		[]any{"Email/set", map[string]any{"accountId": acc, "create": map[string]any{"draft0": email}}, "0"},
		[]any{"EmailSubmission/set", map[string]any{"accountId": acc,
			"create":               map[string]any{"sub0": map[string]any{"emailId": "#draft0", "identityId": identity.ID}},
			"onSuccessUpdateEmail": map[string]any{"#sub0": j.afterSend(ctx, drafts.ID)}}, "1"},
	)
	if err != nil {
		return "", err
	}
	created, err := setResult(res["0"])
	if err != nil {
		return "", err
	}
	if _, err := setResult(res["1"]); err != nil {
		return "", err
	}
	return created["draft0"].ID, nil
}

func (j *jmapProvider) createDraft(ctx context.Context, m outgoing) (string, error) {
	acc, err := j.accountID(ctx)
	if err != nil {
		return "", err
	}
	identity, err := j.resolveIdentity(ctx, m.From)
	if err != nil {
		return "", err
	}
	drafts, err := j.mailboxByRole(ctx, "drafts")
	if err != nil {
		return "", err
	}
	email, err := j.emailObject(ctx, m, identity, drafts.ID)
	if err != nil {
		return "", err
	}
	res, err := j.call(ctx, []any{"Email/set", map[string]any{"accountId": acc, "create": map[string]any{"draft0": email}}, "0"})
	if err != nil {
		return "", err
	}
	created, err := setResult(res["0"])
	if err != nil {
		return "", err
	}
	return created["draft0"].ID, nil
}

// checkDraft refuses messages without $draft: otherwise any received
// message could be relayed or deleted as if it were a draft.
func (j *jmapProvider) checkDraft(ctx context.Context, id string) (*jmapEmail, error) {
	e, err := j.getEmail(ctx, id, []string{"id", "keywords", "from", "mailboxIds"}, false)
	if err != nil {
		return nil, fmt.Errorf("Draft %s not found", id)
	}
	if !e.Keywords["$draft"] {
		return nil, fmt.Errorf("%s is not a draft; only drafts can be used here.", id)
	}
	return e, nil
}

func (j *jmapProvider) replaceDraft(ctx context.Context, draftID string, m outgoing) (string, error) {
	if _, err := j.checkDraft(ctx, draftID); err != nil {
		return "", err
	}
	// Destroy the original only once the replacement exists: JMAP applies
	// the create and destroy of one Email/set independently.
	id, err := j.createDraft(ctx, m)
	if err != nil {
		return "", err
	}
	if err := j.destroyEmail(ctx, draftID); err != nil {
		return "", fmt.Errorf("saved the new draft %s but could not delete draft %s: %w", id, draftID, err)
	}
	return id, nil
}

func (j *jmapProvider) deleteDraft(ctx context.Context, id string) error {
	if _, err := j.checkDraft(ctx, id); err != nil {
		return err
	}
	return j.destroyEmail(ctx, id)
}

func (j *jmapProvider) destroyEmail(ctx context.Context, id string) error {
	acc, err := j.accountID(ctx)
	if err != nil {
		return err
	}
	res, err := j.call(ctx, []any{"Email/set", map[string]any{"accountId": acc, "destroy": []string{id}}, "0"})
	if err != nil {
		return err
	}
	_, err = setResult(res["0"])
	return err
}

func (j *jmapProvider) listDrafts(ctx context.Context, max int) ([]draftSummary, error) {
	drafts, err := j.mailboxByRole(ctx, "drafts")
	if err != nil {
		return nil, err
	}
	list, err := j.queryAndGet(ctx, map[string]any{"inMailbox": drafts.ID}, max, []string{"id", "subject", "to", "preview", "receivedAt"})
	if err != nil {
		return nil, err
	}
	out := make([]draftSummary, 0, len(list))
	for _, e := range list {
		out = append(out, draftSummary{ID: e.ID, Subject: e.Subject, To: jmapAddrs(e.To), UpdatedAt: e.ReceivedAt})
	}
	return out, nil
}

func (j *jmapProvider) draftRecipients(ctx context.Context, id string) ([]string, error) {
	e, err := j.getEmail(ctx, id, []string{"id", "to", "cc", "bcc"}, false)
	if err != nil {
		return nil, fmt.Errorf("Draft %s not found", id)
	}
	return slices.Concat(jmapAddrs(e.To), jmapAddrs(e.Cc), jmapAddrs(e.Bcc)), nil
}

func (j *jmapProvider) sendDraft(ctx context.Context, id string) (string, error) {
	draft, err := j.checkDraft(ctx, id)
	if err != nil {
		return "", err
	}
	acc, err := j.accountID(ctx)
	if err != nil {
		return "", err
	}
	identity, err := j.resolveIdentity(ctx, firstJMAP(draft.From))
	if err != nil {
		return "", err
	}
	update := map[string]any{"keywords/$draft": nil}
	if drafts, errDrafts := j.mailboxByRole(ctx, "drafts"); errDrafts == nil && draft.MailboxIDs[drafts.ID] {
		update = j.afterSend(ctx, drafts.ID)
	}
	res, err := j.call(ctx, []any{"EmailSubmission/set", map[string]any{"accountId": acc,
		"create":               map[string]any{"sub0": map[string]any{"emailId": id, "identityId": identity.ID}},
		"onSuccessUpdateEmail": map[string]any{"#sub0": update}}, "0"})
	if err != nil {
		return "", err
	}
	created, err := setResult(res["0"])
	if err != nil {
		return "", err
	}
	if _, ok := created["sub0"]; !ok {
		return "", fmt.Errorf("Failed to submit draft %s", id)
	}
	return id, nil
}

func (j *jmapProvider) sendAs(ctx context.Context) ([]string, error) {
	list, err := j.loadIdentities(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, i := range list {
		line := formatAddress(i.Name, i.Email)
		if strings.EqualFold(i.Email, j.acc.Email) {
			line += " (primary)"
		}
		out = append(out, line)
	}
	return out, nil
}

// corresponded reports whether any message was from or to address. The
// filters are "contains" matches, so candidates are checked exactly.
func (j *jmapProvider) corresponded(ctx context.Context, address string) (bool, error) {
	list, err := j.queryAndGet(ctx, map[string]any{"operator": "OR", "conditions": []any{map[string]any{"from": address}, map[string]any{"to": address}}},
		correspondenceLimit, []string{"id", "from", "to", "cc", "bcc"})
	if err != nil {
		return false, err
	}
	needle := extractAddress(address)
	for _, e := range list {
		for _, a := range slices.Concat(e.From, e.To, e.Cc, e.Bcc) {
			if strings.EqualFold(a.Email, needle) {
				return true, nil
			}
		}
	}
	return false, nil
}

func (j *jmapProvider) update(ctx context.Context, ids []string, patch map[string]any) error {
	acc, err := j.accountID(ctx)
	if err != nil {
		return err
	}
	update := map[string]any{}
	for _, id := range ids {
		update[id] = patch
	}
	res, err := j.call(ctx, []any{"Email/set", map[string]any{"accountId": acc, "update": update}, "0"})
	if err != nil {
		return err
	}
	_, err = setResult(res["0"])
	return err
}

func (j *jmapProvider) trash(ctx context.Context, ids []string) error {
	trash, err := j.mailboxByRole(ctx, "trash")
	if err != nil {
		return err
	}
	return j.update(ctx, ids, map[string]any{"mailboxIds": map[string]bool{trash.ID: true}})
}

// modify adds and removes mailboxes (by id, name or role) and keywords.
// UNREAD and STARRED map to $seen (inverted) and $flagged, names starting
// with $ are keywords.
func (j *jmapProvider) modify(ctx context.Context, ids []string, add, remove []string) error {
	patch := map[string]any{}
	apply := func(name string, adding bool) error {
		name = strings.TrimSpace(name)
		keyword, invert := "", false
		switch lower := strings.ToLower(name); {
		case lower == "unread":
			keyword, invert = "$seen", true
		case lower == "starred":
			keyword = "$flagged"
		case strings.HasPrefix(name, "$"):
			keyword = lower
		}
		set := adding != invert
		if keyword != "" {
			patch["keywords/"+keyword] = trueOrNil(set)
			return nil
		}
		mbox, err := j.mailboxByNameOrID(ctx, name)
		if err != nil {
			return err
		}
		patch["mailboxIds/"+mbox.ID] = trueOrNil(set)
		return nil
	}
	for _, name := range add {
		if err := apply(name, true); err != nil {
			return err
		}
	}
	for _, name := range remove {
		if err := apply(name, false); err != nil {
			return err
		}
	}
	if len(patch) == 0 {
		return nil
	}
	return j.update(ctx, ids, patch)
}

func trueOrNil(v bool) any {
	if v {
		return true
	}
	return nil
}

func (j *jmapProvider) markRead(ctx context.Context, id string, read bool) error {
	return j.update(ctx, []string{id}, map[string]any{"keywords/$seen": trueOrNil(read)})
}

func (j *jmapProvider) star(ctx context.Context, id string, starred bool) error {
	return j.update(ctx, []string{id}, map[string]any{"keywords/$flagged": trueOrNil(starred)})
}

func (j *jmapProvider) archive(ctx context.Context, id string) error {
	inbox, err := j.mailboxByRole(ctx, "inbox")
	if err != nil {
		return err
	}
	patch := map[string]any{"mailboxIds/" + inbox.ID: nil}
	if archive, errArchive := j.mailboxByRole(ctx, "archive"); errArchive == nil {
		patch["mailboxIds/"+archive.ID] = true
	}
	return j.update(ctx, []string{id}, patch)
}

func (j *jmapProvider) listLabels(ctx context.Context) ([]label, error) {
	list, err := j.loadMailboxes(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]label, 0, len(list))
	for _, m := range list {
		out = append(out, label{ID: m.ID, Name: m.Name, System: m.Role != ""})
	}
	return out, nil
}

func (j *jmapProvider) createLabel(ctx context.Context, name string) (label, error) {
	acc, err := j.accountID(ctx)
	if err != nil {
		return label{}, err
	}
	res, err := j.call(ctx, []any{"Mailbox/set", map[string]any{"accountId": acc, "create": map[string]any{"mbox0": map[string]any{"name": name}}}, "0"})
	if err != nil {
		return label{}, err
	}
	created, err := setResult(res["0"])
	if err != nil {
		return label{}, err
	}
	j.mailboxes = nil
	return label{ID: created["mbox0"].ID, Name: name}, nil
}

func (j *jmapProvider) deleteLabel(ctx context.Context, id string) error {
	acc, err := j.accountID(ctx)
	if err != nil {
		return err
	}
	res, err := j.call(ctx, []any{"Mailbox/set", map[string]any{"accountId": acc, "destroy": []string{id}}, "0"})
	if err != nil {
		return err
	}
	j.mailboxes = nil
	_, err = setResult(res["0"])
	return err
}
