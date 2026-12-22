package mailbox

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend"
	"github.com/emersion/go-imap/backend/memory"
	imapserver "github.com/emersion/go-imap/server"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var testNow = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

func selfSignedCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "mail test"},
		NotBefore: time.Unix(0, 0), NotAfter: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"localhost"},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

// ---- IMAP ----

type fakeIMAP struct {
	user    *memory.User
	port    int
	nextUID uint32
	// failSearch makes every SEARCH fail.
	failSearch *atomic.Bool
}

func newFakeIMAP(t *testing.T, cert tls.Certificate) *fakeIMAP {
	t.Helper()
	be := memory.New()
	u, err := be.Login(nil, "username", "password")
	if err != nil {
		t.Fatal(err)
	}
	user := u.(*memory.User)
	for _, name := range []string{"Drafts", "Trash", "Archive", "Sent"} {
		if err := user.CreateMailbox(name); err != nil {
			t.Fatal(err)
		}
	}
	inbox, _ := user.GetMailbox("INBOX")
	inbox.(*memory.Mailbox).Messages = nil
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	failSearch := &atomic.Bool{}
	s := imapserver.New(unseenBackend{be, failSearch})
	s.AllowInsecureAuth = true
	s.ErrorLog = discardLogger{}
	go func() { _ = s.Serve(listener) }()
	t.Cleanup(func() { _ = s.Close() })
	return &fakeIMAP{user: user, port: listener.Addr().(*net.TCPAddr).Port, nextUID: 100, failSearch: failSearch}
}

// unseenBackend makes STATUS UNSEEN count unseen messages (the memory
// backend always answers 0), and fails SEARCH while failSearch is set.
type unseenBackend struct {
	be         *memory.Backend
	failSearch *atomic.Bool
}

func (b unseenBackend) Login(ci *imap.ConnInfo, username, password string) (backend.User, error) {
	u, err := b.be.Login(ci, username, password)
	if err != nil {
		return nil, err
	}
	return unseenUser{u, b.failSearch}, nil
}

type unseenUser struct {
	backend.User
	failSearch *atomic.Bool
}

func (u unseenUser) GetMailbox(name string) (backend.Mailbox, error) {
	mb, err := u.User.GetMailbox(name)
	if err != nil {
		return nil, err
	}
	return unseenMailbox{mb, u.failSearch}, nil
}

type unseenMailbox struct {
	backend.Mailbox
	failSearch *atomic.Bool
}

func (m unseenMailbox) SearchMessages(uid bool, criteria *imap.SearchCriteria) ([]uint32, error) {
	if m.failSearch.Load() {
		return nil, errors.New("search unavailable")
	}
	return m.Mailbox.SearchMessages(uid, criteria)
}

func (m unseenMailbox) Status(items []imap.StatusItem) (*imap.MailboxStatus, error) {
	st, err := m.Mailbox.Status(items)
	if err != nil || !slices.Contains(items, imap.StatusUnseen) {
		return st, err
	}
	st.Unseen = 0
	for _, msg := range m.Mailbox.(*memory.Mailbox).Messages {
		if !slices.Contains(msg.Flags, imap.SeenFlag) {
			st.Unseen++
		}
	}
	return st, nil
}

func (f *fakeIMAP) mailbox(t *testing.T, name string) *memory.Mailbox {
	t.Helper()
	mb, err := f.user.GetMailbox(name)
	if err != nil {
		t.Fatal(err)
	}
	return mb.(*memory.Mailbox)
}

// add stores a message; raw is everything after the common headers.
func (f *fakeIMAP) add(t *testing.T, folder, from, subject, raw string, flags ...string) uint32 {
	t.Helper()
	f.nextUID++
	body := "From: " + from + "\r\nTo: Me <me@example.net>\r\nSubject: " + subject + "\r\n" +
		"Date: " + testNow.Format(time.RFC1123Z) + "\r\nMessage-ID: <m" + itoa(f.nextUID) + "@example.org>\r\nMIME-Version: 1.0\r\n" + raw
	mb := f.mailbox(t, folder)
	mb.Messages = append(mb.Messages, &memory.Message{Uid: f.nextUID, Date: testNow, Size: uint32(len(body)), Flags: flags, Body: []byte(body)})
	return f.nextUID
}

func itoa(n uint32) string { return strconv.FormatUint(uint64(n), 10) }

func (f *fakeIMAP) message(t *testing.T, folder string, uid uint32) *memory.Message {
	t.Helper()
	for _, m := range f.mailbox(t, folder).Messages {
		if m.Uid == uid {
			return m
		}
	}
	return nil
}

// ---- SMTP ----

type sentMail struct {
	from  string
	rcpts []string
	data  string
}

// fakeSMTP is a minimal SMTP server: EHLO, STARTTLS, AUTH PLAIN, MAIL,
// RCPT, DATA, QUIT.
type fakeSMTP struct {
	mu   sync.Mutex
	port int
	sent []sentMail
	// offerTLS is false to test the STARTTLS requirement.
	offerTLS bool
}

func newFakeSMTP(t *testing.T, cert tls.Certificate) *fakeSMTP {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSMTP{port: l.Addr().(*net.TCPAddr).Port, offerTLS: true}
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go f.serve(conn, cfg)
		}
	}()
	t.Cleanup(func() { _ = l.Close() })
	return f
}

func (f *fakeSMTP) serve(conn net.Conn, cfg *tls.Config) {
	defer func() { _ = conn.Close() }()
	r, w := bufio.NewReader(conn), bufio.NewWriter(conn)
	reply := func(s string) { _, _ = w.WriteString(s + "\r\n"); _ = w.Flush() }
	reply("220 fake ESMTP")
	secure, authed := false, false
	var cur sentMail
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimSpace(line)
		upper := strings.ToUpper(cmd)
		switch {
		case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
			lines := []string{"250-fake"}
			if !secure && f.offerTLS {
				lines = append(lines, "250-STARTTLS")
			}
			if secure {
				lines = append(lines, "250-AUTH PLAIN")
			}
			lines = append(lines, "250 8BITMIME")
			reply(strings.Join(lines, "\r\n"))
		case upper == "STARTTLS":
			reply("220 go ahead")
			tlsConn := tls.Server(conn, cfg)
			if tlsConn.Handshake() != nil {
				return
			}
			conn, secure = tlsConn, true
			r, w = bufio.NewReader(conn), bufio.NewWriter(conn)
		case strings.HasPrefix(upper, "AUTH PLAIN"):
			raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(cmd[len("AUTH PLAIN"):]))
			parts := strings.Split(string(raw), "\x00")
			if len(parts) == 3 && parts[1] == "username" && parts[2] == "password" {
				authed = true
				reply("235 ok")
			} else {
				reply("535 bad credentials")
			}
		case strings.HasPrefix(upper, "MAIL FROM:"):
			if !authed {
				reply("530 auth required")
				continue
			}
			cur = sentMail{from: strings.Trim(strings.Fields(cmd[len("MAIL FROM:"):])[0], "<>")}
			reply("250 ok")
		case strings.HasPrefix(upper, "RCPT TO:"):
			cur.rcpts = append(cur.rcpts, strings.Trim(strings.Fields(cmd[len("RCPT TO:"):])[0], "<>"))
			reply("250 ok")
		case upper == "DATA":
			reply("354 go ahead")
			var data strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				data.WriteString(strings.TrimPrefix(l, "."))
			}
			cur.data = data.String()
			f.mu.Lock()
			f.sent = append(f.sent, cur)
			f.mu.Unlock()
			reply("250 queued")
		case upper == "QUIT":
			reply("221 bye")
			return
		default:
			reply("250 ok")
		}
	}
}

func (f *fakeSMTP) mails() []sentMail {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentMail(nil), f.sent...)
}

// ---- MCP harness ----

type env struct {
	t        *testing.T
	imap     *fakeIMAP
	smtp     *fakeSMTP
	accounts []Account
	opts     Options
	session  *mcp.ClientSession
}

func newEnv(t *testing.T) *env {
	t.Helper()
	cert, pool := selfSignedCert(t)
	e := &env{t: t, imap: newFakeIMAP(t, cert), smtp: newFakeSMTP(t, cert)}
	e.accounts = []Account{e.imapAccount("uni")}
	tlsCfg := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	e.opts = Options{
		Accounts:      func(context.Context) ([]Account, error) { return e.accounts, nil },
		StateDir:      t.TempDir(),
		DownloadDir:   t.TempDir(),
		IMAPTLSConfig: tlsCfg, SMTPTLSConfig: tlsCfg,
		MaxInlineBytes: 1 << 20,
		Now:            func() time.Time { return testNow },
	}
	e.connect()
	return e
}

func (e *env) imapAccount(alias string) Account {
	return Account{Type: CredentialType, Alias: alias, Provider: "imap", Email: "me@example.net", Host: "127.0.0.1", Port: e.imap.port,
		SMTPHost: "127.0.0.1", SMTPPort: e.smtp.port, Username: "username", Password: "password"}
}

func (e *env) connect() {
	t := e.t
	srv := NewServer(e.opts)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })
	e.session = cs
}

// call runs a tool and returns its text and whether it failed.
func (e *env) call(name string, args map[string]any) (string, bool) {
	e.t.Helper()
	res, err := e.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		e.t.Fatalf("%s: %v", name, err)
	}
	var texts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			texts = append(texts, tc.Text)
		}
	}
	return strings.Join(texts, "\n"), res.IsError
}

// ok runs a tool that must succeed.
func (e *env) ok(name string, args map[string]any) string {
	e.t.Helper()
	text, failed := e.call(name, args)
	if failed {
		e.t.Fatalf("%s failed: %s", name, text)
	}
	return text
}

// fails runs a tool that must fail with want in its text.
func (e *env) fails(name string, args map[string]any, want string) {
	e.t.Helper()
	text, failed := e.call(name, args)
	if !failed || !strings.Contains(text, want) {
		e.t.Fatalf("%s = %v %q, want an error with %q", name, failed, text, want)
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
