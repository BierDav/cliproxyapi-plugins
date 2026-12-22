package mailbox

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// store keeps the plugin's local state in its state directory: the send log
// (daily send cap, known recipients), the bulk operation log (undo) and the
// templates. Files are private to the host user.
type store struct {
	dir string
	now func() time.Time

	mu sync.Mutex
	// minute counts sends per account for the per-minute limit.
	minute map[string]minuteWindow
}

type minuteWindow struct {
	count   int
	resetAt time.Time
}

const (
	sendLogMax        = 10 << 20
	transactionLogMax = 50 << 20
	maxSendsPerMinute = 10
)

func newStore(dir string, now func() time.Time) *store {
	return &store{dir: dir, now: now, minute: map[string]minuteWindow{}}
}

func (s *store) path(name string) string { return filepath.Join(s.dir, name) }

func (s *store) ensureDir() error {
	if s.dir == "" {
		return errors.New("the mail plugin has no state directory")
	}
	return os.MkdirAll(s.dir, 0o700)
}

// appendLine appends one JSON line, rotating the file to .old past max.
func (s *store) appendLine(name string, max int64, v any) error {
	if err := s.ensureDir(); err != nil {
		return err
	}
	path := s.path(name)
	if info, err := os.Stat(path); err == nil && info.Size() > max {
		_ = os.Rename(path, path+".old")
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	// A torn earlier write (no trailing newline) must not swallow this line.
	if info, errStat := f.Stat(); errStat == nil && info.Size() > 0 {
		last := make([]byte, 1)
		if r, errOpen := os.Open(path); errOpen == nil {
			if _, errRead := r.ReadAt(last, info.Size()-1); errRead == nil && last[0] != '\n' {
				data = append([]byte{'\n'}, data...)
			}
			_ = r.Close()
		}
	}
	_, err = f.Write(append(data, '\n'))
	if errClose := f.Close(); err == nil {
		err = errClose
	}
	return err
}

// readLines decodes the JSON lines of name and its rotated file, skipping
// lines that do not decode.
func readLines[T any](s *store, name string) []T {
	var out []T
	for _, path := range []string{s.path(name) + ".old", s.path(name)} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(bytes.NewReader(data))
		sc.Buffer(make([]byte, 0, 64*1024), 64<<20)
		for sc.Scan() {
			var v T
			if json.Unmarshal(sc.Bytes(), &v) == nil {
				out = append(out, v)
			}
		}
	}
	return out
}

// writeFile replaces path atomically with private permissions.
func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err = tmp.Chmod(0o600); err == nil {
		_, err = tmp.Write(data)
	}
	if errClose := tmp.Close(); err == nil {
		err = errClose
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// --- send log ---

type sendRecord struct {
	TS      string   `json:"ts"`
	Account string   `json:"account"`
	Tool    string   `json:"tool"`
	To      []string `json:"to"`
}

func (s *store) recordSend(account, tool string, recipients []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := sendRecord{TS: s.now().UTC().Format(time.RFC3339Nano), Account: account, Tool: tool, To: []string{}}
	for _, r := range recipients {
		if a := extractAddress(r); a != "" {
			rec.To = append(rec.To, a)
		}
	}
	return s.appendLine("sends.jsonl", sendLogMax, rec)
}

func (s *store) sendsInLastDay(account string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := s.now().Add(-24 * time.Hour)
	n := 0
	for _, r := range readLines[sendRecord](s, "sends.jsonl") {
		if t, err := time.Parse(time.RFC3339Nano, r.TS); err == nil && r.Account == account && t.After(cutoff) {
			n++
		}
	}
	return n
}

func (s *store) hasSentTo(account, address string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	needle := extractAddress(address)
	for _, r := range readLines[sendRecord](s, "sends.jsonl") {
		if r.Account == account && slices.Contains(r.To, needle) {
			return true
		}
	}
	return false
}

// checkMinute counts a send against the per-minute limit.
func (s *store) checkMinute(account string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	w := s.minute[account]
	if w.resetAt.IsZero() || now.After(w.resetAt) {
		s.minute[account] = minuteWindow{count: 1, resetAt: now.Add(time.Minute)}
		return nil
	}
	if w.count >= maxSendsPerMinute {
		return refusalf("Rate limit: maximum %d emails per minute per account. Try again in %ds.", maxSendsPerMinute,
			int(w.resetAt.Sub(now).Seconds()+0.999))
	}
	w.count++
	s.minute[account] = w
	return nil
}

// --- bulk operation log ---

type transaction struct {
	ID           string   `json:"id"`
	TS           string   `json:"ts"`
	Account      string   `json:"account"`
	Tool         string   `json:"tool"`
	Query        string   `json:"query"`
	Folder       string   `json:"folder,omitempty"`
	AddLabels    []string `json:"add_labels"`
	RemoveLabels []string `json:"remove_labels"`
	MessageIDs   []string `json:"message_ids"`
	ReversedAt   string   `json:"reversed_at,omitempty"`
	ReversedBy   string   `json:"reversed_by,omitempty"`
}

func (s *store) recordTransaction(tx transaction) (transaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx.ID = randomHex(8)
	tx.TS = s.now().UTC().Format(time.RFC3339Nano)
	if tx.AddLabels == nil {
		tx.AddLabels = []string{}
	}
	if tx.RemoveLabels == nil {
		tx.RemoveLabels = []string{}
	}
	return tx, s.appendLine("transactions.jsonl", transactionLogMax, tx)
}

// transactions lists the recorded operations, newest first.
func (s *store) transactions(account string, limit int) []transaction {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := readLines[transaction](s, "transactions.jsonl")
	slices.Reverse(all)
	var out []transaction
	for _, t := range all {
		if account != "" && t.Account != account {
			continue
		}
		out = append(out, t)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (s *store) findTransaction(id string) (transaction, bool) {
	for _, t := range s.transactions("", 0) {
		if t.ID == id {
			return t, true
		}
	}
	return transaction{}, false
}

func (s *store) markReversed(id, by string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := s.path("transactions.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var t transaction
		if json.Unmarshal(line, &t) == nil && t.ID == id {
			t.ReversedAt, t.ReversedBy = s.now().UTC().Format(time.RFC3339Nano), by
			if updated, errMarshal := json.Marshal(t); errMarshal == nil {
				line = updated
			}
		}
		out.Write(line)
		out.WriteByte('\n')
	}
	return writeFile(path, out.Bytes())
}

// --- templates ---

type mailTemplate struct {
	ID        string `json:"id"`
	Account   string `json:"account"`
	Name      string `json:"name"`
	Subject   string `json:"subject"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
}

func (s *store) loadTemplates() ([]mailTemplate, error) {
	data, err := os.ReadFile(s.path("templates.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []mailTemplate
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("templates.json is damaged: %w", err)
	}
	return list, nil
}

func (s *store) saveTemplates(list []mailTemplate) error {
	if err := s.ensureDir(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(s.path("templates.json"), data)
}

func (s *store) addTemplate(t mailTemplate) (mailTemplate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.loadTemplates()
	if err != nil {
		return mailTemplate{}, err
	}
	t.ID = "tpl-" + randomHex(6)
	t.CreatedAt = s.now().UTC().Format(time.RFC3339)
	return t, s.saveTemplates(append(list, t))
}

func (s *store) templates(account string) ([]mailTemplate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.loadTemplates()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list, func(t mailTemplate) bool { return t.Account != account }), nil
}

func (s *store) template(account, id string) (mailTemplate, error) {
	list, err := s.templates(account)
	if err != nil {
		return mailTemplate{}, err
	}
	for _, t := range list {
		if t.ID == id {
			return t, nil
		}
	}
	return mailTemplate{}, fmt.Errorf("Template %q not found on account %q", id, account)
}

func (s *store) deleteTemplate(account, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.loadTemplates()
	if err != nil {
		return err
	}
	kept := slices.DeleteFunc(slices.Clone(list), func(t mailTemplate) bool { return t.Account == account && t.ID == id })
	if len(kept) == len(list) {
		return fmt.Errorf("Template %q not found on account %q", id, account)
	}
	return s.saveTemplates(kept)
}
