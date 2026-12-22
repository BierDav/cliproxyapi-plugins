package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

const (
	defaultBreadcrumbs = 20
	// maxFrames is how long a stack trace may be before library frames are
	// left out; its first topFrames are always shown.
	maxFrames = 40
	topFrames = 8
	maxValue  = 1000
)

type tag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type event struct {
	EventID     string         `json:"eventID"`
	GroupID     string         `json:"groupID"`
	Title       string         `json:"title"`
	Message     string         `json:"message"`
	Culprit     string         `json:"culprit"`
	Platform    string         `json:"platform"`
	Type        string         `json:"type"`
	DateCreated string         `json:"dateCreated"`
	Received    string         `json:"dateReceived"`
	Tags        []tag          `json:"tags"`
	User        map[string]any `json:"user"`
	Contexts    map[string]any `json:"contexts"`
	Extra       map[string]any `json:"context"`
	Entries     []struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	} `json:"entries"`
	Errors []struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"errors"`
	NextID     string `json:"nextEventID"`
	PreviousID string `json:"previousEventID"`
	Occurrence *struct {
		Subtitle string `json:"subtitle"`
		Evidence []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"evidenceDisplay"`
	} `json:"occurrence"`
}

type stacktrace struct {
	Frames []frame `json:"frames"`
}

// frame is a stack frame. Lines and addresses differ by platform and
// version, so they are kept as they come.
type frame struct {
	Filename string         `json:"filename"`
	AbsPath  string         `json:"absPath"`
	Module   string         `json:"module"`
	Package  string         `json:"package"`
	Function string         `json:"function"`
	LineNo   *int           `json:"lineNo"`
	ColNo    *int           `json:"colNo"`
	InApp    bool           `json:"inApp"`
	Address  string         `json:"instructionAddr"`
	Context  [][]any        `json:"context"`
	Vars     map[string]any `json:"vars"`
}

type exception struct {
	Type       string          `json:"type"`
	Value      string          `json:"value"`
	Module     string          `json:"module"`
	ThreadID   json.RawMessage `json:"threadId"`
	Stacktrace *stacktrace     `json:"stacktrace"`
	Mechanism  *struct {
		Type    string `json:"type"`
		Handled *bool  `json:"handled"`
	} `json:"mechanism"`
}

type thread struct {
	ID         json.RawMessage `json:"id"`
	Name       string          `json:"name"`
	Crashed    bool            `json:"crashed"`
	Current    bool            `json:"current"`
	State      string          `json:"state"`
	Stacktrace *stacktrace     `json:"stacktrace"`
}

type breadcrumb struct {
	Timestamp string         `json:"timestamp"`
	Type      string         `json:"type"`
	Category  string         `json:"category"`
	Level     string         `json:"level"`
	Message   string         `json:"message"`
	Data      map[string]any `json:"data"`
}

func writeIssue(b *strings.Builder, it issue) {
	s := it.summary()
	fmt.Fprintf(b, "# %s: %s\n", s.ShortID, s.Title)
	line := func(name, value string) {
		if value != "" {
			fmt.Fprintf(b, "%s: %s\n", name, value)
		}
	}
	line("Culprit", s.Culprit)
	line("Project", s.Project)
	line("Status", strings.TrimSuffix(s.Status+" ("+s.Substatus+")", " ()"))
	line("Level", s.Level)
	line("Priority", s.Priority)
	line("Category", it.Category)
	line("Assigned to", s.AssignedTo)
	fmt.Fprintf(b, "Events: %s, users: %d\nFirst seen: %s\nLast seen: %s\n", s.Events, s.Users, s.FirstSeen, s.LastSeen)
	if it.FirstRelease != nil {
		line("First release", it.FirstRelease.Version)
	}
	if it.LastRelease != nil {
		line("Last release", it.LastRelease.Version)
	}
	line("Issue ID", s.ID)
	line("URL", s.URL)
}

// writeEvent formats an event for reading: what happened first, then where,
// then the circumstances.
func writeEvent(b *strings.Builder, ev event, view EventView) {
	fmt.Fprintf(b, "## Event %s\n", ev.EventID)
	fmt.Fprintf(b, "Time: %s\n", firstNonEmpty(ev.DateCreated, ev.Received))
	if ev.Title != "" {
		fmt.Fprintf(b, "Title: %s\n", clip(ev.Title, 300))
	}
	if ev.Platform != "" {
		fmt.Fprintf(b, "Platform: %s\n", ev.Platform)
	}
	if ev.PreviousID != "" {
		fmt.Fprintf(b, "Older event: %s\n", ev.PreviousID)
	}
	if ev.NextID != "" {
		fmt.Fprintf(b, "Newer event: %s\n", ev.NextID)
	}
	if ev.Occurrence != nil {
		if ev.Occurrence.Subtitle != "" {
			fmt.Fprintf(b, "Detected: %s\n", clip(ev.Occurrence.Subtitle, maxValue))
		}
		for _, e := range ev.Occurrence.Evidence {
			fmt.Fprintf(b, "- %s: %s\n", clip(e.Name, 100), clip(e.Value, maxValue))
		}
	}

	entries := map[string]json.RawMessage{}
	for _, e := range ev.Entries {
		entries[e.Type] = e.Data
	}
	var message struct {
		Formatted string `json:"formatted"`
		Message   string `json:"message"`
	}
	_ = json.Unmarshal(entries["message"], &message)
	if text := firstNonEmpty(message.Formatted, message.Message, ev.Message); text != "" {
		fmt.Fprintf(b, "\n### Message\n%s\n", limitRunes(text, 4000))
	}

	var exceptions struct {
		Values []exception `json:"values"`
	}
	_ = json.Unmarshal(entries["exception"], &exceptions)
	hasTrace := false
	if len(exceptions.Values) > 0 {
		b.WriteString("\n### Exception (most recent call first)\n")
		// Sentry lists the root cause first; read from what was thrown last.
		slices.Reverse(exceptions.Values)
		for i, e := range exceptions.Values {
			if i > 0 {
				b.WriteString("Caused by: ")
			}
			name := e.Type
			if e.Module != "" && !strings.HasPrefix(e.Type, e.Module) {
				name = e.Module + "." + e.Type
			}
			fmt.Fprintf(b, "%s: %s", name, limitRunes(e.Value, 2000))
			if m := e.Mechanism; m != nil && m.Handled != nil && !*m.Handled {
				fmt.Fprintf(b, " [unhandled, %s]", m.Type)
			}
			b.WriteByte('\n')
			if e.Stacktrace != nil && len(e.Stacktrace.Frames) > 0 {
				hasTrace = true
				writeFrames(b, e.Stacktrace.Frames, view.AllFrames)
			}
		}
	}

	var plain stacktrace
	_ = json.Unmarshal(entries["stacktrace"], &plain)
	if len(plain.Frames) > 0 {
		hasTrace = true
		b.WriteString("\n### Stack trace (most recent call first)\n")
		writeFrames(b, plain.Frames, view.AllFrames)
	}

	var threads struct {
		Values []thread `json:"values"`
	}
	_ = json.Unmarshal(entries["threads"], &threads)
	writeThreads(b, threads.Values, view, hasTrace)

	var request struct {
		Method string `json:"method"`
		URL    string `json:"url"`
	}
	_ = json.Unmarshal(entries["request"], &request)
	if request.URL != "" {
		fmt.Fprintf(b, "\n### Request\n%s %s\n", request.Method, clip(request.URL, maxValue))
	}

	var crumbs struct {
		Values []breadcrumb `json:"values"`
	}
	_ = json.Unmarshal(entries["breadcrumbs"], &crumbs)
	writeBreadcrumbs(b, crumbs.Values, view.Breadcrumbs)

	if user := userText(ev.User); user != "" {
		fmt.Fprintf(b, "\nUser: %s\n", user)
	}
	if len(ev.Tags) > 0 {
		fmt.Fprintf(b, "\n### Tags\n%s\n", clip(tagText(ev.Tags), 4000))
	}
	if len(ev.Contexts) > 0 {
		b.WriteString("\n### Contexts\n")
		for _, name := range sortedKeys(ev.Contexts) {
			// Custom contexts may be any JSON value.
			text := ""
			if fields, ok := ev.Contexts[name].(map[string]any); ok {
				text = pairs(fields, "type")
			} else if ev.Contexts[name] != nil {
				text = valueText(ev.Contexts[name])
			}
			if text != "" {
				fmt.Fprintf(b, "%s: %s\n", clip(name, 100), text)
			}
		}
	}
	if len(ev.Extra) > 0 {
		b.WriteString("\n### Extra data\n")
		for _, name := range sortedKeys(ev.Extra) {
			fmt.Fprintf(b, "%s: %s\n", clip(name, 100), valueText(ev.Extra[name]))
		}
	}
	if len(ev.Errors) > 0 {
		b.WriteString("\n### Processing problems\n")
		seen := map[string]bool{}
		for _, e := range ev.Errors {
			if text := clip(e.Type+": "+e.Message, 300); !seen[text] {
				seen[text] = true
				fmt.Fprintf(b, "- %s\n", text)
			}
		}
	}
}

// writeThreads shows the crashed (or else the current) thread unless an
// exception already has the stack trace, and every thread on request.
func writeThreads(b *strings.Builder, threads []thread, view EventView, hasTrace bool) {
	if len(threads) == 0 {
		return
	}
	shown := func(thread) bool { return view.AllThreads }
	if !view.AllThreads && !hasTrace {
		crashed := slices.ContainsFunc(threads, func(t thread) bool { return t.Crashed })
		shown = func(t thread) bool { return t.Crashed || !crashed && t.Current }
	}
	hidden := 0
	b.WriteString("\n### Threads\n")
	for _, t := range threads {
		if !shown(t) {
			hidden++
			continue
		}
		fmt.Fprintf(b, "Thread %s %q", strings.Trim(string(t.ID), `"`), t.Name)
		if t.Crashed {
			b.WriteString(" [crashed]")
		}
		if t.State != "" {
			fmt.Fprintf(b, " [%s]", t.State)
		}
		b.WriteByte('\n')
		if t.Stacktrace != nil {
			writeFrames(b, t.Stacktrace.Frames, view.AllFrames)
		}
	}
	if hidden > 0 {
		fmt.Fprintf(b, "%d threads not shown; set all_threads to see them.\n", hidden)
	}
}

// writeFrames prints frames, which Sentry orders oldest call first, starting
// with the most recent call. The first frame of the app shows its source and
// variables.
func writeFrames(b *strings.Builder, frames []frame, all bool) {
	detailed, skipped := false, 0
	flush := func() {
		if skipped > 0 {
			fmt.Fprintf(b, "    ... %d library frames\n", skipped)
			skipped = 0
		}
	}
	for i := len(frames) - 1; i >= 0; i-- {
		f := frames[i]
		if !all && len(frames) > maxFrames && !f.InApp && len(frames)-1-i >= topFrames {
			skipped++
			continue
		}
		flush()
		fmt.Fprintf(b, "    at %s\n", f)
		if f.InApp && !detailed {
			detailed = true
			writeSource(b, f)
		}
	}
	flush()
}

func (f frame) String() string {
	var s strings.Builder
	s.WriteString(firstNonEmpty(f.Function, f.Address, "<unknown>"))
	if f.Module != "" && !strings.HasPrefix(f.Function, f.Module) {
		fmt.Fprintf(&s, " in %s", f.Module)
	}
	file := firstNonEmpty(f.Filename, f.AbsPath)
	if file == "" && f.Package != "" {
		file = f.Package[strings.LastIndexAny(f.Package, `/\`)+1:]
	}
	if file != "" {
		if f.LineNo != nil {
			file += fmt.Sprintf(":%d", *f.LineNo)
			if f.ColNo != nil {
				file += fmt.Sprintf(":%d", *f.ColNo)
			}
		}
		fmt.Fprintf(&s, " (%s)", file)
	}
	if f.InApp {
		s.WriteString(" [app]")
	}
	return clip(s.String(), 500)
}

func writeSource(b *strings.Builder, f frame) {
	for _, line := range f.Context {
		if len(line) != 2 {
			continue
		}
		number, _ := line[0].(float64)
		text, _ := line[1].(string)
		marker := " "
		if f.LineNo != nil && int(number) == *f.LineNo {
			marker = ">"
		}
		fmt.Fprintf(b, "      %s %d | %s\n", marker, int(number), limitRunes(strings.TrimRight(text, "\r\n"), 200))
	}
	if len(f.Vars) > 0 {
		fmt.Fprintf(b, "      variables: %s\n", clip(pairs(f.Vars), 2000))
	}
}

func writeBreadcrumbs(b *strings.Builder, crumbs []breadcrumb, limit *int) {
	n := defaultBreadcrumbs
	if limit != nil {
		n = max(*limit, 0)
	}
	if len(crumbs) == 0 || n == 0 {
		return
	}
	fmt.Fprintf(b, "\n### Breadcrumbs (oldest first, last %d of %d)\n", min(n, len(crumbs)), len(crumbs))
	for _, c := range crumbs[max(len(crumbs)-n, 0):] {
		fmt.Fprintf(b, "%s [%s] %s", c.Timestamp, firstNonEmpty(c.Category, c.Type, "default"), clip(c.Message, 500))
		if c.Level != "" && c.Level != "info" {
			fmt.Fprintf(b, " (%s)", c.Level)
		}
		if data := pairs(c.Data); data != "" {
			fmt.Fprintf(b, " {%s}", clip(data, 500))
		}
		b.WriteByte('\n')
	}
}

func userText(user map[string]any) string {
	kept := map[string]any{}
	for _, k := range []string{"id", "email", "username", "name", "ip_address"} {
		if user[k] != nil {
			kept[k] = user[k]
		}
	}
	return pairs(kept)
}

func tagText(tags []tag) string {
	parts := make([]string, len(tags))
	for i, t := range tags {
		parts[i] = t.Key + "=" + t.Value
	}
	return strings.Join(parts, ", ")
}

// pairs prints a map as "key=value, ..." in key order, without empty values
// and the keys in skip.
func pairs(m map[string]any, skip ...string) string {
	var parts []string
	for _, k := range sortedKeys(m) {
		if m[k] == nil || m[k] == "" || slices.Contains(skip, k) {
			continue
		}
		parts = append(parts, k+"="+valueText(m[k]))
	}
	return strings.Join(parts, ", ")
}

func valueText(v any) string {
	if s, ok := v.(string); ok {
		return clip(s, maxValue)
	}
	s, _ := toJSON(v)
	return clip(s, maxValue)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// limitRunes cuts s like clip but keeps its line breaks.
func limitRunes(s string, n int) string {
	s = strings.ToValidUTF8(s, "")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
