package mailbox

import (
	"context"
	"time"
)

// summary is one message in a list.
type summary struct {
	ID             string
	ThreadID       string
	From           string
	To             []string
	Subject        string
	Snippet        string
	Date           string
	HasAttachments bool
}

// attachmentInfo describes an attachment of a received message.
type attachmentInfo struct {
	ID       string
	Filename string
	MimeType string
	Size     int64
}

// message is a received message with its body.
type message struct {
	summary
	Cc, Bcc     []string
	ReplyTo     string
	Body        string
	BodyIsHTML  bool
	MessageID   string
	References  string
	Attachments []attachmentInfo
}

type thread struct {
	ID       string
	Subject  string
	Messages []*message
}

type label struct {
	ID, Name string
	System   bool
}

type draftSummary struct {
	ID        string
	Subject   string
	To        []string
	UpdatedAt string
}

type unreadCount struct {
	Name   string
	Unread int
}

// file is a downloaded attachment or an exported message.
type file struct {
	Filename string
	MimeType string
	Data     []byte
}

// provider is one mailbox, connected for the duration of a tool call.
type provider interface {
	kind() string
	supportsThreads() bool

	search(ctx context.Context, query string, max int, folder string) ([]summary, error)
	read(ctx context.Context, id string) (*message, error)
	readThread(ctx context.Context, id string) (*thread, error)
	since(ctx context.Context, t time.Time, folder string, max int) ([]summary, error)
	inboxSummary(ctx context.Context) (total, unread int, recent []summary, err error)
	countUnread(ctx context.Context) ([]unreadCount, error)
	// headerValues returns the decoded From and the values of a header.
	headerValues(ctx context.Context, id, name string) (from string, values []string, err error)
	attachment(ctx context.Context, messageID, attachmentID string) (*file, error)
	export(ctx context.Context, id string) (*file, error)

	send(ctx context.Context, m outgoing) (string, error)
	createDraft(ctx context.Context, m outgoing) (string, error)
	// replaceDraft stores m as a new draft and removes draftID; it returns
	// the new draft's id.
	replaceDraft(ctx context.Context, draftID string, m outgoing) (string, error)
	deleteDraft(ctx context.Context, id string) error
	listDrafts(ctx context.Context, max int) ([]draftSummary, error)
	draftRecipients(ctx context.Context, id string) ([]string, error)
	sendDraft(ctx context.Context, id string) (string, error)
	sendAs(ctx context.Context) ([]string, error)
	corresponded(ctx context.Context, address string) (bool, error)

	trash(ctx context.Context, ids []string) error
	modify(ctx context.Context, ids []string, add, remove []string) error
	markRead(ctx context.Context, id string, read bool) error
	star(ctx context.Context, id string, starred bool) error
	archive(ctx context.Context, id string) error
	listLabels(ctx context.Context) ([]label, error)
	createLabel(ctx context.Context, name string) (label, error)
	deleteLabel(ctx context.Context, id string) error

	close()
}
