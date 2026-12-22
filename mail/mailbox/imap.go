package mailbox

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/textproto"
)

func init() {
	// Decode encoded words in envelopes in every charset go-message knows.
	imap.CharsetReader = charset.Reader
}

// connectTimeout bounds dialing, the TLS handshake and the login, the
// credential acquisition of a call. Later commands run without a deadline
// until the call's context ends.
const connectTimeout = 30 * time.Second

// clientSideScanLimit caps the messages a non-ASCII search scans itself.
const clientSideScanLimit = 1000

// correspondenceLimit caps the messages checked for a known recipient.
const correspondenceLimit = 50

// imapProvider is an IMAP mailbox with SMTP for sending. It connects on
// first use and keeps the connection for the rest of the tool call.
type imapProvider struct {
	acc     *Account
	tlsCfg  *tls.Config
	smtpTLS *tls.Config
	now     func() time.Time

	c        *client.Client
	stop     func()
	selected string
	writable bool
	status   *imap.MailboxStatus
	special  map[string]string
}

func newIMAPProvider(acc *Account, opts *Options) *imapProvider {
	return &imapProvider{acc: acc, tlsCfg: opts.IMAPTLSConfig, smtpTLS: opts.SMTPTLSConfig, now: opts.now}
}

func (p *imapProvider) kind() string          { return "imap" }
func (p *imapProvider) supportsThreads() bool { return false }

// dialTLS connects to host:port with TLS, bounded by connectTimeout. The
// connection is closed when ctx ends.
func dialTLS(ctx context.Context, host string, port int, base *tls.Config) (*tls.Conn, func(), error) {
	dialer := net.Dialer{Timeout: connectTimeout}
	raw, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, nil, err
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if base != nil {
		cfg = base.Clone()
	}
	if cfg.ServerName == "" {
		cfg.ServerName = host
	}
	conn := tls.Client(raw, cfg)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	closeConn := func() { stop(); _ = conn.Close() }
	_ = conn.SetDeadline(time.Now().Add(connectTimeout))
	if err := conn.HandshakeContext(ctx); err != nil {
		closeConn()
		return nil, nil, err
	}
	return conn, closeConn, nil
}

func (p *imapProvider) conn(ctx context.Context) (*client.Client, error) {
	if p.c != nil {
		return p.c, nil
	}
	conn, closeConn, err := dialTLS(ctx, p.acc.Host, p.acc.Port, p.tlsCfg)
	if err != nil {
		return nil, wrapCtx(ctx, "imap connect", err)
	}
	c, err := client.New(conn)
	if err != nil {
		closeConn()
		return nil, wrapCtx(ctx, "imap greeting", err)
	}
	c.ErrorLog = discardLogger{}
	if err := c.Login(p.acc.username(), p.acc.Password); err != nil {
		closeConn()
		return nil, wrapCtx(ctx, "imap login", err)
	}
	_ = conn.SetDeadline(time.Time{})
	p.c, p.stop = c, closeConn
	return c, nil
}

func (p *imapProvider) close() {
	if p.c == nil {
		return
	}
	done := make(chan struct{})
	go func() { _ = p.c.Logout(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
	p.stop()
	p.c = nil
}

// wrapCtx prefers the context error when ctx ended, since the closed
// connection only yields an opaque I/O error.
func wrapCtx(ctx context.Context, op string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%s: %w", op, ctxErr)
	}
	return fmt.Errorf("%s: %w", op, err)
}

type discardLogger struct{}

func (discardLogger) Printf(string, ...any) {}
func (discardLogger) Println(...any)        {}

// selectFolder opens folder, read-write when write is set.
func (p *imapProvider) selectFolder(ctx context.Context, folder string, write bool) (*client.Client, error) {
	c, err := p.conn(ctx)
	if err != nil {
		return nil, err
	}
	if p.selected == folder && (p.writable || !write) {
		return c, nil
	}
	status, err := c.Select(folder, !write)
	if err != nil {
		p.selected = ""
		return nil, wrapCtx(ctx, "imap select "+folder, err)
	}
	p.selected, p.writable, p.status = folder, write, status
	return c, nil
}

// parseIMAPID splits "folder:uid"; a bare uid lives in INBOX.
func parseIMAPID(raw string) (string, uint32, error) {
	folder, uidText := "INBOX", raw
	if i := strings.LastIndexByte(raw, ':'); i > 0 {
		folder, uidText = raw[:i], raw[i+1:]
	}
	uid, err := strconv.ParseUint(strings.TrimSpace(uidText), 10, 32)
	if err != nil || uid == 0 {
		return "", 0, fmt.Errorf("Invalid IMAP message id: %q", raw)
	}
	return folder, uint32(uid), nil
}

func imapID(folder string, uid uint32) string {
	return folder + ":" + strconv.FormatUint(uint64(uid), 10)
}

func uidSet(uids ...uint32) *imap.SeqSet {
	set := new(imap.SeqSet)
	set.AddNum(uids...)
	return set
}

// fetch runs UID FETCH and returns the messages by UID.
func (p *imapProvider) fetch(ctx context.Context, c *client.Client, uids []uint32, items []imap.FetchItem) (map[uint32]*imap.Message, error) {
	out := map[uint32]*imap.Message{}
	if len(uids) == 0 {
		return out, nil
	}
	ch := make(chan *imap.Message, 16)
	done := make(chan error, 1)
	go func() { done <- c.UidFetch(uidSet(uids...), append([]imap.FetchItem{imap.FetchUid}, items...), ch) }()
	for m := range ch {
		if m.Uid != 0 {
			out[m.Uid] = m
		}
	}
	if err := <-done; err != nil {
		return nil, wrapCtx(ctx, "imap fetch", err)
	}
	return out, nil
}

func (p *imapProvider) fetchOne(ctx context.Context, c *client.Client, uid uint32, id string, items ...imap.FetchItem) (*imap.Message, error) {
	msgs, err := p.fetch(ctx, c, []uint32{uid}, items)
	if err != nil {
		return nil, err
	}
	m, ok := msgs[uid]
	if !ok {
		return nil, fmt.Errorf("Message %s not found", id)
	}
	return m, nil
}

func addressOf(a *imap.Address) string {
	if a == nil || a.MailboxName == "" {
		return ""
	}
	address := a.MailboxName
	if a.HostName != "" {
		address += "@" + a.HostName
	}
	return formatAddress(a.PersonalName, address)
}

func addressesOf(list []*imap.Address) []string {
	var out []string
	for _, a := range list {
		if s := addressOf(a); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func firstAddress(list []*imap.Address) string {
	if len(list) == 0 {
		return ""
	}
	return addressOf(list[0])
}

var summaryItems = []imap.FetchItem{imap.FetchEnvelope, imap.FetchBodyStructure, imap.FetchInternalDate}

func (p *imapProvider) summaries(ctx context.Context, c *client.Client, folder string, uids []uint32) ([]summary, error) {
	msgs, err := p.fetch(ctx, c, uids, summaryItems)
	if err != nil {
		return nil, err
	}
	out := make([]summary, 0, len(uids))
	for _, uid := range uids {
		m, ok := msgs[uid]
		if !ok {
			continue
		}
		s := summary{ID: imapID(folder, uid), HasAttachments: m.BodyStructure != nil && len(m.BodyStructure.Parts) > 0}
		if env := m.Envelope; env != nil {
			s.From, s.To, s.Subject, s.Date = firstAddress(env.From), addressesOf(env.To), env.Subject, isoTime(env.Date)
		}
		out = append(out, s)
	}
	return out, nil
}

// recentUIDs returns the UIDs of the newest max messages of the selected
// folder, newest first.
func (p *imapProvider) recentUIDs(ctx context.Context, c *client.Client, max int) ([]uint32, error) {
	total := p.status.Messages
	if total == 0 || max <= 0 {
		return nil, nil
	}
	start := uint32(1)
	if int(total) > max {
		start = total - uint32(max) + 1
	}
	set := new(imap.SeqSet)
	set.AddRange(start, total)
	ch := make(chan *imap.Message, 16)
	done := make(chan error, 1)
	go func() { done <- c.Fetch(set, []imap.FetchItem{imap.FetchUid}, ch) }()
	var uids []uint32
	for m := range ch {
		uids = append(uids, m.Uid)
	}
	if err := <-done; err != nil {
		return nil, wrapCtx(ctx, "imap fetch", err)
	}
	slices.Sort(uids)
	slices.Reverse(uids)
	return uids, nil
}

func (p *imapProvider) search(ctx context.Context, query string, max int, folder string) ([]summary, error) {
	if folder == "" {
		folder = "INBOX"
	}
	c, err := p.selectFolder(ctx, folder, false)
	if err != nil {
		return nil, err
	}
	var uids []uint32
	trimmed := strings.TrimSpace(query)
	if trimmed == "" || trimmed == "*" {
		if uids, err = p.recentUIDs(ctx, c, max); err != nil {
			return nil, err
		}
	} else {
		subject := imap.NewSearchCriteria()
		subject.Header.Add("Subject", trimmed)
		body := imap.NewSearchCriteria()
		body.Body = []string{trimmed}
		criteria := imap.NewSearchCriteria()
		criteria.Or = [][2]*imap.SearchCriteria{{subject, body}}
		if uids, err = c.UidSearch(criteria); err != nil {
			return nil, wrapCtx(ctx, "imap search", err)
		}
		// Many servers match non-ASCII queries against the raw encoded
		// Subject header and leave the body unindexed; fall back to a bounded
		// scan of the decoded envelopes.
		if len(uids) == 0 && !isASCII(trimmed) {
			if uids, err = p.envelopeScan(ctx, c, trimmed, max); err != nil {
				return nil, err
			}
		}
		slices.Sort(uids)
		if len(uids) > max {
			uids = uids[len(uids)-max:]
		}
		slices.Reverse(uids)
	}
	return p.summaries(ctx, c, folder, uids)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > 0x7f {
			return false
		}
	}
	return true
}

func (p *imapProvider) envelopeScan(ctx context.Context, c *client.Client, query string, max int) ([]uint32, error) {
	uids, err := p.recentUIDs(ctx, c, clientSideScanLimit)
	if err != nil {
		return nil, err
	}
	msgs, err := p.fetch(ctx, c, uids, []imap.FetchItem{imap.FetchEnvelope})
	if err != nil {
		return nil, err
	}
	needle := strings.ToLower(query)
	var out []uint32
	for _, uid := range uids {
		m, ok := msgs[uid]
		if !ok || m.Envelope == nil {
			continue
		}
		from := ""
		if len(m.Envelope.From) > 0 && m.Envelope.From[0] != nil {
			a := m.Envelope.From[0]
			from = a.PersonalName + " " + a.Address()
		}
		if strings.Contains(strings.ToLower(m.Envelope.Subject), needle) || strings.Contains(strings.ToLower(from), needle) {
			out = append(out, uid)
			if len(out) >= max {
				break
			}
		}
	}
	return out, nil
}

// bodyPart is a part of a message's body structure.
type bodyPart struct {
	path []int
	bs   *imap.BodyStructure
}

func partPath(path []int) string {
	parts := make([]string, len(path))
	for i, n := range path {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ".")
}

func mimeTypeOf(bs *imap.BodyStructure) string {
	return strings.ToLower(bs.MIMEType + "/" + bs.MIMESubType)
}

func filenameOf(bs *imap.BodyStructure) string {
	if name, err := bs.Filename(); err == nil && name != "" {
		return name
	}
	return decodeHeader(bs.Params["name"])
}

// walkParts lists the leaf parts, not looking into attached messages.
func walkParts(bs *imap.BodyStructure) []bodyPart {
	var out []bodyPart
	if bs == nil {
		return nil
	}
	bs.Walk(func(path []int, part *imap.BodyStructure) bool {
		if strings.EqualFold(part.MIMEType, "multipart") {
			return true
		}
		out = append(out, bodyPart{path: append([]int(nil), path...), bs: part})
		return !strings.EqualFold(part.MIMEType, "message")
	})
	return out
}

func isAttachmentPart(p bodyPart) bool {
	return strings.EqualFold(p.bs.Disposition, "attachment") || filenameOf(p.bs) != ""
}

// readablePart returns the first text/plain part, else the first text/html
// part, that is not an attachment.
func readablePart(bs *imap.BodyStructure) (bodyPart, bool, bool) {
	parts := walkParts(bs)
	for _, want := range []string{"text/plain", "text/html"} {
		for _, p := range parts {
			if mimeTypeOf(p.bs) == want && !strings.EqualFold(p.bs.Disposition, "attachment") {
				return p, want == "text/html", true
			}
		}
	}
	return bodyPart{}, false, false
}

func attachmentInfos(bs *imap.BodyStructure) []attachmentInfo {
	var out []attachmentInfo
	for _, p := range walkParts(bs) {
		if !isAttachmentPart(p) {
			continue
		}
		mimeType := mimeTypeOf(p.bs)
		if mimeType == "/" {
			mimeType = "application/octet-stream"
		}
		out = append(out, attachmentInfo{ID: partPath(p.path), Filename: filenameOf(p.bs), MimeType: mimeType, Size: int64(p.bs.Size)})
	}
	return out
}

func sectionOf(path []int) *imap.BodySectionName {
	return &imap.BodySectionName{BodyPartName: imap.BodyPartName{Path: path}, Peek: true}
}

func headerSection(fields ...string) *imap.BodySectionName {
	return &imap.BodySectionName{BodyPartName: imap.BodyPartName{Specifier: imap.HeaderSpecifier, Fields: fields}, Peek: true}
}

// partData fetches one body part, decoded.
func (p *imapProvider) partData(ctx context.Context, c *client.Client, uid uint32, id string, part bodyPart, text bool) ([]byte, error) {
	section := sectionOf(part.path)
	m, err := p.fetchOne(ctx, c, uid, id, section.FetchItem())
	if err != nil {
		return nil, err
	}
	lit := m.GetBody(section)
	if lit == nil {
		return nil, fmt.Errorf("Message %s has no part %s", id, partPath(part.path))
	}
	raw, err := io.ReadAll(lit)
	if err != nil {
		return nil, err
	}
	return decodePart(raw, part.bs.Encoding, part.bs.Params["charset"], text), nil
}

func headerValue(m *imap.Message, section *imap.BodySectionName, name string) []string {
	lit := m.GetBody(section)
	if lit == nil {
		return nil
	}
	raw, err := io.ReadAll(lit)
	if err != nil {
		return nil
	}
	h, err := textproto.ReadHeader(bufioReader(raw))
	if err != nil {
		return nil
	}
	return h.Values(name)
}

func (p *imapProvider) read(ctx context.Context, id string) (*message, error) {
	folder, uid, err := parseIMAPID(id)
	if err != nil {
		return nil, err
	}
	c, err := p.selectFolder(ctx, folder, false)
	if err != nil {
		return nil, err
	}
	refs := headerSection("References")
	m, err := p.fetchOne(ctx, c, uid, id, imap.FetchEnvelope, imap.FetchBodyStructure, refs.FetchItem())
	if err != nil {
		return nil, err
	}
	msg := &message{summary: summary{ID: imapID(folder, uid)}}
	if env := m.Envelope; env != nil {
		msg.From, msg.To, msg.Cc, msg.Subject = firstAddress(env.From), addressesOf(env.To), addressesOf(env.Cc), env.Subject
		msg.ReplyTo, msg.Date, msg.MessageID = firstAddress(env.ReplyTo), isoTime(env.Date), env.MessageId
	}
	if values := headerValue(m, refs, "References"); len(values) > 0 {
		msg.References = strings.Join(strings.Fields(decodeHeader(values[0])), " ")
	}
	if bs := m.BodyStructure; bs != nil {
		msg.HasAttachments = len(bs.Parts) > 0
		msg.Attachments = attachmentInfos(bs)
		if part, isHTML, ok := readablePart(bs); ok {
			data, errPart := p.partData(ctx, c, uid, id, part, true)
			if errPart != nil {
				return nil, errPart
			}
			msg.Body, msg.BodyIsHTML = string(data), isHTML
		}
	}
	msg.Snippet = string([]rune(msg.Body)[:min(100, len([]rune(msg.Body)))])
	return msg, nil
}

func (p *imapProvider) readThread(context.Context, string) (*thread, error) {
	return nil, errors.New("IMAP accounts don't support threads.")
}

func (p *imapProvider) since(ctx context.Context, t time.Time, folder string, max int) ([]summary, error) {
	if folder == "" {
		folder = "INBOX"
	}
	c, err := p.selectFolder(ctx, folder, false)
	if err != nil {
		return nil, err
	}
	criteria := imap.NewSearchCriteria()
	// SINCE compares dates only, in the server's time zone; a day of slack
	// covers any zone and the INTERNALDATE filter below is exact.
	criteria.Since = t.Add(-24 * time.Hour)
	uids, err := c.UidSearch(criteria)
	if err != nil {
		return nil, wrapCtx(ctx, "imap search", err)
	}
	dates, err := p.fetch(ctx, c, uids, []imap.FetchItem{imap.FetchInternalDate})
	if err != nil {
		return nil, err
	}
	uids = slices.DeleteFunc(uids, func(uid uint32) bool { m, ok := dates[uid]; return !ok || m.InternalDate.Before(t) })
	slices.Sort(uids)
	if len(uids) > max {
		uids = uids[len(uids)-max:]
	}
	slices.Reverse(uids)
	return p.summaries(ctx, c, folder, uids)
}

func (p *imapProvider) inboxSummary(ctx context.Context) (int, int, []summary, error) {
	c, err := p.selectFolder(ctx, "INBOX", false)
	if err != nil {
		return 0, 0, nil, err
	}
	total := int(p.status.Messages)
	criteria := imap.NewSearchCriteria()
	criteria.WithoutFlags = []string{imap.SeenFlag}
	unseen, err := c.UidSearch(criteria)
	if err != nil {
		return 0, 0, nil, wrapCtx(ctx, "imap search", err)
	}
	uids, err := p.recentUIDs(ctx, c, 5)
	if err != nil {
		return 0, 0, nil, err
	}
	recent, err := p.summaries(ctx, c, "INBOX", uids)
	return total, len(unseen), recent, err
}

func (p *imapProvider) folders(ctx context.Context) ([]*imap.MailboxInfo, error) {
	c, err := p.conn(ctx)
	if err != nil {
		return nil, err
	}
	ch := make(chan *imap.MailboxInfo, 16)
	done := make(chan error, 1)
	go func() { done <- c.List("", "*", ch) }()
	var out []*imap.MailboxInfo
	for m := range ch {
		out = append(out, m)
	}
	if err := <-done; err != nil {
		return nil, wrapCtx(ctx, "imap list", err)
	}
	return out, nil
}

var specialUses = []string{imap.AllAttr, imap.ArchiveAttr, imap.DraftsAttr, imap.FlaggedAttr, imap.JunkAttr, imap.SentAttr, imap.TrashAttr}

// specialFolder finds the folder with a special-use attribute ("\Drafts"),
// falling back to the bare name ("Drafts").
func (p *imapProvider) specialFolder(ctx context.Context, use string) (string, error) {
	if p.special == nil {
		list, err := p.folders(ctx)
		if err != nil {
			return "", err
		}
		p.special = map[string]string{}
		for _, f := range list {
			for _, attr := range f.Attributes {
				if slices.ContainsFunc(specialUses, func(s string) bool { return strings.EqualFold(s, attr) }) {
					if _, ok := p.special[strings.ToLower(attr)]; !ok {
						p.special[strings.ToLower(attr)] = f.Name
					}
				}
			}
		}
	}
	if name, ok := p.special[strings.ToLower(use)]; ok {
		return name, nil
	}
	return strings.TrimPrefix(use, `\`), nil
}

func (p *imapProvider) countUnread(ctx context.Context) ([]unreadCount, error) {
	list, err := p.folders(ctx)
	if err != nil {
		return nil, err
	}
	var out []unreadCount
	for _, f := range list {
		if slices.ContainsFunc(f.Attributes, func(a string) bool { return strings.EqualFold(a, imap.NoSelectAttr) }) {
			continue
		}
		status, errStatus := p.c.Status(f.Name, []imap.StatusItem{imap.StatusUnseen})
		if errStatus != nil {
			if ctx.Err() != nil {
				return nil, wrapCtx(ctx, "imap status", errStatus)
			}
			continue // skip folders that cannot be queried
		}
		if status.Unseen > 0 {
			out = append(out, unreadCount{Name: f.Name, Unread: int(status.Unseen)})
		}
	}
	slices.SortStableFunc(out, func(a, b unreadCount) int { return b.Unread - a.Unread })
	return out, nil
}

func (p *imapProvider) headerValues(ctx context.Context, id, name string) (string, []string, error) {
	folder, uid, err := parseIMAPID(id)
	if err != nil {
		return "", nil, err
	}
	c, err := p.selectFolder(ctx, folder, false)
	if err != nil {
		return "", nil, err
	}
	section := headerSection(name)
	m, err := p.fetchOne(ctx, c, uid, id, imap.FetchEnvelope, section.FetchItem())
	if err != nil {
		return "", nil, err
	}
	from := ""
	if m.Envelope != nil {
		from = firstAddress(m.Envelope.From)
	}
	return from, headerValue(m, section, name), nil
}

func (p *imapProvider) attachment(ctx context.Context, messageID, attachmentID string) (*file, error) {
	folder, uid, err := parseIMAPID(messageID)
	if err != nil {
		return nil, err
	}
	c, err := p.selectFolder(ctx, folder, false)
	if err != nil {
		return nil, err
	}
	m, err := p.fetchOne(ctx, c, uid, messageID, imap.FetchBodyStructure)
	if err != nil {
		return nil, err
	}
	// Accept the part path ("2") or the attachment's file name.
	var found *bodyPart
	var names []string
	for _, part := range walkParts(m.BodyStructure) {
		if partPath(part.path) == attachmentID {
			found = &part
			break
		}
		if isAttachmentPart(part) {
			name := filenameOf(part.bs)
			if name == attachmentID && found == nil {
				found = &part
			}
			names = append(names, cmpOr(name, partPath(part.path)))
		}
	}
	if found == nil {
		return nil, fmt.Errorf("Attachment %q not found. Available: %s", attachmentID, cmpOr(strings.Join(names, ", "), "(none)"))
	}
	data, err := p.partData(ctx, c, uid, messageID, *found, false)
	if err != nil {
		return nil, err
	}
	mimeType := mimeTypeOf(found.bs)
	if mimeType == "/" {
		mimeType = "application/octet-stream"
	}
	return &file{Filename: cmpOr(filenameOf(found.bs), "attachment-"+partPath(found.path)), MimeType: mimeType, Data: data}, nil
}

func cmpOr(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// source fetches a whole message.
func (p *imapProvider) source(ctx context.Context, c *client.Client, uid uint32, id string, items ...imap.FetchItem) ([]byte, *imap.Message, error) {
	section := &imap.BodySectionName{Peek: true}
	m, err := p.fetchOne(ctx, c, uid, id, append(items, section.FetchItem())...)
	if err != nil {
		return nil, nil, err
	}
	lit := m.GetBody(section)
	if lit == nil {
		return nil, nil, fmt.Errorf("Message %s not found", id)
	}
	data, err := io.ReadAll(lit)
	return data, m, err
}

func (p *imapProvider) export(ctx context.Context, id string) (*file, error) {
	folder, uid, err := parseIMAPID(id)
	if err != nil {
		return nil, err
	}
	c, err := p.selectFolder(ctx, folder, false)
	if err != nil {
		return nil, err
	}
	data, _, err := p.source(ctx, c, uid, id)
	if err != nil {
		return nil, err
	}
	return &file{Filename: strconv.FormatUint(uint64(uid), 10) + ".eml", MimeType: "message/rfc822", Data: data}, nil
}

func (p *imapProvider) fromAddress(from string) string {
	if from != "" {
		return stripCRLF(from)
	}
	return p.acc.Email
}

func (p *imapProvider) send(ctx context.Context, m outgoing) (string, error) {
	// Plain SMTP has no alias list to check: the relay decides which senders
	// it accepts and rejects at send time.
	m.From = p.fromAddress(m.From)
	id := newMessageID(m.From)
	raw := buildMessage(m, id, false, p.now())
	var rcpts []string
	for _, list := range [][]string{m.To, m.Cc, m.Bcc} {
		for _, a := range list {
			rcpts = append(rcpts, extractAddress(a))
		}
	}
	if err := sendSMTP(ctx, p.acc, p.smtpTLS, extractAddress(m.From), rcpts, raw); err != nil {
		return "", err
	}
	return id, nil
}

func (p *imapProvider) appendDraft(ctx context.Context, m outgoing) (string, error) {
	m.From = p.fromAddress(m.From)
	messageID := newMessageID(m.From)
	raw := buildMessage(m, messageID, true, p.now())
	drafts, err := p.specialFolder(ctx, imap.DraftsAttr)
	if err != nil {
		return "", err
	}
	c, err := p.conn(ctx)
	if err != nil {
		return "", err
	}
	if err := c.Append(drafts, []string{imap.DraftFlag}, time.Time{}, bytes.NewBuffer(raw)); err != nil {
		return "", wrapCtx(ctx, "imap append", err)
	}
	// go-imap v1 does not return APPENDUID, so find the draft by the
	// Message-ID it was stored with.
	if p.selected == drafts {
		p.selected = "" // reselect to see the new message
	}
	c, err = p.selectFolder(ctx, drafts, false)
	if err != nil {
		return "", err
	}
	criteria := imap.NewSearchCriteria()
	criteria.Header.Add("Message-Id", messageID)
	uids, err := c.UidSearch(criteria)
	if err != nil || len(uids) == 0 {
		return "draft-" + strconv.FormatInt(p.now().UnixMilli(), 10), nil
	}
	return imapID(drafts, slices.Max(uids)), nil
}

func (p *imapProvider) createDraft(ctx context.Context, m outgoing) (string, error) {
	return p.appendDraft(ctx, m)
}

// draftUID checks that id is in the Drafts folder: only drafts may be sent,
// replaced or deleted, otherwise any received message could be relayed as
// if the account had written it.
func (p *imapProvider) draftUID(ctx context.Context, id string) (string, uint32, error) {
	folder, uid, err := parseIMAPID(id)
	if err != nil {
		return "", 0, err
	}
	drafts, err := p.specialFolder(ctx, imap.DraftsAttr)
	if err != nil {
		return "", 0, err
	}
	if folder != drafts {
		return "", 0, fmt.Errorf("%s is not in the Drafts folder (%s); only drafts can be used here.", id, drafts)
	}
	return folder, uid, nil
}

func (p *imapProvider) replaceDraft(ctx context.Context, draftID string, m outgoing) (string, error) {
	folder, uid, err := p.draftUID(ctx, draftID)
	if err != nil {
		return "", err
	}
	c, err := p.selectFolder(ctx, folder, false)
	if err != nil {
		return "", err
	}
	if _, err := p.fetchOne(ctx, c, uid, draftID); err != nil {
		return "", fmt.Errorf("Draft %s not found", draftID)
	}
	id, err := p.appendDraft(ctx, m)
	if err != nil {
		return "", err
	}
	return id, p.expungeUID(ctx, folder, uid)
}

func (p *imapProvider) deleteDraft(ctx context.Context, id string) error {
	folder, uid, err := p.draftUID(ctx, id)
	if err != nil {
		return err
	}
	return p.expungeUID(ctx, folder, uid)
}

// uidExpunge is UID EXPUNGE (RFC 4315).
type uidExpunge struct{ set *imap.SeqSet }

func (cmd uidExpunge) Command() *imap.Command {
	return &imap.Command{Name: "UID", Arguments: []interface{}{imap.RawString("EXPUNGE"), cmd.set}}
}

// expungeUID removes one message: UID EXPUNGE when the server has UIDPLUS,
// else EXPUNGE, which also removes other messages already marked deleted.
func (p *imapProvider) expungeUID(ctx context.Context, folder string, uid uint32) error {
	c, err := p.selectFolder(ctx, folder, true)
	if err != nil {
		return err
	}
	return p.expungeSet(ctx, c, uidSet(uid))
}

// expungeSet deletes the given UIDs in the selected folder, with UID EXPUNGE
// when the server supports UIDPLUS so other \Deleted messages stay.
func (p *imapProvider) expungeSet(ctx context.Context, c *client.Client, set *imap.SeqSet) error {
	if err := c.UidStore(set, imap.FormatFlagsOp(imap.AddFlags, true), []interface{}{imap.DeletedFlag}, nil); err != nil {
		return wrapCtx(ctx, "imap store", err)
	}
	if ok, _ := c.Support("UIDPLUS"); ok {
		status, errExec := c.Execute(uidExpunge{set: set}, nil)
		if errExec == nil {
			errExec = status.Err()
		}
		return wrapCtxNil(ctx, "imap uid expunge", errExec)
	}
	return wrapCtxNil(ctx, "imap expunge", c.Expunge(nil))
}

func wrapCtxNil(ctx context.Context, op string, err error) error {
	if err == nil {
		return nil
	}
	return wrapCtx(ctx, op, err)
}

func (p *imapProvider) listDrafts(ctx context.Context, max int) ([]draftSummary, error) {
	drafts, err := p.specialFolder(ctx, imap.DraftsAttr)
	if err != nil {
		return nil, err
	}
	c, err := p.selectFolder(ctx, drafts, false)
	if err != nil {
		return nil, err
	}
	uids, err := p.recentUIDs(ctx, c, max)
	if err != nil {
		return nil, err
	}
	msgs, err := p.fetch(ctx, c, uids, []imap.FetchItem{imap.FetchEnvelope, imap.FetchInternalDate})
	if err != nil {
		return nil, err
	}
	var out []draftSummary
	for _, uid := range uids {
		m, ok := msgs[uid]
		if !ok {
			continue
		}
		d := draftSummary{ID: imapID(drafts, uid), UpdatedAt: isoTime(m.InternalDate)}
		if m.Envelope != nil {
			d.Subject, d.To = m.Envelope.Subject, addressesOf(m.Envelope.To)
			if d.UpdatedAt == "" {
				d.UpdatedAt = isoTime(m.Envelope.Date)
			}
		}
		out = append(out, d)
	}
	return out, nil
}

func (p *imapProvider) draftRecipients(ctx context.Context, id string) ([]string, error) {
	folder, uid, err := parseIMAPID(id)
	if err != nil {
		return nil, err
	}
	c, err := p.selectFolder(ctx, folder, false)
	if err != nil {
		return nil, err
	}
	m, err := p.fetchOne(ctx, c, uid, id, imap.FetchEnvelope)
	if err != nil || m.Envelope == nil {
		return nil, fmt.Errorf("Draft %s not found", id)
	}
	env := m.Envelope
	return slices.Concat(addressesOf(env.To), addressesOf(env.Cc), addressesOf(env.Bcc)), nil
}

func (p *imapProvider) sendDraft(ctx context.Context, id string) (string, error) {
	folder, uid, err := p.draftUID(ctx, id)
	if err != nil {
		return "", err
	}
	c, err := p.selectFolder(ctx, folder, false)
	if err != nil {
		return "", err
	}
	raw, m, err := p.source(ctx, c, uid, id, imap.FetchEnvelope)
	if err != nil || m.Envelope == nil {
		return "", fmt.Errorf("Draft %s not found", id)
	}
	env := m.Envelope
	var rcpts []string
	for _, a := range slices.Concat(env.To, env.Cc, env.Bcc) {
		if a != nil && a.MailboxName != "" {
			rcpts = append(rcpts, strings.ToLower(a.Address()))
		}
	}
	if len(rcpts) == 0 {
		return "", fmt.Errorf("Draft %s has no recipients", id)
	}
	// The stored draft carries its Bcc header; it must not reach the
	// recipients.
	raw, err = withoutHeader(raw, "Bcc")
	if err != nil {
		return "", err
	}
	if err := sendSMTP(ctx, p.acc, p.smtpTLS, extractAddress(p.acc.Email), rcpts, raw); err != nil {
		return "", err
	}
	if err := p.expungeUID(ctx, folder, uid); err != nil {
		return "", fmt.Errorf("the draft was sent but could not be removed from Drafts: %w", err)
	}
	return env.MessageId, nil
}

// withoutHeader removes a header field from a raw message.
func withoutHeader(raw []byte, name string) ([]byte, error) {
	r := bufioReader(raw)
	h, err := textproto.ReadHeader(r)
	if err != nil {
		return nil, fmt.Errorf("parse the draft: %w", err)
	}
	h.Del(name)
	var out bytes.Buffer
	if err := textproto.WriteHeader(&out, h); err != nil {
		return nil, err
	}
	if _, err := io.Copy(&out, r); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (p *imapProvider) sendAs(context.Context) ([]string, error) {
	return []string{p.acc.Email + " (primary)"}, nil
}

// corresponded reports whether the inbox holds mail from or to address.
// SEARCH FROM/TO match substrings, so the candidates are checked exactly.
func (p *imapProvider) corresponded(ctx context.Context, address string) (bool, error) {
	c, err := p.selectFolder(ctx, "INBOX", false)
	if err != nil {
		return false, err
	}
	from := imap.NewSearchCriteria()
	from.Header.Add("From", address)
	to := imap.NewSearchCriteria()
	to.Header.Add("To", address)
	criteria := imap.NewSearchCriteria()
	criteria.Or = [][2]*imap.SearchCriteria{{from, to}}
	uids, err := c.UidSearch(criteria)
	if err != nil {
		return false, wrapCtx(ctx, "imap search", err)
	}
	slices.Sort(uids)
	if len(uids) > correspondenceLimit {
		uids = uids[len(uids)-correspondenceLimit:]
	}
	msgs, err := p.fetch(ctx, c, uids, []imap.FetchItem{imap.FetchEnvelope})
	if err != nil {
		return false, err
	}
	needle := strings.ToLower(address)
	for _, m := range msgs {
		if m.Envelope == nil {
			continue
		}
		for _, a := range slices.Concat(m.Envelope.From, m.Envelope.To, m.Envelope.Cc, m.Envelope.Bcc) {
			if a != nil && strings.ToLower(a.Address()) == needle {
				return true, nil
			}
		}
	}
	return false, nil
}

// groupByFolder groups message ids by folder.
func groupByFolder(ids []string) (map[string][]uint32, []string, error) {
	groups := map[string][]uint32{}
	var order []string
	for _, id := range ids {
		folder, uid, err := parseIMAPID(id)
		if err != nil {
			return nil, nil, err
		}
		if _, ok := groups[folder]; !ok {
			order = append(order, folder)
		}
		groups[folder] = append(groups[folder], uid)
	}
	return groups, order, nil
}

func (p *imapProvider) moveTo(ctx context.Context, ids []string, dest string) error {
	groups, order, err := groupByFolder(ids)
	if err != nil {
		return err
	}
	for _, folder := range order {
		c, err := p.selectFolder(ctx, folder, true)
		if err != nil {
			return err
		}
		set := uidSet(groups[folder]...)
		if ok, _ := c.Support("MOVE"); ok {
			if err := c.UidMove(set, dest); err == nil {
				continue
			}
			// Some servers advertise MOVE but refuse it for a mailbox; a
			// refused MOVE changes nothing, so copy and expunge instead.
		}
		if err := c.UidCopy(set, dest); err != nil {
			return wrapCtx(ctx, "imap copy", err)
		}
		if err := p.expungeSet(ctx, c, set); err != nil {
			return err
		}
	}
	return nil
}

func (p *imapProvider) trash(ctx context.Context, ids []string) error {
	dest, err := p.specialFolder(ctx, imap.TrashAttr)
	if err != nil {
		return err
	}
	return p.moveTo(ctx, ids, dest)
}

func (p *imapProvider) archive(ctx context.Context, id string) error {
	dest, err := p.specialFolder(ctx, imap.ArchiveAttr)
	if err != nil {
		return err
	}
	return p.moveTo(ctx, []string{id}, dest)
}

var imapSystemFlags = map[string]string{
	"seen": imap.SeenFlag, "answered": imap.AnsweredFlag, "flagged": imap.FlaggedFlag,
	"deleted": imap.DeletedFlag, "draft": imap.DraftFlag, "recent": imap.RecentFlag,
}

// resolveFlags maps label names to IMAP flags. UNREAD is the inverse of
// \Seen and STARRED is \Flagged (Gmail's vocabulary); system flags may be
// given with or without the backslash; other names are keywords.
func resolveFlags(add, remove []string) ([]interface{}, []interface{}, error) {
	var addFlags, removeFlags []interface{}
	resolve := func(name string, adding bool) error {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			return errors.New("Empty flag name")
		}
		flag, invert := trimmed, false
		switch lower := strings.ToLower(trimmed); {
		case lower == "unread":
			flag, invert = imap.SeenFlag, true
		case lower == "starred":
			flag = imap.FlaggedFlag
		default:
			if canonical, ok := imapSystemFlags[strings.TrimPrefix(lower, `\`)]; ok {
				flag = canonical
			}
		}
		if adding != invert {
			addFlags = append(addFlags, flag)
		} else {
			removeFlags = append(removeFlags, flag)
		}
		return nil
	}
	for _, name := range add {
		if err := resolve(name, true); err != nil {
			return nil, nil, err
		}
	}
	for _, name := range remove {
		if err := resolve(name, false); err != nil {
			return nil, nil, err
		}
	}
	return addFlags, removeFlags, nil
}

func (p *imapProvider) modify(ctx context.Context, ids []string, add, remove []string) error {
	addFlags, removeFlags, err := resolveFlags(add, remove)
	if err != nil {
		return err
	}
	groups, order, err := groupByFolder(ids)
	if err != nil {
		return err
	}
	for _, folder := range order {
		c, err := p.selectFolder(ctx, folder, true)
		if err != nil {
			return err
		}
		set := uidSet(groups[folder]...)
		if len(addFlags) > 0 {
			if err := c.UidStore(set, imap.FormatFlagsOp(imap.AddFlags, true), addFlags, nil); err != nil {
				return wrapCtx(ctx, "imap store", err)
			}
		}
		if len(removeFlags) > 0 {
			if err := c.UidStore(set, imap.FormatFlagsOp(imap.RemoveFlags, true), removeFlags, nil); err != nil {
				return wrapCtx(ctx, "imap store", err)
			}
		}
	}
	return nil
}

func (p *imapProvider) markRead(ctx context.Context, id string, read bool) error {
	if read {
		return p.modify(ctx, []string{id}, []string{imap.SeenFlag}, nil)
	}
	return p.modify(ctx, []string{id}, nil, []string{imap.SeenFlag})
}

func (p *imapProvider) star(ctx context.Context, id string, starred bool) error {
	if starred {
		return p.modify(ctx, []string{id}, []string{imap.FlaggedFlag}, nil)
	}
	return p.modify(ctx, []string{id}, nil, []string{imap.FlaggedFlag})
}

func (p *imapProvider) listLabels(ctx context.Context) ([]label, error) {
	list, err := p.folders(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]label, 0, len(list))
	for _, f := range list {
		system := strings.EqualFold(f.Name, "INBOX") || slices.ContainsFunc(f.Attributes, func(a string) bool {
			return slices.ContainsFunc(specialUses, func(s string) bool { return strings.EqualFold(s, a) })
		})
		out = append(out, label{ID: f.Name, Name: f.Name, System: system})
	}
	return out, nil
}

func (p *imapProvider) createLabel(ctx context.Context, name string) (label, error) {
	c, err := p.conn(ctx)
	if err != nil {
		return label{}, err
	}
	if err := c.Create(name); err != nil {
		return label{}, wrapCtx(ctx, "imap create", err)
	}
	return label{ID: name, Name: name}, nil
}

func (p *imapProvider) deleteLabel(ctx context.Context, id string) error {
	c, err := p.conn(ctx)
	if err != nil {
		return err
	}
	if p.selected == id {
		p.selected = ""
	}
	return wrapCtxNil(ctx, "imap delete", c.Delete(id))
}
