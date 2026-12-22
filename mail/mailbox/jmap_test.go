package mailbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- fake JMAP server ----

type fjEmail struct {
	ID            string                       `json:"id"`
	BlobID        string                       `json:"blobId"`
	ThreadID      string                       `json:"threadId"`
	MailboxIDs    map[string]bool              `json:"mailboxIds"`
	Keywords      map[string]bool              `json:"keywords"`
	From          []jmapAddress                `json:"from"`
	To            []jmapAddress                `json:"to"`
	Cc            []jmapAddress                `json:"cc"`
	Bcc           []jmapAddress                `json:"bcc"`
	Subject       string                       `json:"subject"`
	Preview       string                       `json:"preview"`
	ReceivedAt    string                       `json:"receivedAt"`
	HasAttachment bool                         `json:"hasAttachment"`
	TextBody      []jmapBodyPart               `json:"textBody"`
	HTMLBody      []jmapBodyPart               `json:"htmlBody"`
	BodyValues    map[string]map[string]string `json:"bodyValues"`
	Attachments   []jmapBodyPart               `json:"attachments"`
	MessageID     []string                     `json:"messageId"`
	InReplyTo     []string                     `json:"inReplyTo"`
	References    []string                     `json:"references"`
	headers       map[string][]string
}

type fjSubmission struct {
	EmailID, IdentityID string
	Email               fjEmail
}

type fakeJMAP struct {
	srv *httptest.Server

	mu          sync.Mutex
	mailboxes   []jmapMailbox
	emails      map[string]*fjEmail
	blobs       map[string][]byte
	identities  []map[string]any
	vacation    map[string]any
	submissions []fjSubmission
	next        int
	// refuseCreate makes Email/set refuse every create.
	refuseCreate bool
}

func newFakeJMAP(t *testing.T) *fakeJMAP {
	t.Helper()
	f := &fakeJMAP{
		mailboxes: []jmapMailbox{{ID: "mb-inbox", Name: "Inbox", Role: "inbox"}, {ID: "mb-drafts", Name: "Drafts", Role: "drafts"},
			{ID: "mb-sent", Name: "Sent", Role: "sent"}, {ID: "mb-trash", Name: "Trash", Role: "trash"},
			{ID: "mb-archive", Name: "Archive", Role: "archive"}, {ID: "mb-work", Name: "Work"}},
		emails:     map[string]*fjEmail{},
		blobs:      map[string][]byte{},
		identities: []map[string]any{{"id": "id-me", "name": "Me", "email": "me@example.net", "htmlSignature": "<b>Me</b>", "textSignature": "Me"}},
		vacation:   map[string]any{"id": "singleton", "isEnabled": false},
	}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeJMAP) id(prefix string) string {
	f.next++
	return fmt.Sprintf("%s%d", prefix, f.next)
}

// add stores a received message and returns its id.
func (f *fakeJMAP) add(e fjEmail) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Not "e1": tests search output for IDs, and it also has random hex.
	e.ID = f.id("msg")
	if e.ThreadID == "" {
		e.ThreadID = "t-" + e.ID
	}
	if e.MailboxIDs == nil {
		e.MailboxIDs = map[string]bool{"mb-inbox": true}
	}
	if e.Keywords == nil {
		e.Keywords = map[string]bool{}
	}
	e.BlobID = "blob-" + e.ID
	f.blobs[e.BlobID] = []byte("Subject: " + e.Subject + "\r\n\r\nraw " + e.ID + "\r\n")
	f.emails[e.ID] = &e
	return e.ID
}

func (f *fakeJMAP) email(id string) fjEmail {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.emails[id]
}

func (f *fakeJMAP) serve(w http.ResponseWriter, r *http.Request) {
	if u, p, ok := r.BasicAuth(); !ok || u != "username" || p != "password" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/jmap/session":
		writeJSON(w, map[string]any{"apiUrl": "/jmap/api", "downloadUrl": "/jmap/download/{accountId}/{blobId}/{name}?type={type}",
			"uploadUrl": "/jmap/upload/{accountId}/", "primaryAccounts": map[string]string{jmapMail: "acc1"}})
	case r.URL.Path == "/jmap/redirect":
		http.Redirect(w, r, "/jmap/session", http.StatusFound)
	case r.URL.Path == "/jmap/upload/acc1/":
		data, _ := io.ReadAll(r.Body)
		id := f.id("blob-up")
		f.blobs[id] = data
		writeJSON(w, map[string]any{"blobId": id, "type": r.Header.Get("Content-Type"), "size": len(data)})
	case strings.HasPrefix(r.URL.Path, "/jmap/download/acc1/"):
		blob := strings.Split(strings.TrimPrefix(r.URL.Path, "/jmap/download/acc1/"), "/")[0]
		data, ok := f.blobs[blob]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	case r.URL.Path == "/jmap/api":
		var req struct {
			Using       []string
			MethodCalls [][]json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]any{"methodResponses": f.api(req.Using, req.MethodCalls)})
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeJMAP) api(using []string, calls [][]json.RawMessage) [][]any {
	var out [][]any
	results := map[string]map[string]any{}
	created := map[string]string{}
	for _, c := range calls {
		var name, callID string
		var args map[string]any
		_ = json.Unmarshal(c[0], &name)
		_ = json.Unmarshal(c[1], &args)
		_ = json.Unmarshal(c[2], &callID)
		if ref, ok := args["#ids"].(map[string]any); ok {
			args["ids"] = backReference(results[ref["resultOf"].(string)], ref["path"].(string))
		}
		if strings.HasPrefix(name, "VacationResponse/") && !slices.Contains(using, jmapVacation) {
			out = append(out, []any{"error", map[string]any{"type": "unknownMethod"}, callID})
			continue
		}
		resp, extra := f.method(name, args, created)
		if resp == nil {
			out = append(out, []any{"error", map[string]any{"type": "unknownMethod", "description": name}, callID})
			continue
		}
		if _, seen := results[callID]; !seen {
			results[callID] = resp
		}
		out = append(out, []any{name, resp, callID})
		if extra != nil {
			out = append(out, []any{"Email/set", extra, callID})
		}
	}
	return out
}

func backReference(resp map[string]any, path string) []string {
	var ids []string
	switch path {
	case "/ids":
		for _, id := range resp["ids"].([]string) {
			ids = append(ids, id)
		}
	case "/list/*/emailIds":
		for _, t := range resp["list"].([]any) {
			ids = append(ids, t.(map[string]any)["emailIds"].([]string)...)
		}
	}
	return ids
}

func strList(v any) []string {
	var out []string
	if list, ok := v.([]any); ok {
		for _, s := range list {
			out = append(out, s.(string))
		}
	}
	if list, ok := v.([]string); ok {
		out = list
	}
	return out
}

// method runs one method call; extra is the implicit Email/set response of
// onSuccessUpdateEmail.
func (f *fakeJMAP) method(name string, args map[string]any, created map[string]string) (map[string]any, map[string]any) {
	switch name {
	case "Mailbox/get":
		var list []any
		for _, m := range f.mailboxes {
			for _, e := range f.emails {
				if e.MailboxIDs[m.ID] {
					m.TotalEmails++
					if !e.Keywords["$seen"] {
						m.UnreadEmails++
					}
				}
			}
			list = append(list, m)
		}
		return map[string]any{"list": list}, nil
	case "Mailbox/set":
		resp := map[string]any{}
		if create, ok := args["create"].(map[string]any); ok {
			done := map[string]any{}
			for cid, obj := range create {
				id := f.id("mb-")
				f.mailboxes = append(f.mailboxes, jmapMailbox{ID: id, Name: obj.(map[string]any)["name"].(string)})
				done[cid] = map[string]any{"id": id}
			}
			resp["created"] = done
		}
		for _, id := range strList(args["destroy"]) {
			f.mailboxes = slices.DeleteFunc(f.mailboxes, func(m jmapMailbox) bool { return m.ID == id })
		}
		return resp, nil
	case "Email/query":
		var matches []*fjEmail
		for _, e := range f.emails {
			if matchFilter(e, args["filter"]) {
				matches = append(matches, e)
			}
		}
		slices.SortFunc(matches, func(a, b *fjEmail) int { return strings.Compare(b.ReceivedAt+b.ID, a.ReceivedAt+a.ID) })
		ids := []string{}
		for _, e := range matches {
			ids = append(ids, e.ID)
		}
		if limit, ok := args["limit"].(float64); ok && int(limit) < len(ids) {
			ids = ids[:int(limit)]
		}
		return map[string]any{"ids": ids}, nil
	case "Email/get":
		list := []any{}
		for _, id := range strList(args["ids"]) {
			e, ok := f.emails[id]
			if !ok {
				continue
			}
			var obj map[string]any
			raw, _ := json.Marshal(e)
			_ = json.Unmarshal(raw, &obj)
			for _, p := range strList(args["properties"]) {
				if strings.HasPrefix(p, "header:") {
					obj[p] = e.headers[strings.Split(p, ":")[1]]
				}
			}
			list = append(list, obj)
		}
		return map[string]any{"list": list}, nil
	case "Email/set":
		resp := map[string]any{}
		if create, ok := args["create"].(map[string]any); ok {
			done, notCreated := map[string]any{}, map[string]any{}
			for cid, obj := range create {
				if f.refuseCreate {
					notCreated[cid] = map[string]any{"type": "overQuota"}
					continue
				}
				var e fjEmail
				raw, _ := json.Marshal(obj)
				_ = json.Unmarshal(raw, &e)
				e.ID = f.id("msg")
				e.ThreadID, e.BlobID, e.ReceivedAt = "t-"+e.ID, "blob-"+e.ID, testNow.Add(time.Duration(f.next)*time.Second).Format(time.RFC3339)
				f.blobs[e.BlobID] = []byte("Subject: " + e.Subject + "\r\n")
				f.emails[e.ID] = &e
				created["#"+cid] = e.ID
				done[cid] = map[string]any{"id": e.ID}
			}
			resp["created"], resp["notCreated"] = done, notCreated
		}
		if update, ok := args["update"].(map[string]any); ok {
			resp["updated"], resp["notUpdated"] = f.updateEmails(update)
		}
		destroyed, notDestroyed := []string{}, map[string]any{}
		for _, id := range strList(args["destroy"]) {
			if _, ok := f.emails[id]; !ok {
				notDestroyed[id] = map[string]any{"type": "notFound"}
				continue
			}
			delete(f.emails, id)
			destroyed = append(destroyed, id)
		}
		resp["destroyed"], resp["notDestroyed"] = destroyed, notDestroyed
		return resp, nil
	case "EmailSubmission/set":
		done, notCreated := map[string]any{}, map[string]any{}
		updates := map[string]any{}
		for cid, obj := range args["create"].(map[string]any) {
			sub := obj.(map[string]any)
			emailID := sub["emailId"].(string)
			if real, ok := created[emailID]; ok {
				emailID = real
			}
			e, ok := f.emails[emailID]
			identity, _ := sub["identityId"].(string)
			if !ok || !slices.ContainsFunc(f.identities, func(i map[string]any) bool { return i["id"] == identity }) {
				notCreated[cid] = map[string]any{"type": "invalidProperties"}
				continue
			}
			f.submissions = append(f.submissions, fjSubmission{EmailID: emailID, IdentityID: identity, Email: *e})
			done[cid] = map[string]any{"id": f.id("sub")}
			if patch, ok := args["onSuccessUpdateEmail"].(map[string]any)["#"+cid]; ok {
				updates[emailID] = patch
			}
		}
		var extra map[string]any
		if len(updates) > 0 {
			updated, notUpdated := f.updateEmails(updates)
			extra = map[string]any{"updated": updated, "notUpdated": notUpdated}
		}
		return map[string]any{"created": done, "notCreated": notCreated}, extra
	case "Identity/get":
		return map[string]any{"list": f.identities}, nil
	case "Identity/set":
		for id, patch := range args["update"].(map[string]any) {
			for _, i := range f.identities {
				if i["id"] == id {
					for k, v := range patch.(map[string]any) {
						i[k] = v
					}
				}
			}
		}
		return map[string]any{"updated": map[string]any{}}, nil
	case "Thread/get":
		list := []any{}
		for _, id := range strList(args["ids"]) {
			var ids []string
			for _, e := range f.emails {
				if e.ThreadID == id {
					ids = append(ids, e.ID)
				}
			}
			slices.Sort(ids)
			if ids != nil {
				list = append(list, map[string]any{"id": id, "emailIds": ids})
			}
		}
		return map[string]any{"list": list}, nil
	case "VacationResponse/get":
		return map[string]any{"list": []any{f.vacation}}, nil
	case "VacationResponse/set":
		for k, v := range args["update"].(map[string]any)["singleton"].(map[string]any) {
			f.vacation[k] = v
		}
		return map[string]any{"updated": map[string]any{"singleton": nil}}, nil
	}
	return nil, nil
}

func (f *fakeJMAP) updateEmails(update map[string]any) (map[string]any, map[string]any) {
	updated, notUpdated := map[string]any{}, map[string]any{}
	for id, patch := range update {
		e, ok := f.emails[id]
		if !ok {
			notUpdated[id] = map[string]any{"type": "notFound"}
			continue
		}
		for key, value := range patch.(map[string]any) {
			switch {
			case key == "mailboxIds":
				e.MailboxIDs = map[string]bool{}
				for m := range value.(map[string]any) {
					e.MailboxIDs[m] = true
				}
			case strings.HasPrefix(key, "mailboxIds/"):
				setOrDelete(e.MailboxIDs, strings.TrimPrefix(key, "mailboxIds/"), value)
			case strings.HasPrefix(key, "keywords/"):
				setOrDelete(e.Keywords, strings.TrimPrefix(key, "keywords/"), value)
			}
		}
		updated[id] = nil
	}
	return updated, notUpdated
}

func setOrDelete(m map[string]bool, key string, value any) {
	if value == true {
		m[key] = true
	} else {
		delete(m, key)
	}
}

func addressMatch(list []jmapAddress, needle string) bool {
	return slices.ContainsFunc(list, func(a jmapAddress) bool { return strings.Contains(strings.ToLower(a.Email), strings.ToLower(needle)) })
}

func matchFilter(e *fjEmail, raw any) bool {
	filter, _ := raw.(map[string]any)
	if op, ok := filter["operator"].(string); ok {
		conds := filter["conditions"].([]any)
		for _, c := range conds {
			m := matchFilter(e, c)
			if op == "OR" && m {
				return true
			}
			if op == "AND" && !m {
				return false
			}
		}
		return op == "AND"
	}
	for key, v := range filter {
		s, _ := v.(string)
		switch key {
		case "text":
			body := ""
			for _, b := range e.BodyValues {
				body += b["value"]
			}
			if !strings.Contains(strings.ToLower(e.Subject+" "+e.Preview+" "+body), strings.ToLower(s)) {
				return false
			}
		case "inMailbox":
			if !e.MailboxIDs[s] {
				return false
			}
		case "after":
			if e.ReceivedAt <= s {
				return false
			}
		case "from":
			if !addressMatch(e.From, s) {
				return false
			}
		case "to":
			if !addressMatch(e.To, s) && !addressMatch(e.Cc, s) && !addressMatch(e.Bcc, s) {
				return false
			}
		}
	}
	return true
}

// ---- tests ----

func (e *env) useJMAP(f *fakeJMAP) {
	e.accounts = append(e.accounts, Account{Type: CredentialType, Alias: "jm", Provider: "jmap", Email: "me@example.net",
		SessionURL: f.srv.URL + "/jmap/session", Username: "username", Password: "password"})
	e.opts.HTTPClient = f.srv.Client()
	e.connect()
}

func received(subject, from, body string, at time.Time) fjEmail {
	return fjEmail{Subject: subject, From: []jmapAddress{{Name: "Bob", Email: from}}, To: []jmapAddress{{Email: "me@example.net"}},
		Preview: body, ReceivedAt: at.Format(time.RFC3339), MessageID: []string{subject + "@example.org"},
		TextBody: []jmapBodyPart{{PartID: "1", Type: "text/plain"}}, BodyValues: map[string]map[string]string{"1": {"value": body}}}
}

func TestJMAPRead(t *testing.T) {
	e := newEnv(t)
	f := newFakeJMAP(t)
	e.useJMAP(f)
	first := received("Hello", "bob@example.org", "First message", testNow.Add(-2*time.Hour))
	first.ThreadID = "t1"
	first.Attachments = []jmapBodyPart{{BlobID: "blob-att", Name: "a.txt", Type: "text/plain", Size: 4}}
	first.HasAttachment = true
	id1 := f.add(first)
	f.blobs["blob-att"] = []byte("data")
	second := received("Re: Hello", "bob@example.org", "", testNow.Add(-time.Hour))
	second.ThreadID = "t1"
	second.TextBody = nil
	second.HTMLBody = []jmapBodyPart{{PartID: "2", Type: "text/html"}}
	second.BodyValues = map[string]map[string]string{"2": {"value": `<p>Visible</p><p style="display:none">secret</p>`}}
	second.Keywords = map[string]bool{"$seen": true}
	id2 := f.add(second)
	list := received("News", "news@example.com", "Weekly", testNow.Add(-30*time.Minute))
	list.headers = map[string][]string{"List-Unsubscribe": {"<https://example.com/unsub>, <mailto:unsub@example.com>"}}
	idNews := f.add(list)

	out := e.ok("search_emails", map[string]any{"account": "jm", "query": "first"})
	if !strings.Contains(out, id1) || strings.Contains(out, id2) {
		t.Fatalf("search = %s", out)
	}
	out = e.ok("read_email", map[string]any{"account": "jm", "message_id": id1})
	if !strings.Contains(out, "First message") || !strings.Contains(out, "a.txt") || !strings.Contains(out, "UNTRUSTED") {
		t.Fatalf("read = %s", out)
	}
	out = e.ok("read_email", map[string]any{"account": "jm", "message_id": id2})
	if !strings.Contains(out, "Visible") || strings.Contains(out, "secret") {
		t.Fatalf("read html = %s", out)
	}
	out = e.ok("read_thread", map[string]any{"account": "jm", "thread_id": "t1"})
	if !strings.Contains(out, "First message") || !strings.Contains(out, "Visible") {
		t.Fatalf("thread = %s", out)
	}
	out = e.ok("inbox_summary", map[string]any{"account": "jm"})
	if !strings.Contains(out, "3") || !strings.Contains(out, "News") {
		t.Fatalf("summary = %s", out)
	}
	out = e.ok("count_unread_by_label", map[string]any{"account": "jm"})
	if !strings.Contains(out, "Inbox") || !strings.Contains(out, "2") {
		t.Fatalf("unread = %s", out)
	}
	out = e.ok("emails_since", map[string]any{"account": "jm", "since": testNow.Add(-90 * time.Minute).Format(time.RFC3339)})
	if strings.Contains(out, id1) || !strings.Contains(out, id2) || !strings.Contains(out, idNews) {
		t.Fatalf("since = %s", out)
	}
	out = e.ok("list_labels", map[string]any{"account": "jm"})
	if !strings.Contains(out, "Work") || !strings.Contains(out, "mb-work") {
		t.Fatalf("labels = %s", out)
	}
	out = e.ok("unsubscribe", map[string]any{"account": "jm", "message_id": idNews})
	if !strings.Contains(out, "https://example.com/unsub") {
		t.Fatalf("unsubscribe = %s", out)
	}
	e.fails("unsubscribe", map[string]any{"account": "jm", "message_id": id1}, "No List-Unsubscribe header")

	out = e.ok("download_attachment", map[string]any{"account": "jm", "message_id": id1, "attachment_id": "a.txt"})
	if data, err := os.ReadFile(filepath.Join(e.opts.DownloadDir, "a.txt")); err != nil || string(data) != "data" {
		t.Fatalf("download = %s: %q %v", out, data, err)
	}
	e.ok("export_thread", map[string]any{"account": "jm", "thread_id": "t1"})
	if data, err := os.ReadFile(filepath.Join(e.opts.DownloadDir, id2+".eml")); err != nil || !strings.Contains(string(data), "raw "+id2) {
		t.Fatalf("export = %q %v", data, err)
	}
	// IMAP has no threads.
	e.fails("read_thread", map[string]any{"account": "uni", "thread_id": "x"}, "IMAP accounts don't support threads.")
}

// A draft update whose new message the server refuses keeps the original.
func TestJMAPUpdateDraftKeepsOriginalWhenCreateFails(t *testing.T) {
	e := newEnv(t)
	f := newFakeJMAP(t)
	e.useJMAP(f)
	out := e.ok("create_draft", map[string]any{"account": "jm", "to": []string{"bob@example.org"}, "subject": "Draft", "body": "D1"})
	draft := strings.TrimPrefix(out, "Draft created. Draft ID: ")
	f.mu.Lock()
	f.refuseCreate = true
	f.mu.Unlock()
	e.fails("update_draft", map[string]any{"account": "jm", "draft_id": draft, "to": []string{"bob@example.org"}, "subject": "Draft 2", "body": "D2"}, "overQuota")
	f.mu.Lock()
	_, exists := f.emails[draft]
	f.mu.Unlock()
	if !exists {
		t.Fatal("the original draft was destroyed although its replacement was not created")
	}
}

func TestJMAPSendAndDrafts(t *testing.T) {
	e := newEnv(t)
	f := newFakeJMAP(t)
	e.useJMAP(f)
	orig := received("Hello", "bob@example.org", "Hi", testNow.Add(-time.Hour))
	idOrig := f.add(orig)

	e.fails("send_email", map[string]any{"account": "jm", "to": []string{"new@example.com"}, "subject": "S", "body": "B"}, "confirm_new_recipient")
	att := filepath.Join(e.opts.DownloadDir, "doc.txt")
	_ = os.WriteFile(att, []byte("attached"), 0o600)
	out := e.ok("send_email", map[string]any{"account": "jm", "to": []string{"New <new@example.com>"}, "subject": "S", "body": "B",
		"attachments": []string{att}, "confirm_new_recipient": true})
	if !strings.HasPrefix(out, "Email sent.") || len(f.submissions) != 1 {
		t.Fatalf("send = %s, %d submissions", out, len(f.submissions))
	}
	sub := f.submissions[0]
	sent := f.email(sub.EmailID)
	if sub.IdentityID != "id-me" || !sent.MailboxIDs["mb-sent"] || sent.MailboxIDs["mb-drafts"] || sent.Keywords["$draft"] ||
		sent.To[0].Email != "new@example.com" || sent.To[0].Name != "New" || len(sent.Attachments) != 1 ||
		string(f.blobs[sent.Attachments[0].BlobID]) != "attached" || sent.BodyValues["body"]["value"] != "B" {
		t.Fatalf("sent = %+v", sent)
	}
	e.fails("send_email", map[string]any{"account": "jm", "to": []string{"bob@example.org"}, "subject": "S", "body": "B", "from": "other@example.net"},
		`Cannot send as "other@example.net"`)

	// Bob wrote to us: the reply needs no confirmation and threads.
	out = e.ok("reply_email", map[string]any{"account": "jm", "message_id": idOrig, "body": "Thanks"})
	if !strings.HasPrefix(out, "Reply sent.") {
		t.Fatalf("reply = %s", out)
	}
	reply := f.submissions[1].Email
	if reply.Subject != "Re: Hello" || !slices.Equal(reply.InReplyTo, []string{"Hello@example.org"}) || reply.To[0].Email != "bob@example.org" {
		t.Fatalf("reply = %+v", reply)
	}

	// Drafts: create, list, update (new id), send; the submission result
	// survives the implicit Email/set response of onSuccessUpdateEmail.
	out = e.ok("create_draft", map[string]any{"account": "jm", "to": []string{"bob@example.org"}, "subject": "Draft", "body": "D1"})
	draft := strings.TrimPrefix(out, "Draft created. Draft ID: ")
	if d := f.email(draft); !d.Keywords["$draft"] || !d.MailboxIDs["mb-drafts"] {
		t.Fatalf("draft = %+v", d)
	}
	if out = e.ok("list_drafts", map[string]any{"account": "jm"}); !strings.Contains(out, draft) {
		t.Fatalf("drafts = %s", out)
	}
	out = e.ok("update_draft", map[string]any{"account": "jm", "draft_id": draft, "to": []string{"bob@example.org"}, "subject": "Draft 2", "body": "D2"})
	f.mu.Lock()
	_, oldExists := f.emails[draft]
	var updated string
	for id, m := range f.emails {
		if m.Subject == "Draft 2" {
			updated = id
		}
	}
	f.mu.Unlock()
	if oldExists || updated == "" || !strings.Contains(out, updated) {
		t.Fatalf("update_draft = %s (old exists %v)", out, oldExists)
	}
	e.fails("send_draft", map[string]any{"account": "jm", "draft_id": idOrig}, "is not a draft")
	e.fails("delete_draft", map[string]any{"account": "jm", "draft_id": idOrig}, "is not a draft")
	out = e.ok("send_draft", map[string]any{"account": "jm", "draft_id": updated})
	if !strings.HasPrefix(out, "Draft sent.") || len(f.submissions) != 3 {
		t.Fatalf("send_draft = %s", out)
	}
	if d := f.email(updated); d.Keywords["$draft"] || !d.MailboxIDs["mb-sent"] {
		t.Fatalf("sent draft = %+v", d)
	}
	out = e.ok("create_draft", map[string]any{"account": "jm", "to": []string{"bob@example.org"}, "subject": "Gone", "body": "x"})
	e.ok("delete_draft", map[string]any{"account": "jm", "draft_id": strings.TrimPrefix(out, "Draft created. Draft ID: ")})

	if out = e.ok("list_send_as", map[string]any{"account": "jm"}); !strings.Contains(out, "me@example.net") || !strings.Contains(out, "(primary)") {
		t.Fatalf("send as = %s", out)
	}
}

func TestJMAPOrganizeAndSettings(t *testing.T) {
	e := newEnv(t)
	f := newFakeJMAP(t)
	e.useJMAP(f)
	id1 := f.add(received("One", "bob@example.org", "x", testNow.Add(-time.Hour)))
	id2 := f.add(received("Two", "bob@example.org", "y", testNow.Add(-time.Hour)))

	e.ok("modify_email", map[string]any{"account": "jm", "message_id": id1, "add_labels": []string{"Work", "STARRED", "$Todo"}, "remove_labels": []string{"UNREAD"}})
	if m := f.email(id1); !m.MailboxIDs["mb-work"] || !m.Keywords["$flagged"] || !m.Keywords["$todo"] || !m.Keywords["$seen"] {
		t.Fatalf("modified = %+v", m)
	}
	e.fails("modify_email", map[string]any{"account": "jm", "message_id": id1, "add_labels": []string{"Nope"}}, `Mailbox "Nope" not found`)
	e.ok("mark_read", map[string]any{"account": "jm", "message_id": id1, "read": false})
	e.ok("star_email", map[string]any{"account": "jm", "message_id": id1, "starred": false})
	if m := f.email(id1); m.Keywords["$seen"] || m.Keywords["$flagged"] {
		t.Fatalf("flags = %+v", m.Keywords)
	}
	e.ok("archive_email", map[string]any{"account": "jm", "message_id": id1})
	if m := f.email(id1); m.MailboxIDs["mb-inbox"] || !m.MailboxIDs["mb-archive"] {
		t.Fatalf("archived = %+v", m.MailboxIDs)
	}
	e.ok("trash_emails", map[string]any{"account": "jm", "message_ids": []string{id2}})
	if m := f.email(id2); len(m.MailboxIDs) != 1 || !m.MailboxIDs["mb-trash"] {
		t.Fatalf("trashed = %+v", m.MailboxIDs)
	}
	e.fails("trash_emails", map[string]any{"account": "jm", "message_ids": []string{"missing"}}, "JMAP refused missing")
	out := e.ok("create_label", map[string]any{"account": "jm", "name": "Projects"})
	if !strings.Contains(out, "Projects") {
		t.Fatalf("create_label = %s", out)
	}
	if out = e.ok("list_labels", map[string]any{"account": "jm"}); !strings.Contains(out, "Projects") {
		t.Fatalf("labels = %s", out)
	}

	if out = e.ok("get_signature", map[string]any{"account": "jm"}); !strings.Contains(out, "Me") {
		t.Fatalf("signature = %s", out)
	}
	e.ok("set_signature", map[string]any{"account": "jm", "signature": "<p>Best, Me</p>"})
	if f.identities[0]["htmlSignature"] != "<p>Best, Me</p>" || f.identities[0]["textSignature"] != "Best, Me" {
		t.Fatalf("identity = %+v", f.identities[0])
	}
	e.fails("get_signature", map[string]any{"account": "uni"}, "IMAP accounts don't support signatures.")

	e.ok("set_vacation", map[string]any{"account": "jm", "enabled": true, "subject": "Away", "body": "<p>Back soon</p>", "start_time": "2026-12-24", "end_time": "2027-01-06"})
	if f.vacation["isEnabled"] != true || f.vacation["textBody"] != "Back soon" || f.vacation["fromDate"] != "2026-12-24T00:00:00Z" {
		t.Fatalf("vacation = %+v", f.vacation)
	}
	out = e.ok("get_vacation", map[string]any{"account": "jm"})
	if !strings.Contains(out, "enabled") || !strings.Contains(out, "Away") || !strings.Contains(out, "2027-01-06") {
		t.Fatalf("get_vacation = %s", out)
	}
	e.fails("set_vacation", map[string]any{"account": "jm", "enabled": true, "contacts_only": true}, "cannot be limited")
	e.fails("get_vacation", map[string]any{"account": "uni"}, "IMAP accounts don't support vacation")
}

func TestJMAPSessionSecurity(t *testing.T) {
	f := newFakeJMAP(t)
	opts := Options{HTTPClient: f.srv.Client()}
	acc := Account{Provider: "jmap", Email: "me@example.net", SessionURL: f.srv.URL + "/jmap/session", Username: "username", Password: "password"}
	if err := CheckAccount(context.Background(), acc, opts); err != nil {
		t.Fatalf("check: %v", err)
	}
	bad := acc
	bad.Password = "wrong"
	if err := CheckAccount(context.Background(), bad, opts); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("wrong password: %v", err)
	}
	redirect := acc
	redirect.SessionURL = f.srv.URL + "/jmap/redirect"
	if err := CheckAccount(context.Background(), redirect, opts); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("redirect: %v", err)
	}
	plain := acc
	plain.SessionURL = strings.Replace(f.srv.URL, "https://", "http://", 1) + "/jmap/session"
	if err := CheckAccount(context.Background(), plain, opts); err == nil || !strings.Contains(err.Error(), "HTTPS required") {
		t.Fatalf("http: %v", err)
	}
}
