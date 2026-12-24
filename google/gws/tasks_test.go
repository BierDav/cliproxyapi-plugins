package gws

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// structured calls a tool and returns its text and structured content.
func (h *harness) structured(t *testing.T, name string, args any) (string, map[string]any) {
	t.Helper()
	res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || res.IsError {
		t.Fatalf("%s = %+v %v", name, res, err)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil || out == nil {
		t.Fatalf("%s has no structured content: %s", name, raw)
	}
	return res.Content[0].(*mcp.TextContent).Text, out
}

func TestListTaskLists(t *testing.T) {
	h := newHarness(t)
	h.fake.json("GET /tasks/v1/users/@me/lists", `{"items":[{"id":"L1","title":"School","updated":"2026-12-20T08:00:00.000Z"},{"id":"L2","title":"Home"}],"nextPageToken":"n2"}`)
	text, got := h.structured(t, "list_task_lists", map[string]any{"max_results": 2})
	if want := "Task Lists for me@example.com:\n- School (ID: L1)\n  Updated: 2026-12-20T08:00:00.000Z\n- Home (ID: L2)\n  Updated: N/A\n\nNext page token: n2"; text != want {
		t.Errorf("text = %q", text)
	}
	want := map[string]any{"next_page_token": "n2", "task_lists": []any{
		map[string]any{"id": "L1", "title": "School", "updated": "2026-12-20T08:00:00.000Z"}, map[string]any{"id": "L2", "title": "Home"}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("structured = %v", got)
	}
	if q := h.fake.find("GET", "/tasks/v1/users/@me/lists")[0].Query; q.Get("maxResults") != "2" {
		t.Errorf("query = %v", q)
	}
}

func TestListTasksShowsSubtasksAndWholeNotes(t *testing.T) {
	h := newHarness(t)
	notes := "https://moodle.example.edu/mod/assign/view.php?id=1 " + strings.Repeat("ü", 100)
	h.fake.json("GET /tasks/v1/lists/L1/tasks", `{"items":[
		{"id":"b","title":"Second","status":"completed","completed":"2026-12-21T09:00:00.000Z","hidden":true,"position":"00000000000000000002","updated":"u2"},
		{"id":"a1","title":"Part","status":"needsAction","parent":"a","position":"00000000000000000001","updated":"u3"},
		{"id":"a","title":"First","status":"needsAction","due":"2027-01-07T00:00:00.000Z","notes":"`+notes+`","position":"00000000000000000001","updated":"u1","webViewLink":"https://tasks.example/a"},
		{"id":"x1","title":"Orphan","status":"needsAction","parent":"x","position":"00000000000000000001","updated":"u4"}]}`)
	text, got := h.structured(t, "list_tasks", map[string]any{"task_list_id": "L1", "show_hidden": true})
	want := "Tasks in list L1 for me@example.com:\n" +
		"- First (ID: a)\n  Status: needsAction\n  Due: 2027-01-07T00:00:00.000Z\n  Notes: " + string([]rune(notes)[:100]) + "...\n  Updated: u1\n\n" +
		"  * Part (ID: a1)\n    Status: needsAction\n    Updated: u3\n\n" +
		"- Second (ID: b)\n  Status: completed\n  Completed: 2026-12-21T09:00:00.000Z\n  Updated: u2\n\n" +
		"- Unknown parent (ID: x)\n  Status: N/A\n  Updated: N/A\n\n" +
		"  * Orphan (ID: x1)\n    Status: needsAction\n    Updated: u4\n\n" +
		"\n1 tasks with title Unknown parent are included as placeholders.\n"
	if !strings.HasPrefix(text, want) {
		t.Errorf("text = %s", text)
	}
	tasks := got["tasks"].([]any)
	if len(tasks) != 4 || got["next_page_token"] != nil {
		t.Fatalf("structured = %v", got)
	}
	first := map[string]any{"id": "a", "title": "First", "notes": notes, "due": "2027-01-07", "completed": false,
		"position": "00000000000000000001", "updated": "u1", "url": "https://tasks.example/a"}
	if !reflect.DeepEqual(tasks[2], first) {
		t.Errorf("task = %v", tasks[2])
	}
	done := map[string]any{"id": "b", "title": "Second", "notes": "", "due": nil, "completed": true, "completed_at": "2026-12-21T09:00:00.000Z",
		"position": "00000000000000000002", "updated": "u2", "hidden": true}
	if !reflect.DeepEqual(tasks[0], done) {
		t.Errorf("completed task = %v", tasks[0])
	}
	if _, listed := got["next_page_token"]; !listed {
		t.Error("the last page doesn't say that it is the last")
	}
	q := h.fake.find("GET", "/tasks/v1/lists/L1/tasks")[0].Query
	if q.Get("showCompleted") != "true" || q.Get("showHidden") != "true" || q.Get("showDeleted") != "false" || q.Get("maxResults") != "20" {
		t.Errorf("query = %v", q)
	}
}

func TestListTasksPages(t *testing.T) {
	h := newHarness(t)
	// 250 tasks, at most 100 a page.
	h.fake.on("GET /tasks/v1/lists/L1/tasks", func(w http.ResponseWriter, r *http.Request) {
		var start, size int
		_, _ = fmt.Sscan(r.URL.Query().Get("pageToken"), &start)
		_, _ = fmt.Sscan(r.URL.Query().Get("maxResults"), &size)
		if size > 100 {
			t.Errorf("maxResults = %d", size)
		}
		end := min(start+size, 250)
		items := []map[string]string{}
		for i := start; i < end; i++ {
			items = append(items, map[string]string{"id": fmt.Sprint("t", i), "title": "T"})
		}
		page := map[string]any{"items": items}
		if end < 250 {
			page["nextPageToken"] = fmt.Sprint(end)
		}
		_ = json.NewEncoder(w).Encode(page)
	})
	for _, c := range []struct {
		args map[string]any
		n    int
		next any
	}{
		{map[string]any{"task_list_id": "L1"}, 20, "20"},
		{map[string]any{"task_list_id": "L1", "max_results": 230}, 230, "230"},
		{map[string]any{"task_list_id": "L1", "max_results": 230, "page_token": "230"}, 20, nil},
		{map[string]any{"task_list_id": "L1", "max_results": 10000}, 250, nil},
	} {
		text, got := h.structured(t, "list_tasks", c.args)
		if len(got["tasks"].([]any)) != c.n || got["next_page_token"] != c.next {
			t.Errorf("%v: %d tasks, next page %v", c.args, len(got["tasks"].([]any)), got["next_page_token"])
		}
		if strings.Contains(text, "Next page token: ") != (c.next != nil) {
			t.Errorf("%v: text = %.80s", c.args, text)
		}
	}
	// A filter can leave a page empty although more follow.
	h.fake.json("GET /tasks/v1/lists/L2/tasks", `{"nextPageToken":"more"}`)
	text, got := h.structured(t, "list_tasks", map[string]any{"task_list_id": "L2"})
	if text != "No tasks found in task list L2 for me@example.com.\nNext page token: more\n" || got["next_page_token"] != "more" || len(got["tasks"].([]any)) != 0 {
		t.Errorf("empty page = %q %v", text, got)
	}
}

func TestListTasksDueRange(t *testing.T) {
	h := newHarness(t)
	h.fake.json("GET /tasks/v1/lists/L1/tasks", `{}`)
	h.ok(t, "list_tasks", map[string]any{"task_list_id": "L1", "due_min": "2026-12-31", "due_max": "2026-12-31T23:59:59+01:00"})
	q := h.fake.find("GET", "/tasks/v1/lists/L1/tasks")[0].Query
	if q.Get("dueMin") != "2026-12-31T00:00:00.000Z" || q.Get("dueMax") != "2027-01-01T00:00:00.000Z" {
		t.Errorf("query = %v", q)
	}
}

// echo answers a write with the task that Google would have afterwards.
func echo(before string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var o map[string]any
		_ = json.Unmarshal([]byte(before), &o)
		_ = json.NewDecoder(r.Body).Decode(&o)
		_ = json.NewEncoder(w).Encode(o)
	}
}

func TestCreateTask(t *testing.T) {
	h := newHarness(t)
	h.fake.on("POST /tasks/v1/lists/L1/tasks", echo(`{"id":"new","status":"needsAction","updated":"u"}`))
	// A local midnight is still that day, not the day before in UTC.
	for _, due := range []string{"2027-01-07", "2027-01-07T00:00:00+01:00", "2027-01-07T23:59:59Z"} {
		text, got := h.structured(t, "manage_task", map[string]any{"action": "create", "task_list_id": "L1", "title": "Study", "notes": "exam 7", "due": due})
		want := "Task Created for me@example.com:\n- Title: Study\n- ID: new\n- Status: needsAction\n- Updated: u\n- Due Date: 2027-01-07T00:00:00.000Z\n- Notes: exam 7"
		task := got["task"].(map[string]any)
		if text != want || task["id"] != "new" || task["due"] != "2027-01-07" || task["notes"] != "exam 7" || task["completed"] != false {
			t.Errorf("due %s: %q %v", due, text, got)
		}
	}
	sent := h.fake.find("POST", "/tasks/v1/lists/L1/tasks")
	if len(sent) != 3 || string(sent[1].Body) != `{"due":"2027-01-07T00:00:00.000Z","notes":"exam 7","title":"Study"}` {
		t.Errorf("sent = %s", sent[1].Body)
	}
}

func TestUpdateTaskSendsOnlyTheChange(t *testing.T) {
	h := newHarness(t)
	path := "/tasks/v1/lists/L1/tasks/t1"
	h.fake.on("PATCH "+path, echo(`{"id":"t1","title":"Essay","notes":"keep","status":"needsAction","updated":"u"}`))
	text, got := h.structured(t, "manage_task", map[string]any{"action": "update", "task_list_id": "L1", "task_id": "t1", "status": "completed"})
	if !strings.Contains(text, "Status: completed") || got["task"].(map[string]any)["completed"] != true || got["task"].(map[string]any)["notes"] != "keep" {
		t.Errorf("completed = %q %v", text, got)
	}
	h.ok(t, "manage_task", map[string]any{"action": "update", "task_list_id": "L1", "task_id": "t1", "status": "needsAction"})
	h.ok(t, "manage_task", map[string]any{"action": "update", "task_list_id": "L1", "task_id": "t1", "title": "Long essay", "due": "2027-01-08"})
	var bodies []string
	for _, r := range h.fake.find("PATCH", path) {
		bodies = append(bodies, string(r.Body))
	}
	want := []string{`{"status":"completed"}`, `{"completed":null,"status":"needsAction"}`, `{"due":"2027-01-08T00:00:00.000Z","title":"Long essay"}`}
	if !reflect.DeepEqual(bodies, want) {
		t.Errorf("sent = %v", bodies)
	}
}

func TestDeleteAndMoveTask(t *testing.T) {
	h := newHarness(t)
	h.fake.on("DELETE /tasks/v1/lists/L1/tasks/t1", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h.fake.json("POST /tasks/v1/lists/L1/tasks/t1/move", `{"id":"t1","title":"Essay","status":"needsAction","parent":"p","position":"0001","updated":"u"}`)
	text, got := h.structured(t, "manage_task", map[string]any{"action": "delete", "task_list_id": "L1", "task_id": "t1"})
	if text != "Task t1 has been deleted from task list L1 for me@example.com." || got["deleted_task_id"] != "t1" {
		t.Errorf("delete = %q %v", text, got)
	}
	text = h.ok(t, "manage_task", map[string]any{"action": "move", "task_list_id": "L1", "task_id": "t1", "parent": "p", "destination_task_list": "L2"})
	if !strings.HasSuffix(text, "- Parent Task ID: p\n- Position: 0001\n- Move Details: moved to task list L2, made a subtask of p") {
		t.Errorf("move = %q", text)
	}
	if q := h.fake.find("POST", "/tasks/v1/lists/L1/tasks/t1/move")[0].Query; q.Get("destinationTasklist") != "L2" || q.Get("parent") != "p" || q.Has("previous") {
		t.Errorf("query = %v", q)
	}
}

func TestManageTaskList(t *testing.T) {
	h := newHarness(t)
	h.fake.on("POST /tasks/v1/users/@me/lists", echo(`{"id":"L9","updated":"u"}`))
	h.fake.on("PATCH /tasks/v1/users/@me/lists/L9", echo(`{"id":"L9","updated":"u"}`))
	h.fake.on("DELETE /tasks/v1/users/@me/lists/L9", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h.fake.on("POST /tasks/v1/lists/L9/clear", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"action": "create", "title": "School"}, "Task List Created for me@example.com:\n- Title: School\n- ID: L9\n- Created: u\n- Self Link: N/A"},
		{map[string]any{"action": "update", "task_list_id": "L9", "title": "Uni"}, "Task List Updated for me@example.com:\n- Title: Uni\n- ID: L9\n- Updated: u"},
		{map[string]any{"action": "delete", "task_list_id": "L9"}, "Task list L9 has been deleted for me@example.com. All tasks in this list have also been deleted."},
		{map[string]any{"action": "clear_completed", "task_list_id": "L9"}, "All completed tasks have been cleared from task list L9 for me@example.com. The tasks are now hidden and won't appear in default task list views."},
	} {
		if text, _ := h.structured(t, "manage_task_list", c.args); text != c.want {
			t.Errorf("%v = %q", c.args, text)
		}
	}
}

func TestTasksRefuseBadInputWithoutARequest(t *testing.T) {
	h := newHarness(t)
	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"manage_task", map[string]any{"action": "finish", "task_list_id": "L1"}, "Invalid action 'finish'. Must be one of: create, update, delete, move"},
		{"manage_task", map[string]any{"action": "create", "task_list_id": "L1"}, "'title' is required for the 'create' action."},
		{"manage_task", map[string]any{"action": "create", "title": "x"}, "task_list_id is required"},
		{"manage_task", map[string]any{"action": "create", "task_list_id": "L1", "title": "x", "status": "completed"}, "'status' is only supported for the 'update' action."},
		{"manage_task", map[string]any{"action": "create", "task_list_id": "L1", "title": "x", "due": "tomorrow"}, "Invalid due date format. Expected a date"},
		{"manage_task", map[string]any{"action": "create", "task_list_id": "L1", "title": "x", "due": "2027-02-30"}, "Invalid due date format"},
		{"manage_task", map[string]any{"action": "update", "task_list_id": "L1"}, "'task_id' is required for the 'update' action."},
		{"manage_task", map[string]any{"action": "update", "task_list_id": "L1", "task_id": "t", "status": "done"}, "invalid status"},
		{"manage_task_list", map[string]any{"action": "delete"}, "'task_list_id' is required for the 'delete' action."},
		{"manage_task_list", map[string]any{"action": "create"}, "'title' is required for the 'create' action."},
		{"list_tasks", map[string]any{"task_list_id": "L1", "due_min": "soon"}, "Invalid due_min format"},
		{"list_tasks", map[string]any{}, "task_list_id is required"},
	} {
		if text, isErr := h.call(t, c.tool, c.args); !isErr || !strings.HasPrefix(text, c.want) {
			t.Errorf("%s %v = %q", c.tool, c.args, text)
		}
	}
	if len(h.fake.requests) != 0 {
		t.Errorf("requests = %v", h.fake.requests)
	}
}

func TestTasksSayWhatIsMissing(t *testing.T) {
	refuse := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, body)
		}
	}
	for name, c := range map[string]struct{ body, want string }{
		"linked before Tasks": {`{"error":{"code":403,"message":"Request had insufficient authentication scopes.","errors":[{"reason":"insufficientPermissions"}],"details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			"The Google account me@example.com is linked without access to Google Tasks. Ask the user to link it again"},
		"API disabled": {`{"error":{"code":403,"message":"Google Tasks API has not been used in project 1 before or it is disabled.","errors":[{"reason":"accessNotConfigured"}],"details":[{"reason":"SERVICE_DISABLED"}]}}`,
			"The Google Tasks API is not enabled in the Google Cloud project of the plugin's OAuth client. Ask the user to enable it at https://console.cloud.google.com/apis/library/tasks.googleapis.com"},
		"other refusal": {`{"error":{"code":403,"message":"No.","errors":[{"reason":"forbidden"}]}}`, "API error in manage_task: HTTP 403: No."},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.fake.on("POST /tasks/v1/lists/L1/tasks", refuse(c.body))
			text, isErr := h.call(t, "manage_task", map[string]any{"action": "create", "task_list_id": "L1", "title": "x"})
			if !isErr || !strings.HasPrefix(text, c.want) || strings.Contains(text, "may have created") {
				t.Errorf("answer = %q", text)
			}
		})
	}
}

func TestCreateWithAnUnknownOutcome(t *testing.T) {
	const doubt = "Google may have created it all the same: look before you try again."
	args := map[string]any{"action": "create", "task_list_id": "L1", "title": "x"}
	h := newHarness(t)
	h.fake.on("POST /tasks/v1/lists/L1/tasks", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	if text, isErr := h.call(t, "manage_task", args); !isErr || !strings.HasSuffix(text, doubt) {
		t.Errorf("after a 502 = %q", text)
	}
	h.fake.on("POST /tasks/v1/lists/L1/tasks", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	if text, isErr := h.call(t, "manage_task", args); !isErr || !strings.HasSuffix(text, doubt) {
		t.Errorf("after a broken connection = %q", text)
	}
	if n := len(h.fake.find("POST", "/tasks/v1/lists/L1/tasks")); n != 2 {
		t.Errorf("%d creations were sent, want one per call", n)
	}
	// Without an access token nothing was sent.
	h = newHarness(t)
	h.creds.RefreshToken = "revoked"
	if text, isErr := h.call(t, "manage_task", args); !isErr || strings.Contains(text, doubt) {
		t.Errorf("without a token = %q", text)
	}
}
