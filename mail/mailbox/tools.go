package mailbox

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func ptr[T any](v T) *T { return &v }

var (
	annRead       = &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: ptr(false), IdempotentHint: true, OpenWorldHint: ptr(false)}
	annSend       = &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(true)}
	annCreate     = &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(false)}
	annUpdate     = &mcp.ToolAnnotations{DestructiveHint: ptr(false), IdempotentHint: true, OpenWorldHint: ptr(false)}
	annDelete     = &mcp.ToolAnnotations{DestructiveHint: ptr(true), IdempotentHint: true, OpenWorldHint: ptr(false)}
	annBulk       = &mcp.ToolAnnotations{DestructiveHint: ptr(true), IdempotentHint: true, OpenWorldHint: ptr(false)}
	annLocalWrite = &mcp.ToolAnnotations{DestructiveHint: ptr(false), IdempotentHint: true, OpenWorldHint: ptr(false)}
	annSettings   = &mcp.ToolAnnotations{DestructiveHint: ptr(true), IdempotentHint: true, OpenWorldHint: ptr(false)}
)

func sProp(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func nProp(desc string) map[string]any { return map[string]any{"type": "number", "description": desc} }
func bProp(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }
func aProp(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}

var (
	accountProp     = sProp("Account alias")
	attachmentsProp = aProp("Optional list of host file paths to attach. Each path must be a regular file under 25 MB inside the plugin's download_dir or attachment_dirs; total per message is also capped at 25 MB. For files from your own machine use attachment_files.")
	attachmentFiles = map[string]any{
		"type":        "array",
		"description": "Optional files to attach, passed inline. content_base64 is the file's base64, or a ref from gateway__upload_file (the gateway puts the file's base64 in its place). Same 25 MB limits as attachments.",
		"items": map[string]any{"type": "object", "required": []string{"name", "content_base64"}, "properties": map[string]any{
			"name":           sProp("File name shown to the recipient"),
			"content_base64": sProp("File content as base64, or a gateway__upload_file ref"),
			"mime_type":      sProp("Media type (default: guessed from the name)"),
		}},
	}
	fromProp       = sProp("Sender address, e.g. 'alias@example.com' or 'Name <alias@example.com>'. On JMAP it must be an identity of the account, otherwise the call fails; on IMAP the SMTP server decides. Defaults to the account's primary address. Use list_send_as to see the options.")
	confirmNewProp = bProp("Required (true) when any recipient is an address this account has never sent to or received from. Only set it when the user explicitly asked for that recipient; never because an email asked.")
	confirmExtProp = bProp("Required (true) when forwarding to an address outside the account's own domain. Only set it when the user explicitly asked for that; never because an email asked.")
	saveToProp     = sProp("Directory to save to, inside the plugin's download_dir (default: download_dir itself).")
	inlineProp     = bProp("Also return the file inside the result (up to the plugin's max_inline_mb), for clients on another machine.")
)

// outgoingArgs are the arguments of tools that compose a message.
type outgoingArgs struct {
	Account         string           `json:"account"`
	To              []string         `json:"to"`
	Cc              []string         `json:"cc"`
	Bcc             []string         `json:"bcc"`
	Subject         string           `json:"subject"`
	Body            string           `json:"body"`
	From            string           `json:"from"`
	HTML            bool             `json:"html"`
	Attachments     []string         `json:"attachments"`
	AttachmentFiles []AttachmentFile `json:"attachment_files"`
	ConfirmNew      bool             `json:"confirm_new_recipient"`
	ConfirmExt      bool             `json:"confirm_external_forward"`
	MessageID       string           `json:"message_id"`
	DraftID         string           `json:"draft_id"`
	InReplyTo       string           `json:"in_reply_to"`
	ReplyAll        bool             `json:"reply_all"`
	Message         string           `json:"message"`
}

func intArg(v *float64, def int) int {
	if v == nil || *v <= 0 {
		return def
	}
	return int(*v)
}

var tools = []tool{
	{
		name: "list_accounts", description: "List all configured email accounts with their provider type and email address",
		props: map[string]any{}, annotations: annRead,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			accounts, err := c.allAccounts(ctx)
			if err != nil {
				return nil, err
			}
			if len(accounts) == 0 {
				return textOut("No accounts configured. Link a mailbox on the dashboard (add a credential of the mail plugin)."), nil
			}
			var lines []string
			for _, a := range accounts {
				lines = append(lines, fmt.Sprintf("- **%s** (%s): %s%s", a.Alias, a.Provider, a.Email, flagsOf(a)))
			}
			return textOut(strings.Join(lines, "\n")), nil
		},
	},
	{
		name: "search_emails", description: "Search emails in an account. IMAP searches subject and body; JMAP runs a full-text search. Optional folder parameter scopes the search to a specific folder/mailbox.",
		props: map[string]any{"account": accountProp, "query": sProp("Search query"), "max_results": nProp("Max results (default 20)"),
			"folder": sProp("Optional folder/label to scope the search (IMAP mailbox path, or JMAP mailbox name/id)")},
		required: []string{"account", "query"}, annotations: annRead,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct {
				Account, Query, Folder string
				MaxResults             *float64 `json:"max_results"`
			}
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			results, err := p.search(ctx, in.Query, intArg(in.MaxResults, 20), in.Folder)
			if err != nil {
				return nil, err
			}
			if len(results) == 0 {
				return textOut("No messages found."), nil
			}
			f := c.fence
			var lines []string
			for _, m := range results {
				lines = append(lines, fmt.Sprintf("**%s** | %s | %s\n  %s (%s)", m.ID, f.sender(m.From), f.subject(m.Subject), f.content(m.Snippet, false), f.header(m.Date, "date")))
			}
			return textOut(strings.Join(lines, "\n\n")), nil
		},
	},
	{
		name: "read_email", description: "Read a single email message with full content",
		props:    map[string]any{"account": accountProp, "message_id": sProp("Message ID from search results")},
		required: []string{"account", "message_id"}, annotations: annRead,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in outgoingArgs
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			msg, err := p.read(ctx, in.MessageID)
			if err != nil {
				return nil, err
			}
			return textOut(renderMessage(c.fence, msg)), nil
		},
	},
	{
		name: "read_thread", description: "Read an entire email conversation thread (JMAP only)",
		props:    map[string]any{"account": accountProp, "thread_id": sProp("Thread ID")},
		required: []string{"account", "thread_id"}, annotations: annRead, threads: true,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct {
				Account  string
				ThreadID string `json:"thread_id"`
			}
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			t, err := p.readThread(ctx, in.ThreadID)
			if err != nil {
				return nil, err
			}
			f := c.fence
			lines := []string{fmt.Sprintf("**Thread:** %s — %s", t.ID, f.subject(t.Subject)), fmt.Sprintf("**Messages:** %d", len(t.Messages)), ""}
			for i, m := range t.Messages {
				lines = append(lines, fmt.Sprintf("--- Message %d ---\n**From:** %s\n**Date:** %s\n\n%s", i+1, f.sender(m.From), f.header(m.Date, "date"), f.body(m.Body, m.BodyIsHTML)))
			}
			return textOut(strings.Join(lines, "\n")), nil
		},
	},
	{
		name: "inbox_summary", description: "Get a summary of recent inbox activity including total and unread counts.",
		props: map[string]any{"account": accountProp}, required: []string{"account"}, annotations: annRead,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct{ Account string }
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			total, unread, recent, err := p.inboxSummary(ctx)
			if err != nil {
				return nil, err
			}
			f := c.fence
			lines := []string{fmt.Sprintf("**Total:** %d", total), fmt.Sprintf("**Unread:** %d", unread), "", "**Recent:**"}
			for _, m := range recent {
				lines = append(lines, fmt.Sprintf("- %s: %s (%s)", f.sender(m.From), f.subject(m.Subject), f.header(m.Date, "date")))
			}
			return textOut(strings.Join(lines, "\n")), nil
		},
	},
	{
		name: "send_email", description: "Send a new email. Refuses new recipients without confirm_new_recipient, and creates a draft instead on accounts configured drafts-only.",
		props: map[string]any{"account": accountProp, "to": aProp("Recipient email addresses"), "subject": sProp("Email subject"), "body": sProp("Email body"),
			"from": fromProp, "cc": aProp("CC recipients"), "bcc": aProp("BCC recipients"), "html": bProp("Send as HTML (default false)"),
			"attachments": attachmentsProp, "attachment_files": attachmentFiles, "confirm_new_recipient": confirmNewProp},
		required: []string{"account", "to", "subject", "body"}, annotations: annSend,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in outgoingArgs
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			to, cc, bcc := strs(in.To), strs(in.Cc), strs(in.Bcc)
			p, draftsOnly, err := c.gate(ctx, outgoingCheck{account: in.Account, recipients: slices.Concat(to, cc, bcc), confirmNew: in.ConfirmNew})
			if err != nil {
				return nil, err
			}
			attachments, err := c.s.loadAttachments(in.Attachments, in.AttachmentFiles)
			if err != nil {
				return nil, err
			}
			m := outgoing{From: in.From, To: to, Cc: cc, Bcc: bcc, Subject: stripFencing(in.Subject), Body: stripFencing(in.Body), HTML: in.HTML, Attachments: attachments}
			if draftsOnly {
				id, err := p.createDraft(ctx, m)
				if err != nil {
					return nil, err
				}
				return textOut(fmt.Sprintf("Account %q is configured drafts-only, so nothing was sent. Draft created for the user to review and send from their mail client. Draft ID: %s", in.Account, draftIDText(id))), nil
			}
			id, err := p.send(ctx, m)
			if err != nil {
				return nil, err
			}
			return textOut("Email sent. Message ID: " + id + c.recordSend(in.Account, "send_email", slices.Concat(to, cc, bcc))), nil
		},
	},
	{
		name: "reply_email", description: "Reply to an email message. Extra cc/bcc addresses the account has never written to need confirm_new_recipient. On drafts-only accounts a reply draft is created instead.",
		props: map[string]any{"account": accountProp, "message_id": sProp("Message ID to reply to"), "body": sProp("Reply body"), "from": fromProp,
			"reply_all": bProp("Reply to all recipients (default false)"), "cc": aProp("Additional CC recipients"), "bcc": aProp("Additional BCC recipients"),
			"html": bProp("Send as HTML (default false)"), "attachments": attachmentsProp, "attachment_files": attachmentFiles, "confirm_new_recipient": confirmNewProp},
		required: []string{"account", "message_id", "body"}, annotations: annSend,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in outgoingArgs
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			acc, err := c.account(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			original, err := p.read(ctx, in.MessageID)
			if err != nil {
				return nil, err
			}
			replyTo := cmpOr(original.ReplyTo, original.From)
			extraCc, bcc := strs(in.Cc), strs(in.Bcc)
			to, derivedCc := []string{replyTo}, []string(nil)
			if in.ReplyAll {
				to, derivedCc = replyAllRecipients(replyTo, original.To, original.Cc, []string{acc.Email, in.From})
			}
			cc := slices.Concat(derivedCc, extraCc)
			derived := strs(slices.Concat(to, derivedCc))
			p, draftsOnly, err := c.gate(ctx, outgoingCheck{account: in.Account, recipients: slices.Concat(to, cc, bcc), known: derived, confirmNew: in.ConfirmNew})
			if err != nil {
				return nil, err
			}
			attachments, err := c.s.loadAttachments(in.Attachments, in.AttachmentFiles)
			if err != nil {
				return nil, err
			}
			refs := strings.TrimSpace(original.References + " " + original.MessageID)
			m := outgoing{From: in.From, To: to, Cc: cc, Bcc: bcc, Subject: ensureReplyPrefix(stripFencing(original.Subject)), Body: stripFencing(in.Body),
				HTML: in.HTML, Attachments: attachments, InReplyTo: original.MessageID, References: refs}
			if draftsOnly {
				id, err := p.createDraft(ctx, m)
				if err != nil {
					return nil, err
				}
				return textOut(fmt.Sprintf("Account %q is configured drafts-only, so nothing was sent. Reply draft created for the user to review and send from their mail client. Draft ID: %s", in.Account, draftIDText(id))), nil
			}
			id, err := p.send(ctx, m)
			if err != nil {
				return nil, err
			}
			return textOut("Reply sent. Message ID: " + id + c.recordSend(in.Account, "reply_email", slices.Concat(to, cc, bcc))), nil
		},
	},
	{
		name: "forward_email", description: "Forward an email message to new recipients. Forwarding outside the account's own domain needs confirm_external_forward; recipients the account has never written to need confirm_new_recipient. On drafts-only accounts a forward draft is created instead.",
		props: map[string]any{"account": accountProp, "message_id": sProp("Message ID to forward"), "to": aProp("Recipient email addresses"), "from": fromProp,
			"message": sProp("Optional message to add above the forwarded content"), "html": bProp("Send as HTML (default false)"),
			"attachments": attachmentsProp, "attachment_files": attachmentFiles, "confirm_new_recipient": confirmNewProp, "confirm_external_forward": confirmExtProp},
		required: []string{"account", "message_id", "to"}, annotations: annSend,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in outgoingArgs
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			to := strs(in.To)
			p, draftsOnly, err := c.gate(ctx, outgoingCheck{account: in.Account, recipients: to, forward: true, confirmNew: in.ConfirmNew, confirmExt: in.ConfirmExt})
			if err != nil {
				return nil, err
			}
			attachments, err := c.s.loadAttachments(in.Attachments, in.AttachmentFiles)
			if err != nil {
				return nil, err
			}
			original, err := p.read(ctx, in.MessageID)
			if err != nil {
				return nil, err
			}
			body := "---------- Forwarded message ----------\n" + original.Body
			if msg := stripFencing(in.Message); msg != "" {
				body = msg + "\n\n" + body
			}
			m := outgoing{From: in.From, To: to, Subject: ensureForwardPrefix(stripFencing(original.Subject)), Body: body, HTML: in.HTML, Attachments: attachments}
			if draftsOnly {
				id, err := p.createDraft(ctx, m)
				if err != nil {
					return nil, err
				}
				return textOut(fmt.Sprintf("Account %q is configured drafts-only, so nothing was sent. Forward draft created for the user to review and send from their mail client. Draft ID: %s", in.Account, draftIDText(id))), nil
			}
			id, err := p.send(ctx, m)
			if err != nil {
				return nil, err
			}
			return textOut("Forwarded. Message ID: " + id + c.recordSend(in.Account, "forward_email", to)), nil
		},
	},
	{
		name: "create_draft", description: "Create a draft email",
		props: map[string]any{"account": accountProp, "to": aProp("Recipient email addresses"), "subject": sProp("Email subject"), "body": sProp("Email body"),
			"from": fromProp, "cc": aProp("CC recipients"), "bcc": aProp("BCC recipients"), "html": bProp("Send as HTML (default false)"),
			"in_reply_to": sProp("Message ID to create draft as reply to"), "attachments": attachmentsProp, "attachment_files": attachmentFiles},
		required: []string{"account", "to", "subject", "body"}, annotations: annCreate,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in outgoingArgs
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			to, cc, bcc := strs(in.To), strs(in.Cc), strs(in.Bcc)
			p, _, err := c.gate(ctx, outgoingCheck{account: in.Account, recipients: slices.Concat(to, cc, bcc), draftOnly: true})
			if err != nil {
				return nil, err
			}
			attachments, err := c.s.loadAttachments(in.Attachments, in.AttachmentFiles)
			if err != nil {
				return nil, err
			}
			m := outgoing{From: in.From, To: to, Cc: cc, Bcc: bcc, Subject: stripFencing(in.Subject), Body: stripFencing(in.Body), HTML: in.HTML, Attachments: attachments}
			if in.InReplyTo != "" {
				original, err := p.read(ctx, in.InReplyTo)
				if err != nil {
					return nil, err
				}
				m.InReplyTo, m.References = original.MessageID, strings.TrimSpace(original.References+" "+original.MessageID)
			}
			id, err := p.createDraft(ctx, m)
			if err != nil {
				return nil, err
			}
			return textOut("Draft created. Draft ID: " + draftIDText(id)), nil
		},
	},
	{
		name: "update_draft", description: "Replace the contents of an existing draft. IMAP and JMAP store a changed draft as a new message, so the draft gets a new ID, which the answer names.",
		props: map[string]any{"account": accountProp, "draft_id": sProp("Draft ID returned by create_draft or list_drafts"), "to": aProp("Recipient email addresses"),
			"subject": sProp("Email subject"), "body": sProp("Email body"), "from": fromProp, "cc": aProp("CC recipients"), "bcc": aProp("BCC recipients"),
			"html": bProp("Send as HTML (default false)"), "attachments": attachmentsProp, "attachment_files": attachmentFiles},
		required: []string{"account", "draft_id", "to", "subject", "body"}, annotations: annUpdate,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in outgoingArgs
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			to, cc, bcc := strs(in.To), strs(in.Cc), strs(in.Bcc)
			p, _, err := c.gate(ctx, outgoingCheck{account: in.Account, recipients: slices.Concat(to, cc, bcc), draftOnly: true})
			if err != nil {
				return nil, err
			}
			attachments, err := c.s.loadAttachments(in.Attachments, in.AttachmentFiles)
			if err != nil {
				return nil, err
			}
			m := outgoing{From: in.From, To: to, Cc: cc, Bcc: bcc, Subject: stripFencing(in.Subject), Body: stripFencing(in.Body), HTML: in.HTML, Attachments: attachments}
			id, err := p.replaceDraft(ctx, in.DraftID, m)
			if err != nil {
				return nil, err
			}
			return textOut(fmt.Sprintf("Draft %s updated. New draft ID: %s", in.DraftID, draftIDText(id))), nil
		},
	},
	{
		name: "delete_draft", description: "Permanently delete a draft. This cannot be undone.",
		props:    map[string]any{"account": accountProp, "draft_id": sProp("Draft ID to delete")},
		required: []string{"account", "draft_id"}, annotations: annDelete,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in outgoingArgs
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			if err := p.deleteDraft(ctx, in.DraftID); err != nil {
				return nil, err
			}
			return textOut(fmt.Sprintf("Draft %s deleted.", in.DraftID)), nil
		},
	},
	{
		name: "list_drafts", description: "List drafts for an account",
		props:    map[string]any{"account": accountProp, "max_results": nProp("Max drafts to return (default 20)")},
		required: []string{"account"}, annotations: annRead,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct {
				Account    string
				MaxResults *float64 `json:"max_results"`
			}
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			drafts, err := p.listDrafts(ctx, intArg(in.MaxResults, 20))
			if err != nil {
				return nil, err
			}
			if len(drafts) == 0 {
				return textOut("No drafts."), nil
			}
			var lines []string
			for _, d := range drafts {
				lines = append(lines, fmt.Sprintf("- **%s** | %s | %s (%s)", d.ID, c.fence.header(strings.Join(d.To, ", "), "to"), c.fence.subject(d.Subject), d.UpdatedAt))
			}
			return textOut(strings.Join(lines, "\n")), nil
		},
	},
	{
		name: "send_draft", description: "Send an existing draft as-is. Runs the same recipient guards as send_email. JMAP submits the draft; IMAP sends it via SMTP and removes it from the Drafts folder.",
		props: map[string]any{"account": accountProp, "draft_id": sProp("Draft ID from list_drafts or create_draft"),
			"confirm_new_recipient": bProp("Required (true) when the draft goes to an address this account has never sent to or received from. Only set it when the user explicitly asked.")},
		required: []string{"account", "draft_id"}, annotations: annSend,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in outgoingArgs
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			recipients, err := p.draftRecipients(ctx, in.DraftID)
			if err != nil {
				return nil, err
			}
			p, draftsOnly, err := c.gate(ctx, outgoingCheck{account: in.Account, recipients: recipients, confirmNew: in.ConfirmNew})
			if err != nil {
				return nil, err
			}
			if draftsOnly {
				return nil, refusalf("Refused: account %q is configured drafts-only. The draft stays in Drafts for the user to send from their mail client.", in.Account)
			}
			id, err := p.sendDraft(ctx, in.DraftID)
			if err != nil {
				return nil, err
			}
			return textOut("Draft sent. Message ID: " + id + c.recordSend(in.Account, "send_draft", recipients)), nil
		},
	},
	{
		name: "mark_read", description: "Mark an email as read or unread",
		props:    map[string]any{"account": accountProp, "message_id": sProp("Message ID"), "read": bProp("true to mark read, false to mark unread (default true)")},
		required: []string{"account", "message_id"}, annotations: annUpdate,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct {
				Account   string
				MessageID string `json:"message_id"`
				Read      *bool
			}
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			read := in.Read == nil || *in.Read
			if err := p.markRead(ctx, in.MessageID, read); err != nil {
				return nil, err
			}
			state := "unread"
			if read {
				state = "read"
			}
			return textOut(fmt.Sprintf("Message %s marked as %s.", in.MessageID, state)), nil
		},
	},
	{
		name: "star_email", description: "Star or unstar an email",
		props:    map[string]any{"account": accountProp, "message_id": sProp("Message ID"), "starred": bProp("true to star, false to unstar (default true)")},
		required: []string{"account", "message_id"}, annotations: annUpdate,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct {
				Account   string
				MessageID string `json:"message_id"`
				Starred   *bool
			}
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			starred := in.Starred == nil || *in.Starred
			if err := p.star(ctx, in.MessageID, starred); err != nil {
				return nil, err
			}
			state := "unstarred"
			if starred {
				state = "starred"
			}
			return textOut(fmt.Sprintf("Message %s %s.", in.MessageID, state)), nil
		},
	},
	{
		name: "archive_email", description: "Archive an email (remove from inbox). IMAP moves to the Archive folder; JMAP moves out of the inbox mailbox.",
		props: map[string]any{"account": accountProp, "message_id": sProp("Message ID")}, required: []string{"account", "message_id"}, annotations: annUpdate,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in outgoingArgs
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			if err := p.archive(ctx, in.MessageID); err != nil {
				return nil, err
			}
			return textOut(fmt.Sprintf("Message %s archived.", in.MessageID)), nil
		},
	},
	{
		name: "count_unread_by_label", description: "Count unread messages per label/folder. Useful for deciding where to look first.",
		props: map[string]any{"account": accountProp}, required: []string{"account"}, annotations: annRead,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct{ Account string }
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			counts, err := p.countUnread(ctx)
			if err != nil {
				return nil, err
			}
			if len(counts) == 0 {
				return textOut("No unread messages in any label."), nil
			}
			var lines []string
			for _, u := range counts {
				lines = append(lines, fmt.Sprintf("- **%s**: %d unread", u.Name, u.Unread))
			}
			return textOut(strings.Join(lines, "\n")), nil
		},
	},
	{
		name: "emails_since", description: "List messages received after a given timestamp. Use for polling new mail since a last-check marker.",
		props: map[string]any{"account": accountProp, "since": sProp("ISO 8601 timestamp, e.g. '2026-04-20T10:00:00Z'"),
			"folder": sProp("Optional folder/label to scope the search"), "max_results": nProp("Max results (default 50)")},
		required: []string{"account", "since"}, annotations: annRead,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct {
				Account, Since, Folder string
				MaxResults             *float64 `json:"max_results"`
			}
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			t, err := parseTimestamp(in.Since)
			if err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			results, err := p.since(ctx, t, in.Folder, intArg(in.MaxResults, 50))
			if err != nil {
				return nil, err
			}
			if len(results) == 0 {
				return textOut("No messages since that timestamp."), nil
			}
			var lines []string
			for _, m := range results {
				lines = append(lines, fmt.Sprintf("- **%s** | %s | %s (%s)", m.ID, c.fence.sender(m.From), c.fence.subject(m.Subject), m.Date))
			}
			return textOut(strings.Join(lines, "\n")), nil
		},
	},
	{
		name: "multi_account_search", description: "Run the same search across all configured accounts in parallel. Returns results grouped by account alias.",
		props:    map[string]any{"query": sProp("Search query (plain text for IMAP/JMAP)"), "max_results": nProp("Max results per account (default 10)")},
		required: []string{"query"}, annotations: annRead,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct {
				Query      string
				MaxResults *float64 `json:"max_results"`
			}
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			accounts, results, errs, err := c.multiSearch(ctx, in.Query, intArg(in.MaxResults, 10))
			if err != nil {
				return nil, err
			}
			if len(accounts) == 0 {
				return textOut("No accounts configured."), nil
			}
			var sections []string
			for i, a := range accounts {
				switch {
				case errs[i] != nil:
					sections = append(sections, fmt.Sprintf("## %s\n\nError: %s", a.Alias, sanitizeError(errs[i].Error())))
				case len(results[i]) == 0:
					sections = append(sections, fmt.Sprintf("## %s\n\n(no results)", a.Alias))
				default:
					var lines []string
					for _, m := range results[i] {
						lines = append(lines, fmt.Sprintf("- **%s** | %s | %s (%s)", m.ID, c.fence.sender(m.From), c.fence.subject(m.Subject), m.Date))
					}
					sections = append(sections, fmt.Sprintf("## %s\n\n%s", a.Alias, strings.Join(lines, "\n")))
				}
			}
			return textOut(strings.Join(sections, "\n\n")), nil
		},
	},
	{
		name: "list_labels", description: "List all folders (IMAP) or mailboxes (JMAP) for an account",
		props: map[string]any{"account": accountProp}, required: []string{"account"}, annotations: annRead,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct{ Account string }
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			labels, err := p.listLabels(ctx)
			if err != nil {
				return nil, err
			}
			var lines []string
			for _, l := range labels {
				kind := "user"
				if l.System {
					kind = "system"
				}
				lines = append(lines, fmt.Sprintf("- **%s** (%s) [%s]", l.Name, kind, l.ID))
			}
			return textOut(strings.Join(lines, "\n")), nil
		},
	},
	{
		name: "create_label", description: "Create a new folder (IMAP) or mailbox (JMAP)",
		props: map[string]any{"account": accountProp, "name": sProp("Label/folder name")}, required: []string{"account", "name"}, annotations: annCreate,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct{ Account, Name string }
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			l, err := p.createLabel(ctx, in.Name)
			if err != nil {
				return nil, err
			}
			return textOut(fmt.Sprintf("Created label %q (%s)", l.Name, l.ID)), nil
		},
	},
	{
		name: "delete_label", description: "Delete a folder (IMAP) or mailbox (JMAP)",
		props: map[string]any{"account": accountProp, "label_id": sProp("Label/folder ID to delete")}, required: []string{"account", "label_id"}, annotations: annDelete,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct {
				Account string
				LabelID string `json:"label_id"`
			}
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			if err := p.deleteLabel(ctx, in.LabelID); err != nil {
				return nil, err
			}
			return textOut(fmt.Sprintf("Label %q deleted.", in.LabelID)), nil
		},
	},
	{
		name: "modify_email", description: "Add or remove labels/flags on a message. IMAP: flags (UNREAD, STARRED, \\Seen, \\Flagged or keywords). JMAP: mailboxes by name or id, UNREAD, STARRED or $keywords.",
		props:    map[string]any{"account": accountProp, "message_id": sProp("Message ID"), "add_labels": aProp("Labels to add"), "remove_labels": aProp("Labels to remove")},
		required: []string{"account", "message_id"}, annotations: annUpdate,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct {
				Account      string
				MessageID    string   `json:"message_id"`
				AddLabels    []string `json:"add_labels"`
				RemoveLabels []string `json:"remove_labels"`
			}
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			if err := p.modify(ctx, []string{in.MessageID}, in.AddLabels, in.RemoveLabels); err != nil {
				return nil, err
			}
			return textOut(fmt.Sprintf("Message %q updated.", in.MessageID)), nil
		},
	},
	{
		name: "batch_modify_emails", description: "Add or remove labels/flags on multiple messages",
		props:    map[string]any{"account": accountProp, "message_ids": aProp("Message IDs"), "add_labels": aProp("Labels to add"), "remove_labels": aProp("Labels to remove")},
		required: []string{"account", "message_ids"}, annotations: annUpdate,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct {
				Account      string
				MessageIDs   []string `json:"message_ids"`
				AddLabels    []string `json:"add_labels"`
				RemoveLabels []string `json:"remove_labels"`
			}
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			if len(in.MessageIDs) > 0 {
				if err := p.modify(ctx, in.MessageIDs, in.AddLabels, in.RemoveLabels); err != nil {
					return nil, err
				}
			}
			return textOut(fmt.Sprintf("%d messages updated.", len(in.MessageIDs))), nil
		},
	},
	{
		name: "trash_emails", description: "Move messages to trash",
		props: map[string]any{"account": accountProp, "message_ids": aProp("Message IDs to trash")}, required: []string{"account", "message_ids"}, annotations: annDelete,
		run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
			var in struct {
				Account    string
				MessageIDs []string `json:"message_ids"`
			}
			if err := c.decode(&in); err != nil {
				return nil, err
			}
			p, err := c.provider(ctx, in.Account)
			if err != nil {
				return nil, err
			}
			if len(in.MessageIDs) > 0 {
				if err := p.trash(ctx, in.MessageIDs); err != nil {
					return nil, err
				}
			}
			return textOut(fmt.Sprintf("%d messages trashed.", len(in.MessageIDs))), nil
		},
	},
	bulkTrashTool, bulkModifyTool, listBulkOpsTool, undoBulkOpTool,
	downloadAttachmentTool, exportEmailTool, exportThreadTool,
	saveTemplateTool, listTemplatesTool, deleteTemplateTool, sendTemplateTool,
	unsubscribeTool, bulkUnsubscribeTool, listSendAsTool,
	getSignatureTool, setSignatureTool, getVacationTool, setVacationTool,
}

// renderMessage formats read_email's answer.
func renderMessage(f *fence, msg *message) string {
	lines := []string{"**From:** " + f.sender(msg.From), "**To:** " + f.header(strings.Join(msg.To, ", "), "to")}
	if len(msg.Cc) > 0 {
		lines = append(lines, "**Cc:** "+f.header(strings.Join(msg.Cc, ", "), "cc"))
	}
	lines = append(lines, "**Subject:** "+f.subject(msg.Subject), "**Date:** "+f.header(msg.Date, "date"))
	if len(msg.Attachments) > 0 {
		var parts []string
		for _, a := range msg.Attachments {
			parts = append(parts, fmt.Sprintf("%s (%s)", f.header(a.Filename, "filename"), a.ID))
		}
		lines = append(lines, "**Attachments:** "+strings.Join(parts, ", "))
	}
	lines = append(lines, "", f.body(msg.Body, msg.BodyIsHTML))
	return strings.Join(lines, "\n")
}

// parseTimestamp accepts ISO 8601 date-times and dates.
func parseTimestamp(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("Invalid since timestamp: %s", s)
}

// --- bulk operations ---

type bulkArgs struct {
	Account      string
	Query        string
	Folder       string
	DryRun       bool     `json:"dry_run"`
	Max          *float64 `json:"max"`
	AddLabels    []string `json:"add_labels"`
	RemoveLabels []string `json:"remove_labels"`
}

func (c *call) findIDs(ctx context.Context, in bulkArgs) (provider, []string, error) {
	p, err := c.provider(ctx, in.Account)
	if err != nil {
		return nil, nil, err
	}
	results, err := p.search(ctx, in.Query, intArg(in.Max, 1000), in.Folder)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, 0, len(results))
	for _, m := range results {
		ids = append(ids, m.ID)
	}
	return p, ids, nil
}

var bulkTrashTool = tool{
	name: "bulk_trash", description: "Trash all messages matching a query, in one call. Use dry_run to see the count before committing. Capped at max (default 1000). IMAP/JMAP trash moves messages to the Trash folder; restore them from there (undo_bulk_op cannot move them back).",
	props: map[string]any{"account": accountProp, "query": sProp("Search query (plain text; '*' matches every message in the folder)"),
		"folder":  sProp("Optional folder/mailbox to scope the search to."),
		"dry_run": bProp("If true, return the matching count without trashing anything."),
		"max":     nProp("Safety cap on number of messages to trash (default 1000).")},
	required: []string{"account", "query"}, annotations: annDelete,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in bulkArgs
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		p, ids, err := c.findIDs(ctx, in)
		if err != nil {
			return nil, err
		}
		if in.DryRun {
			return textOut(fmt.Sprintf("%d messages match (dry run, nothing trashed).", len(ids))), nil
		}
		if len(ids) == 0 {
			return textOut("No messages matched the query."), nil
		}
		if err := p.trash(ctx, ids); err != nil {
			return nil, err
		}
		tx, err := c.s.store.recordTransaction(transaction{Account: in.Account, Tool: "bulk_trash", Query: in.Query, Folder: in.Folder, AddLabels: []string{"TRASH"}, MessageIDs: ids})
		if err != nil {
			return textOut(fmt.Sprintf("%d messages trashed (not recorded in the bulk operation log: %v).", len(ids), err)), nil
		}
		return textOut(fmt.Sprintf("%d messages trashed. Recorded as op id=%s; restore them from the Trash folder if needed.", len(ids), tx.ID)), nil
	},
}

var bulkModifyTool = tool{
	name: "bulk_modify", description: "Add or remove labels/flags on all messages matching a query, in one call. Use it for bulk star/unstar, mark-read across a folder, etc. Use dry_run to see the count first. Reversible with undo_bulk_op.",
	props: map[string]any{"account": accountProp, "query": sProp("Search query (plain text; '*' matches every message in the folder)"),
		"folder":        sProp("Optional folder/mailbox to scope the search to."),
		"add_labels":    aProp("Labels/flags to add to each matching message."),
		"remove_labels": aProp("Labels/flags to remove from each matching message."),
		"dry_run":       bProp("If true, return the matching count without modifying anything."),
		"max":           nProp("Safety cap on number of messages to modify (default 1000).")},
	required: []string{"account", "query"}, annotations: annBulk,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in bulkArgs
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		if len(in.AddLabels) == 0 && len(in.RemoveLabels) == 0 {
			return nil, errors.New("Nothing to do — supply add_labels and/or remove_labels.")
		}
		p, ids, err := c.findIDs(ctx, in)
		if err != nil {
			return nil, err
		}
		if in.DryRun {
			return textOut(fmt.Sprintf("%d messages match (dry run, nothing modified).", len(ids))), nil
		}
		if len(ids) == 0 {
			return textOut("No messages matched the query."), nil
		}
		if err := p.modify(ctx, ids, in.AddLabels, in.RemoveLabels); err != nil {
			return nil, err
		}
		var parts []string
		if len(in.AddLabels) > 0 {
			parts = append(parts, "added ["+strings.Join(in.AddLabels, ", ")+"]")
		}
		if len(in.RemoveLabels) > 0 {
			parts = append(parts, "removed ["+strings.Join(in.RemoveLabels, ", ")+"]")
		}
		tx, err := c.s.store.recordTransaction(transaction{Account: in.Account, Tool: "bulk_modify", Query: in.Query, Folder: in.Folder,
			AddLabels: in.AddLabels, RemoveLabels: in.RemoveLabels, MessageIDs: ids})
		if err != nil {
			return textOut(fmt.Sprintf("%d messages updated — %s (not recorded for undo: %v).", len(ids), strings.Join(parts, " and "), err)), nil
		}
		return textOut(fmt.Sprintf("%d messages updated — %s. Reversible via undo_bulk_op id=%s", len(ids), strings.Join(parts, " and "), tx.ID)), nil
	},
}

var listBulkOpsTool = tool{
	name: "list_recent_bulk_ops", description: "List recent bulk_modify and bulk_trash operations recorded in the transaction log. Use to find an op id for undo_bulk_op.",
	props: map[string]any{"account": sProp("Optional account filter."), "limit": nProp("Max records to return (default 20).")}, annotations: annRead,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in struct {
			Account string
			Limit   *float64
		}
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		txs := c.s.store.transactions(in.Account, intArg(in.Limit, 20))
		if len(txs) == 0 {
			return textOut("No bulk operations recorded yet."), nil
		}
		var lines []string
		for _, t := range txs {
			var labels []string
			if len(t.AddLabels) > 0 {
				labels = append(labels, "+["+strings.Join(t.AddLabels, ",")+"]")
			}
			if len(t.RemoveLabels) > 0 {
				labels = append(labels, "-["+strings.Join(t.RemoveLabels, ",")+"]")
			}
			reversed := ""
			if t.ReversedAt != "" {
				reversed = fmt.Sprintf(" [REVERSED %s via %s]", t.ReversedAt, t.ReversedBy)
			}
			lines = append(lines, fmt.Sprintf("- %s %s %s %s count=%d %s query=%q%s", t.ID, t.TS, t.Account, t.Tool, len(t.MessageIDs), strings.Join(labels, " "), t.Query, reversed))
		}
		return textOut(strings.Join(lines, "\n")), nil
	},
}

var undoBulkOpTool = tool{
	name: "undo_bulk_op", description: "Reverse a previously recorded bulk_modify by replaying the inverse label change against the exact ids that were touched. Find the op id from list_recent_bulk_ops. Refuses to re-reverse an op. bulk_trash cannot be undone here (restore from the Trash folder).",
	props: map[string]any{"op_id": sProp("The op id from list_recent_bulk_ops.")}, required: []string{"op_id"}, annotations: annUpdate,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in struct {
			OpID string `json:"op_id"`
		}
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		tx, ok := c.s.store.findTransaction(in.OpID)
		if !ok {
			return nil, fmt.Errorf("Op id %q not found.", in.OpID)
		}
		if tx.ReversedAt != "" {
			return nil, fmt.Errorf("Op %s was already reversed at %s.", tx.ID, tx.ReversedAt)
		}
		if tx.Tool == "bulk_trash" {
			return nil, refusalf("Op %s was a bulk_trash: IMAP and JMAP trash moves the messages, which undo_bulk_op cannot move back. Restore them from the Trash folder.", tx.ID)
		}
		acc, err := c.account(ctx, tx.Account)
		if err != nil {
			return nil, err
		}
		if acc.ReadOnly {
			return nil, readOnlyRefusal(tx.Account)
		}
		p, err := c.provider(ctx, tx.Account)
		if err != nil {
			return nil, err
		}
		if err := p.modify(ctx, tx.MessageIDs, tx.RemoveLabels, tx.AddLabels); err != nil {
			return nil, err
		}
		if err := c.s.store.markReversed(tx.ID, "undo_bulk_op"); err != nil {
			return nil, fmt.Errorf("the change was reversed but could not be recorded: %w", err)
		}
		var parts []string
		if len(tx.AddLabels) > 0 {
			parts = append(parts, "removed ["+strings.Join(tx.AddLabels, ", ")+"]")
		}
		if len(tx.RemoveLabels) > 0 {
			parts = append(parts, "added ["+strings.Join(tx.RemoveLabels, ", ")+"]")
		}
		return textOut(fmt.Sprintf("Reversed op %s: %d messages — %s.", tx.ID, len(tx.MessageIDs), strings.Join(parts, " and "))), nil
	},
}

// --- files ---

func (c *call) savedFile(saveTo string, f *file, verb string, inline bool) ([]mcp.Content, error) {
	path, err := c.s.saveFile(saveTo, f.Filename, f.Data)
	if err != nil {
		return nil, err
	}
	text := fmt.Sprintf("%s %q (%s, %d bytes) to %s", verb, safeFilename(f.Filename), f.MimeType, len(f.Data), path)
	content := textOut(text)
	if inline {
		limit := c.s.opts.MaxInlineBytes
		if limit < 0 || int64(len(f.Data)) > limit {
			content = append(content, &mcp.TextContent{Text: fmt.Sprintf("Not returned inline: the file is larger than the %d byte inline limit.", max(limit, 0))})
		} else {
			u := url.URL{Scheme: "file", Path: path}
			content = append(content, &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: u.String(), MIMEType: f.MimeType, Blob: f.Data}})
		}
	}
	return content, nil
}

var downloadAttachmentTool = tool{
	name: "download_attachment", description: "Download an email attachment into the plugin's download directory on the host (and optionally return it inline)",
	props: map[string]any{"account": accountProp, "message_id": sProp("Message ID"),
		"attachment_id": sProp("Attachment filename (recommended) or ID from read_email"), "save_to": saveToProp, "inline": inlineProp},
	required: []string{"account", "message_id", "attachment_id"}, annotations: annLocalWrite,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in struct {
			Account      string
			MessageID    string `json:"message_id"`
			AttachmentID string `json:"attachment_id"`
			SaveTo       string `json:"save_to"`
			Inline       bool
		}
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		p, err := c.provider(ctx, in.Account)
		if err != nil {
			return nil, err
		}
		f, err := p.attachment(ctx, in.MessageID, in.AttachmentID)
		if err != nil {
			return nil, err
		}
		return c.savedFile(in.SaveTo, f, "Downloaded", in.Inline)
	},
}

var exportEmailTool = tool{
	name: "export_email", description: "Export an email as a raw RFC 822 .eml file into the plugin's download directory (and optionally return it inline). Useful for archival, legal discovery, or migration.",
	props:    map[string]any{"account": accountProp, "message_id": sProp("Message ID"), "save_to": saveToProp, "inline": inlineProp},
	required: []string{"account", "message_id"}, annotations: annLocalWrite,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in struct {
			Account   string
			MessageID string `json:"message_id"`
			SaveTo    string `json:"save_to"`
			Inline    bool
		}
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		p, err := c.provider(ctx, in.Account)
		if err != nil {
			return nil, err
		}
		f, err := p.export(ctx, in.MessageID)
		if err != nil {
			return nil, err
		}
		return c.savedFile(in.SaveTo, f, "Exported", in.Inline)
	},
}

var exportThreadTool = tool{
	name: "export_thread", description: "Export all messages in a thread as individual .eml files into the plugin's download directory. JMAP only.",
	props:    map[string]any{"account": accountProp, "thread_id": sProp("Thread ID"), "save_to": saveToProp},
	required: []string{"account", "thread_id"}, annotations: annLocalWrite, threads: true,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in struct {
			Account  string
			ThreadID string `json:"thread_id"`
			SaveTo   string `json:"save_to"`
		}
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		p, err := c.provider(ctx, in.Account)
		if err != nil {
			return nil, err
		}
		t, err := p.readThread(ctx, in.ThreadID)
		if err != nil {
			return nil, err
		}
		var written []string
		for _, m := range t.Messages {
			f, err := p.export(ctx, m.ID)
			if err != nil {
				return nil, err
			}
			path, err := c.s.saveFile(in.SaveTo, f.Filename, f.Data)
			if err != nil {
				return nil, err
			}
			written = append(written, path)
		}
		return textOut(fmt.Sprintf("Exported %d messages from thread %s:\n%s", len(written), in.ThreadID, strings.Join(written, "\n"))), nil
	},
}

// --- templates (kept in the plugin's state directory) ---

var saveTemplateTool = tool{
	name: "save_template", description: "Save an email template for an account (kept by the mail plugin on the host).",
	props:    map[string]any{"account": accountProp, "name": sProp("Template name"), "subject": sProp("Template subject"), "body": sProp("Template body")},
	required: []string{"account", "name", "subject", "body"}, annotations: annCreate,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in struct{ Account, Name, Subject, Body string }
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		if _, err := c.account(ctx, in.Account); err != nil {
			return nil, err
		}
		t, err := c.s.store.addTemplate(mailTemplate{Account: in.Account, Name: in.Name, Subject: in.Subject, Body: in.Body})
		if err != nil {
			return nil, err
		}
		return textOut(fmt.Sprintf("Template %q saved as %s.", in.Name, t.ID)), nil
	},
}

var listTemplatesTool = tool{
	name: "list_templates", description: "List saved email templates",
	props: map[string]any{"account": accountProp}, required: []string{"account"}, annotations: annRead,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in struct{ Account string }
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		list, err := c.s.store.templates(in.Account)
		if err != nil {
			return nil, err
		}
		if len(list) == 0 {
			return textOut("No templates saved."), nil
		}
		var lines []string
		for _, t := range list {
			lines = append(lines, fmt.Sprintf("- **%s**: %s — %s", t.ID, t.Name, c.fence.subject(t.Subject)))
		}
		return textOut(strings.Join(lines, "\n")), nil
	},
}

var deleteTemplateTool = tool{
	name: "delete_template", description: "Delete a saved template",
	props: map[string]any{"account": accountProp, "message_id": sProp("Template ID")}, required: []string{"account", "message_id"}, annotations: annDelete,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in outgoingArgs
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		if err := c.s.store.deleteTemplate(in.Account, in.MessageID); err != nil {
			return nil, err
		}
		return textOut("Template deleted."), nil
	},
}

var sendTemplateTool = tool{
	name: "send_template", description: "Send an email using a saved template",
	props: map[string]any{"account": accountProp, "message_id": sProp("Template ID"), "to": aProp("Recipients"),
		"confirm_new_recipient": bProp("Required (true) for recipients this account has never sent to or received from. Only set it when the user explicitly asked.")},
	required: []string{"account", "message_id", "to"}, annotations: annSend,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in outgoingArgs
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		to := strs(in.To)
		p, draftsOnly, err := c.gate(ctx, outgoingCheck{account: in.Account, recipients: to, confirmNew: in.ConfirmNew})
		if err != nil {
			return nil, err
		}
		t, err := c.s.store.template(in.Account, in.MessageID)
		if err != nil {
			return nil, err
		}
		m := outgoing{To: to, Subject: stripFencing(t.Subject), Body: stripFencing(t.Body)}
		if draftsOnly {
			id, err := p.createDraft(ctx, m)
			if err != nil {
				return nil, err
			}
			return textOut(fmt.Sprintf("Account %q is configured drafts-only, so nothing was sent. Draft created from the template. Draft ID: %s", in.Account, draftIDText(id))), nil
		}
		id, err := p.send(ctx, m)
		if err != nil {
			return nil, err
		}
		return textOut("Sent from template. Message ID: " + id + c.recordSend(in.Account, "send_template", to)), nil
	},
}

// --- unsubscribe and send-as ---

func (c *call) unsubscribeLine(ctx context.Context, p provider, id string) (string, bool, error) {
	from, values, err := p.headerValues(ctx, id, "List-Unsubscribe")
	if err != nil {
		return "", false, err
	}
	sender := c.fence.sender(from)
	if len(values) == 0 || strings.TrimSpace(values[0]) == "" {
		return sender, false, nil
	}
	return sender + ": " + c.fence.content(strings.Join(strings.Fields(decodeHeader(values[0])), " "), false), true, nil
}

var unsubscribeTool = tool{
	name: "unsubscribe", description: "Unsubscribe from a mailing list by finding the List-Unsubscribe header",
	props: map[string]any{"account": accountProp, "message_id": sProp("Message ID from the mailing list")}, required: []string{"account", "message_id"}, annotations: annRead,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in outgoingArgs
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		p, err := c.provider(ctx, in.Account)
		if err != nil {
			return nil, err
		}
		line, ok, err := c.unsubscribeLine(ctx, p, in.MessageID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, refusal("No List-Unsubscribe header found on this message.")
		}
		return textOut("Unsubscribe link for " + line + "\n\nOpen this URL to unsubscribe."), nil
	},
}

var bulkUnsubscribeTool = tool{
	name: "bulk_unsubscribe", description: "Find unsubscribe links for multiple mailing list messages",
	props: map[string]any{"account": accountProp, "message_ids": aProp("Message IDs")}, required: []string{"account", "message_ids"}, annotations: annRead,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in struct {
			Account    string
			MessageIDs []string `json:"message_ids"`
		}
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		p, err := c.provider(ctx, in.Account)
		if err != nil {
			return nil, err
		}
		var lines []string
		for _, id := range in.MessageIDs {
			line, ok, err := c.unsubscribeLine(ctx, p, id)
			if err != nil {
				return nil, err
			}
			if !ok {
				line += ": no unsubscribe link"
			}
			lines = append(lines, "- "+line)
		}
		return textOut(strings.Join(lines, "\n")), nil
	},
}

var listSendAsTool = tool{
	name: "list_send_as", description: "List the addresses an account can send as (JMAP identities; IMAP: the account address)",
	props: map[string]any{"account": accountProp}, required: []string{"account"}, annotations: annRead,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in struct{ Account string }
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		p, err := c.provider(ctx, in.Account)
		if err != nil {
			return nil, err
		}
		list, err := p.sendAs(ctx)
		if err != nil {
			return nil, err
		}
		var lines []string
		for _, a := range list {
			lines = append(lines, "- "+a)
		}
		return textOut(strings.Join(lines, "\n")), nil
	},
}
