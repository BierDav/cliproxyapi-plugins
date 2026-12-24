package gws

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Google Tasks tools (workspace-mcp gtasks/tasks_tools.py). Every answer also
// has structured content, because the text shortens notes and is no fit for
// scripts.

const (
	defaultTasks    = 20
	maxTasks        = 10_000
	maxTasksPerPage = 100
)

// taskList and task are the structured content of the Tasks tools.
type taskList struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Updated string `json:"updated,omitempty"`
}

type task struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Notes string `json:"notes"`
	// Due is a date (YYYY-MM-DD): Google keeps no time.
	Due         *string `json:"due"`
	Completed   bool    `json:"completed"`
	CompletedAt string  `json:"completed_at,omitempty"`
	Parent      string  `json:"parent,omitempty"`
	Position    string  `json:"position,omitempty"`
	Updated     string  `json:"updated,omitempty"`
	URL         string  `json:"url,omitempty"`
	Hidden      bool    `json:"hidden,omitempty"`
	Deleted     bool    `json:"deleted,omitempty"`
}

func newTaskList(o jobj) taskList {
	return taskList{ID: o.s("id", ""), Title: o.s("title", ""), Updated: o.s("updated", "")}
}

func newTask(o jobj) task {
	t := task{ID: o.s("id", ""), Title: o.s("title", ""), Notes: o.s("notes", ""), Completed: o.s("status", "") == "completed",
		CompletedAt: o.s("completed", ""), Parent: o.s("parent", ""), Position: o.s("position", ""), Updated: o.s("updated", ""),
		URL: o.s("webViewLink", ""), Hidden: o.boolean("hidden"), Deleted: o.boolean("deleted")}
	if due := o.s("due", ""); len(due) >= 10 {
		due = due[:10]
		t.Due = &due
	}
	return t
}

// pageToken is null in structured content when there are no more results.
func pageToken(token string) *string {
	if token == "" {
		return nil
	}
	return &token
}

// uncertainError is a failed write that Google may have carried out.
type uncertainError struct{ error }

func (e *uncertainError) Unwrap() error { return e.error }

// create sends a request that must not be repeated blindly.
func (c *client) create(ctx context.Context, rawURL string, body, out any) error {
	// Without a token nothing was sent.
	if _, err := c.token(ctx); err != nil {
		return err
	}
	err := c.do(ctx, http.MethodPost, rawURL, body, out)
	if status := statusOf(err); err != nil && (status == 0 || status >= 500) {
		return &uncertainError{err}
	}
	return err
}

// tasksError says what is missing when the account or the Google Cloud
// project isn't set up for Google Tasks.
func tasksError(t *toolCall, err error) error {
	var api *apiError
	if !errors.As(err, &api) || api.Status != http.StatusForbidden {
		return err
	}
	switch {
	case api.hasReason("ACCESS_TOKEN_SCOPE_INSUFFICIENT"), api.hasReason("insufficientPermissions"):
		return userErrorf("The Google account %s is linked without access to Google Tasks. "+
			"Ask the user to link it again on the CLIProxyAPI dashboard and to allow access to their tasks there. "+
			"Gmail, Calendar and Contacts work without that.", t.email)
	case api.hasReason("SERVICE_DISABLED"), api.hasReason("accessNotConfigured"):
		return userErrorf("The Google Tasks API is not enabled in the Google Cloud project of the plugin's OAuth client. " +
			"Ask the user to enable it at https://console.cloud.google.com/apis/library/tasks.googleapis.com and to try again a few minutes later.")
	}
	return err
}

// tasksTool adds tasksError to a handler.
func tasksTool(h handler) handler {
	return func(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
		out, err := h(ctx, t, raw)
		return out, tasksError(t, err)
	}
}

// --- Task lists --------------------------------------------------------------

func listTaskLists(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		MaxResults int    `json:"max_results"`
		PageToken  string `json:"page_token"`
	}{MaxResults: 1000}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	q := url.Values{"maxResults": {strconv.Itoa(in.MaxResults)}}
	if in.PageToken != "" {
		q.Set("pageToken", in.PageToken)
	}
	var resp struct {
		Items         []jobj `json:"items"`
		NextPageToken string `json:"nextPageToken"`
	}
	if err := t.c.getRetry(ctx, t.c.tasks("users/@me/lists", q), &resp); err != nil {
		return output{}, err
	}
	lists := []taskList{}
	var b strings.Builder
	for _, l := range resp.Items {
		lists = append(lists, newTaskList(l))
		fmt.Fprintf(&b, "- %s (ID: %s)\n  Updated: %s\n", l.s("title", ""), l.s("id", ""), l.s("updated", "N/A"))
	}
	text := "Task Lists for " + t.email + ":\n" + b.String()
	if len(lists) == 0 {
		text = "No task lists found for " + t.email + "."
	}
	if resp.NextPageToken != "" {
		text += "\nNext page token: " + resp.NextPageToken
	}
	return output{text: text, structured: map[string]any{"task_lists": lists, "next_page_token": pageToken(resp.NextPageToken)}}, nil
}

func getTaskList(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	var in struct {
		TaskListID string `json:"task_list_id"`
	}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	if in.TaskListID == "" {
		return output{}, userErrorf("task_list_id is required")
	}
	var l jobj
	if err := t.c.getRetry(ctx, t.c.tasks("users/@me/lists/"+seg(in.TaskListID), nil), &l); err != nil {
		return output{}, err
	}
	return taskListOutput("Task List Details for "+t.email, l, "Updated", true), nil
}

// taskListOutput describes one task list. dated labels its time of change.
func taskListOutput(heading string, l jobj, dated string, link bool) output {
	lines := []string{heading + ":", "- Title: " + l.s("title", ""), "- ID: " + l.s("id", ""), "- " + dated + ": " + l.s("updated", "N/A")}
	if link {
		lines = append(lines, "- Self Link: "+l.s("selfLink", "N/A"))
	}
	return output{text: strings.Join(lines, "\n"), structured: map[string]any{"task_list": newTaskList(l)}}
}

func manageTaskList(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	var in struct {
		Action     string `json:"action"`
		TaskListID string `json:"task_list_id"`
		Title      string `json:"title"`
	}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	switch in.Action {
	case "create", "update", "delete", "clear_completed":
	default:
		return output{}, userErrorf("Invalid action '%s'. Must be one of: create, update, delete, clear_completed", in.Action)
	}
	if in.Action != "create" && in.TaskListID == "" {
		return output{}, userErrorf("'task_list_id' is required for the '%s' action.", in.Action)
	}
	if (in.Action == "create" || in.Action == "update") && in.Title == "" {
		return output{}, userErrorf("'title' is required for the '%s' action.", in.Action)
	}
	listURL := t.c.tasks("users/@me/lists/"+seg(in.TaskListID), nil)
	var l jobj
	switch in.Action {
	case "create":
		if err := t.c.create(ctx, t.c.tasks("users/@me/lists", nil), map[string]any{"title": in.Title}, &l); err != nil {
			return output{}, err
		}
		return taskListOutput("Task List Created for "+t.email, l, "Created", true), nil
	case "update":
		if err := t.c.do(ctx, http.MethodPatch, listURL, map[string]any{"title": in.Title}, &l); err != nil {
			return output{}, err
		}
		return taskListOutput("Task List Updated for "+t.email, l, "Updated", false), nil
	case "delete":
		if err := t.c.do(ctx, http.MethodDelete, listURL, nil, nil); err != nil {
			return output{}, err
		}
		return output{text: fmt.Sprintf("Task list %s has been deleted for %s. All tasks in this list have also been deleted.", in.TaskListID, t.email),
			structured: map[string]any{"deleted_task_list_id": in.TaskListID}}, nil
	}
	if err := t.c.do(ctx, http.MethodPost, t.c.tasks("lists/"+seg(in.TaskListID)+"/clear", nil), nil, nil); err != nil {
		return output{}, err
	}
	return output{text: fmt.Sprintf("All completed tasks have been cleared from task list %s for %s. The tasks are now hidden and won't appear in default task list views.", in.TaskListID, t.email),
		structured: map[string]any{"cleared_task_list_id": in.TaskListID}}, nil
}

// --- Tasks -------------------------------------------------------------------

// taskDate reads the day of a due date as it is written, whatever its offset.
// Google drops the time, so a local midnight sent as it is could end up on the
// day before.
func taskDate(value string) (time.Time, bool) {
	date, _, timed := strings.Cut(strings.TrimSpace(value), "T")
	if timed {
		if _, _, ok := parseISO(strings.TrimSpace(value)); !ok {
			return time.Time{}, false
		}
	}
	day, err := time.Parse(time.DateOnly, date)
	return day, err == nil
}

// taskDay is a day as the Tasks API wants it.
func taskDay(day time.Time) string { return day.Format("2006-01-02T15:04:05.000Z") }

func listTasks(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		TaskListID    string `json:"task_list_id"`
		MaxResults    int    `json:"max_results"`
		PageToken     string `json:"page_token"`
		ShowCompleted bool   `json:"show_completed"`
		ShowDeleted   bool   `json:"show_deleted"`
		ShowHidden    bool   `json:"show_hidden"`
		ShowAssigned  bool   `json:"show_assigned"`
		CompletedMax  string `json:"completed_max"`
		CompletedMin  string `json:"completed_min"`
		DueMax        string `json:"due_max"`
		DueMin        string `json:"due_min"`
		UpdatedMin    string `json:"updated_min"`
	}{ShowCompleted: true}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	if in.TaskListID == "" {
		return output{}, userErrorf("task_list_id is required")
	}
	if in.MaxResults <= 0 {
		in.MaxResults = defaultTasks
	}
	q := url.Values{
		"showCompleted": {strconv.FormatBool(in.ShowCompleted)},
		"showDeleted":   {strconv.FormatBool(in.ShowDeleted)},
		"showHidden":    {strconv.FormatBool(in.ShowHidden)},
		"showAssigned":  {strconv.FormatBool(in.ShowAssigned)},
	}
	for name, value := range map[string]string{"completedMax": in.CompletedMax, "completedMin": in.CompletedMin, "updatedMin": in.UpdatedMin} {
		if value != "" {
			q.Set(name, value)
		}
	}
	if in.DueMin != "" {
		day, ok := taskDate(in.DueMin)
		if !ok {
			return output{}, invalidDate("due_min", in.DueMin)
		}
		q.Set("dueMin", taskDay(day))
	}
	if in.DueMax != "" {
		day, ok := taskDate(in.DueMax)
		if !ok {
			return output{}, invalidDate("due_max", in.DueMax)
		}
		// Google leaves out tasks due at dueMax itself.
		q.Set("dueMax", taskDay(day.AddDate(0, 0, 1)))
	}
	items, next := []jobj{}, in.PageToken
	for remaining := min(in.MaxResults, maxTasks); remaining > 0; {
		q.Set("maxResults", strconv.Itoa(min(remaining, maxTasksPerPage)))
		if next != "" {
			q.Set("pageToken", next)
		}
		var page struct {
			Items         []jobj `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := t.c.getRetry(ctx, t.c.tasks("lists/"+seg(in.TaskListID)+"/tasks", q), &page); err != nil {
			return output{}, err
		}
		items, next = append(items, page.Items...), page.NextPageToken
		remaining -= len(page.Items)
		// An empty page with a token could go on forever; the caller gets the
		// token instead.
		if next == "" || len(page.Items) == 0 {
			break
		}
	}
	tasks := make([]task, len(items))
	for i, item := range items {
		tasks[i] = newTask(item)
	}
	text := fmt.Sprintf("Tasks in list %s for %s:\n%s", in.TaskListID, t.email, tasksText(items))
	if len(items) == 0 {
		text = fmt.Sprintf("No tasks found in task list %s for %s.", in.TaskListID, t.email)
		if next != "" {
			text += "\n"
		}
	}
	if next != "" {
		text += "Next page token: " + next + "\n"
	}
	return output{text: text, structured: map[string]any{"tasks": tasks, "next_page_token": pageToken(next)}}, nil
}

func invalidDate(name, value string) error {
	return userErrorf("Invalid %s format. Expected a date (e.g., '2026-04-25') or an RFC 3339 datetime (e.g., '2026-04-25T00:00:00Z'), got '%s'", name, value)
}

// taskNode is a task in the text's tree. A subtask whose parent is on another
// page or filtered out gets a placeholder parent without a task.
type taskNode struct {
	id       string
	task     jobj
	subtasks []*taskNode
}

// tasksText renders tasks in their order, with subtasks below their parents.
func tasksText(items []jobj) string {
	nodes := map[string]*taskNode{}
	for _, item := range items {
		nodes[item.s("id", "")] = &taskNode{id: item.s("id", ""), task: item}
	}
	root := &taskNode{}
	placeholders := 0
	for _, item := range items {
		parent := root
		if id := item.s("parent", ""); id != "" {
			if parent = nodes[id]; parent == nil {
				parent = &taskNode{id: id}
				nodes[id] = parent
				root.subtasks = append(root.subtasks, parent)
				placeholders++
			}
		}
		parent.subtasks = append(parent.subtasks, nodes[item.s("id", "")])
	}
	var b strings.Builder
	root.write(&b, 0)
	if placeholders > 0 {
		fmt.Fprintf(&b, `
%d tasks with title Unknown parent are included as placeholders.
These placeholders contain subtasks whose parents were not present in the task list.
This can occur due to pagination. Callers can often avoid this problem if max_results is large enough to contain all tasks (subtasks and their parents) without paging.
This can also occur due to filtering that excludes parent tasks while including their subtasks or due to deleted or hidden parent tasks.
`, placeholders)
	}
	return b.String()
}

// write renders the subtasks of n. Positions are zero-padded numbers; tasks
// without one come last.
func (n *taskNode) write(b *strings.Builder, level int) {
	position := func(n *taskNode) string { return orDefault(n.task.s("position", ""), "~") }
	slices.SortStableFunc(n.subtasks, func(x, y *taskNode) int { return cmp.Compare(position(x), position(y)) })
	indent, bullet := strings.Repeat("  ", level), "-"
	if level > 0 {
		bullet = "*"
	}
	for _, s := range n.subtasks {
		title := s.task.s("title", "Untitled")
		if s.task == nil {
			title = "Unknown parent"
		}
		line := func(format string, args ...any) { b.WriteString(indent + fmt.Sprintf(format, args...) + "\n") }
		line("%s %s (ID: %s)", bullet, title, s.id)
		line("  Status: %s", orDefault(s.task.s("status", ""), "N/A"))
		if due := s.task.s("due", ""); due != "" {
			line("  Due: %s", due)
		}
		if notes := s.task.s("notes", ""); notes != "" {
			if runeLen(notes) > 100 {
				notes = string([]rune(notes)[:100]) + "..."
			}
			line("  Notes: %s", notes)
		}
		if done := s.task.s("completed", ""); done != "" {
			line("  Completed: %s", done)
		}
		line("  Updated: %s", orDefault(s.task.s("updated", ""), "N/A"))
		b.WriteString("\n")
		s.write(b, level+1)
	}
}

// taskOutput describes one task: its title, ID, status and time of change,
// then the given fields that it has.
func taskOutput(heading string, o jobj, fields ...[2]string) output {
	lines := []string{heading + ":", "- Title: " + o.s("title", "Untitled"), "- ID: " + o.s("id", ""),
		"- Status: " + o.s("status", "N/A"), "- Updated: " + o.s("updated", "N/A")}
	for _, f := range fields {
		if v := o.s(f[0], ""); v != "" {
			lines = append(lines, "- "+f[1]+": "+v)
		}
	}
	return output{text: strings.Join(lines, "\n"), structured: map[string]any{"task": newTask(o)}}
}

func getTask(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	var in struct {
		TaskListID string `json:"task_list_id"`
		TaskID     string `json:"task_id"`
	}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	if in.TaskListID == "" || in.TaskID == "" {
		return output{}, userErrorf("task_list_id and task_id are required")
	}
	var o jobj
	if err := t.c.getRetry(ctx, t.c.tasks("lists/"+seg(in.TaskListID)+"/tasks/"+seg(in.TaskID), nil), &o); err != nil {
		return output{}, err
	}
	return taskOutput("Task Details for "+t.email, o, [2]string{"due", "Due Date"}, [2]string{"completed", "Completed"}, [2]string{"notes", "Notes"},
		[2]string{"parent", "Parent Task ID"}, [2]string{"position", "Position"}, [2]string{"selfLink", "Self Link"}, [2]string{"webViewLink", "Web View Link"}), nil
}

func manageTask(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	var in struct {
		Action              string  `json:"action"`
		TaskListID          string  `json:"task_list_id"`
		TaskID              string  `json:"task_id"`
		Title               *string `json:"title"`
		Notes               *string `json:"notes"`
		Status              *string `json:"status"`
		Due                 *string `json:"due"`
		Parent              string  `json:"parent"`
		Previous            string  `json:"previous"`
		DestinationTaskList string  `json:"destination_task_list"`
	}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	if in.Status != nil && *in.Status != "needsAction" && *in.Status != "completed" {
		return output{}, userErrorf("invalid status: must be 'needsAction' or 'completed'")
	}
	body := map[string]any{}
	if in.Due != nil {
		day, ok := taskDate(*in.Due)
		if !ok {
			return output{}, invalidDate("due date", *in.Due)
		}
		body["due"] = taskDay(day)
	}
	switch in.Action {
	case "create", "update", "delete", "move":
	default:
		return output{}, userErrorf("Invalid action '%s'. Must be one of: create, update, delete, move", in.Action)
	}
	if in.TaskListID == "" {
		return output{}, userErrorf("task_list_id is required")
	}
	if in.Action != "create" && in.TaskID == "" {
		return output{}, userErrorf("'task_id' is required for the '%s' action.", in.Action)
	}
	place := url.Values{}
	for name, value := range map[string]string{"parent": in.Parent, "previous": in.Previous} {
		if value != "" {
			place.Set(name, value)
		}
	}
	tasksPath := "lists/" + seg(in.TaskListID) + "/tasks"
	taskPath := tasksPath + "/" + seg(in.TaskID)
	due, notes := [2]string{"due", "Due Date"}, [2]string{"notes", "Notes"}
	var o jobj
	switch in.Action {
	case "create":
		if in.Status != nil {
			return output{}, userErrorf("'status' is only supported for the 'update' action.")
		}
		if deref(in.Title) == "" {
			return output{}, userErrorf("'title' is required for the 'create' action.")
		}
		body["title"] = *in.Title
		if deref(in.Notes) != "" {
			body["notes"] = *in.Notes
		}
		if err := t.c.create(ctx, t.c.tasks(tasksPath, place), body, &o); err != nil {
			return output{}, err
		}
		return taskOutput("Task Created for "+t.email, o, due, notes, [2]string{"webViewLink", "Web View Link"}), nil
	case "update":
		if in.Title != nil {
			body["title"] = *in.Title
		}
		if in.Notes != nil {
			body["notes"] = *in.Notes
		}
		if in.Status != nil {
			body["status"] = *in.Status
			if *in.Status == "needsAction" {
				body["completed"] = nil
			}
		}
		// Only the changed fields: replacing the task (tasks.update) would
		// drop those this plugin doesn't know.
		if err := t.c.do(ctx, http.MethodPatch, t.c.tasks(taskPath, nil), body, &o); err != nil {
			return output{}, err
		}
		return taskOutput("Task Updated for "+t.email, o, due, notes, [2]string{"completed", "Completed"}), nil
	case "delete":
		if err := t.c.do(ctx, http.MethodDelete, t.c.tasks(taskPath, nil), nil, nil); err != nil {
			return output{}, err
		}
		return output{text: fmt.Sprintf("Task %s has been deleted from task list %s for %s.", in.TaskID, in.TaskListID, t.email),
			structured: map[string]any{"deleted_task_id": in.TaskID}}, nil
	}
	if in.DestinationTaskList != "" {
		place.Set("destinationTasklist", in.DestinationTaskList)
	}
	if err := t.c.do(ctx, http.MethodPost, t.c.tasks(taskPath+"/move", place), nil, &o); err != nil {
		return output{}, err
	}
	out := taskOutput("Task Moved for "+t.email, o, [2]string{"parent", "Parent Task ID"}, [2]string{"position", "Position"})
	var moved []string
	for _, m := range [][2]string{{"moved to task list ", in.DestinationTaskList}, {"made a subtask of ", in.Parent}, {"positioned after ", in.Previous}} {
		if m[1] != "" {
			moved = append(moved, m[0]+m[1])
		}
	}
	if len(moved) > 0 {
		out.text += "\n- Move Details: " + strings.Join(moved, ", ")
	}
	return out, nil
}
