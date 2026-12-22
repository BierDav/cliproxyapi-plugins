package mailbox

import (
	"context"
	"time"
)

// checkTimeout bounds the credential check of a mailbox being linked.
const checkTimeout = 45 * time.Second

// CheckAccount logs in with a normalized account's credentials: IMAP
// (opening INBOX) and SMTP for IMAP accounts, the session resource for JMAP
// accounts. Nothing is sent or changed.
func CheckAccount(ctx context.Context, acc Account, opts Options) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if acc.Provider == "jmap" {
		_, err := newJMAPProvider(&acc, &opts).ensureSession(ctx)
		return err
	}
	p := newIMAPProvider(&acc, &opts)
	_, err := p.selectFolder(ctx, "INBOX", false)
	p.close()
	if err != nil {
		return err
	}
	return checkSMTP(ctx, &acc, opts.SMTPTLSConfig)
}
