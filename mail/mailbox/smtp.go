package mailbox

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

func bufioReader(raw []byte) *bufio.Reader { return bufio.NewReader(bytes.NewReader(raw)) }

// dialSMTP connects and authenticates to the account's SMTP server: implicit
// TLS on port 465, otherwise STARTTLS, which is required. The connection
// setup and login are bounded by connectTimeout; ctx ending closes it.
func dialSMTP(ctx context.Context, acc *Account, base *tls.Config) (*smtp.Client, func(), error) {
	host, port := acc.SMTPHost, acc.SMTPPort
	if port == 0 {
		port = defaultSMTPPort
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if base != nil {
		cfg = base.Clone()
	}
	if cfg.ServerName == "" {
		cfg.ServerName = host
	}
	var conn net.Conn
	var stop func() bool
	if port == 465 {
		tlsConn, closeConn, err := dialTLS(ctx, host, port, cfg)
		if err != nil {
			return nil, nil, wrapCtx(ctx, "smtp connect", err)
		}
		conn, stop = tlsConn, func() bool { closeConn(); return true }
	} else {
		dialer := net.Dialer{Timeout: connectTimeout}
		raw, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return nil, nil, wrapCtx(ctx, "smtp connect", err)
		}
		conn, stop = raw, context.AfterFunc(ctx, func() { _ = raw.Close() })
	}
	closeAll := func() { stop(); _ = conn.Close() }
	_ = conn.SetDeadline(time.Now().Add(connectTimeout))
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		closeAll()
		return nil, nil, wrapCtx(ctx, "smtp greeting", err)
	}
	if port != 465 {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			closeAll()
			return nil, nil, errors.New("smtp: the server does not offer STARTTLS; refusing to send the password in clear text")
		}
		if err := c.StartTLS(cfg); err != nil {
			closeAll()
			return nil, nil, wrapCtx(ctx, "smtp starttls", err)
		}
	}
	_, mechanisms := c.Extension("AUTH")
	var auth smtp.Auth = smtp.PlainAuth("", acc.username(), acc.Password, host)
	if !strings.Contains(" "+strings.ToUpper(mechanisms)+" ", " PLAIN ") && strings.Contains(" "+strings.ToUpper(mechanisms)+" ", " LOGIN ") {
		auth = loginAuth{username: acc.username(), password: acc.Password}
	}
	if err := c.Auth(auth); err != nil {
		closeAll()
		return nil, nil, wrapCtx(ctx, "smtp login", err)
	}
	_ = conn.SetDeadline(time.Time{})
	return c, closeAll, nil
}

// sendSMTP sends raw from the account's SMTP server.
func sendSMTP(ctx context.Context, acc *Account, base *tls.Config, from string, rcpts []string, raw []byte) error {
	c, closeAll, err := dialSMTP(ctx, acc, base)
	if err != nil {
		return err
	}
	defer closeAll()
	if err := c.Mail(from); err != nil {
		return wrapCtx(ctx, "smtp MAIL FROM", err)
	}
	for _, rcpt := range rcpts {
		if err := c.Rcpt(rcpt); err != nil {
			return wrapCtx(ctx, "smtp RCPT TO "+rcpt, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return wrapCtx(ctx, "smtp DATA", err)
	}
	if _, err := w.Write(raw); err != nil {
		return wrapCtx(ctx, "smtp DATA", err)
	}
	if err := w.Close(); err != nil {
		return wrapCtx(ctx, "smtp DATA", err)
	}
	_ = c.Quit()
	return nil
}

// checkSMTP logs in to the account's SMTP server without sending.
func checkSMTP(ctx context.Context, acc *Account, base *tls.Config) error {
	c, closeAll, err := dialSMTP(ctx, acc, base)
	if err != nil {
		return err
	}
	_ = c.Quit()
	closeAll()
	return nil
}

// loginAuth is the LOGIN mechanism, for servers that offer no PLAIN. It is
// only used on TLS connections.
type loginAuth struct{ username, password string }

func (a loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("unencrypted connection")
	}
	return "LOGIN", nil, nil
}

func (a loginAuth) Next(challenge []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(string(challenge))) {
	case "username:":
		return []byte(a.username), nil
	case "password:":
		return []byte(a.password), nil
	}
	return nil, fmt.Errorf("unexpected LOGIN challenge %q", challenge)
}
