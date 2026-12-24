package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// newOverviewMoodle is a Moodle site for the overview tools, linked as the
// account of the test.
func newOverviewMoodle(t *testing.T) {
	t.Helper()
	useClock(t)
	day := int64(86400)
	now := testNow.Unix()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/webservice/rest/server.php" || r.ParseForm() != nil || r.PostForm.Get("wstoken") != "tok" {
			writeJSON(w, 200, map[string]any{"exception": "moodle_exception", "errorcode": "invalidtoken", "message": "Invalid token"})
			return
		}
		f := r.PostForm
		switch r.URL.Query().Get("wsfunction") {
		case "core_webservice_get_site_info":
			writeJSON(w, 200, map[string]any{"sitename": "Uni", "username": "stud", "fullname": "Student", "userid": 42, "release": "4.3",
				"functions": []any{map[string]any{"name": "mod_quiz_x"}, map[string]any{"name": "core_a"}}})
		case "core_enrol_get_users_courses":
			writeJSON(w, 200, []any{map[string]any{"id": 1, "shortname": "M1", "fullname": "Math"}, map[string]any{"id": 2, "shortname": "P1", "fullname": "Physics"}})
		case "core_course_get_updates_since":
			if days := (now - mustInt(f.Get("since"))) / day; days != 7 && days != 3 && days != 30 {
				t.Errorf("since = %s (%d days)", f.Get("since"), days)
			}
			if f.Get("courseid") == "2" {
				writeJSON(w, 200, map[string]any{"exception": "x", "errorcode": "nopermissions", "message": "no"})
				return
			}
			writeJSON(w, 200, map[string]any{"instances": []any{map[string]any{"contextlevel": "module", "id": 5, "updates": []any{
				map[string]any{"name": "configuration", "timeupdated": now - 2*day},
				map[string]any{"name": "fileslastmodified", "timeupdated": now - day},
			}}}})
		case "mod_assign_get_assignments":
			courses := []any{}
			for _, id := range []string{f.Get("courseids[0]"), f.Get("courseids[1]")} {
				switch id {
				case "1":
					courses = append(courses, map[string]any{"id": 1, "fullname": "Math", "assignments": []any{
						map[string]any{"id": 11, "name": "Soon", "duedate": now + 3*day},
						map[string]any{"id": 12, "name": "Late", "duedate": now - 5*day},
						map[string]any{"id": 13, "name": "Done", "duedate": now + day},
						map[string]any{"id": 14, "name": "Hidden", "duedate": 0},
						map[string]any{"id": 15, "name": "In class", "duedate": now - day},
					}})
				case "2":
					courses = append(courses, map[string]any{"id": 2, "fullname": "Physics", "assignments": []any{
						map[string]any{"id": 21, "name": "Later", "duedate": now + 20*day},
					}})
				}
			}
			writeJSON(w, 200, map[string]any{"courses": courses})
		case "mod_assign_get_submission_status":
			switch f.Get("assignid") {
			case "11":
				writeJSON(w, 200, map[string]any{"lastattempt": map[string]any{"submission": map[string]any{"status": "draft"}}})
			case "13":
				writeJSON(w, 200, map[string]any{"lastattempt": map[string]any{"submission": map[string]any{"status": "submitted"}, "gradingstatus": "graded"}})
			case "14":
				writeJSON(w, 200, map[string]any{"exception": "x", "errorcode": "nopermissions", "message": "no"})
			case "15":
				writeJSON(w, 200, map[string]any{"lastattempt": map[string]any{"submissionsenabled": false}})
			default:
				writeJSON(w, 200, map[string]any{"lastattempt": map[string]any{"submissionsenabled": true}})
			}
		case "mod_quiz_get_quizzes_by_courses":
			if f.Get("courseids[0]") != "1" {
				writeJSON(w, 200, map[string]any{"exception": "x", "errorcode": "nopermissions", "message": "no"})
				return
			}
			writeJSON(w, 200, map[string]any{"quizzes": []any{
				map[string]any{"id": 31, "name": "Quiz A", "grade": 10, "timeopen": now - day, "timeclose": now + day, "timelimit": 1800},
				map[string]any{"id": 32, "name": "Quiz B", "grade": 5, "timeclose": now - day},
				map[string]any{"id": 33, "name": "Quiz C", "grade": 5},
			}})
		case "mod_quiz_get_user_attempts":
			if f.Get("userid") != "42" || f.Get("status") != "all" {
				t.Errorf("attempts params %v", f)
			}
			switch f.Get("quizid") {
			case "31":
				writeJSON(w, 200, map[string]any{"attempts": []any{
					map[string]any{"state": "finished", "sumgrades": 6.5, "timefinish": now - day},
					map[string]any{"state": "finished", "sumgrades": 8, "timefinish": now - 3600},
				}})
			case "32":
				writeJSON(w, 200, map[string]any{"attempts": []any{}})
			default:
				writeJSON(w, 200, map[string]any{"exception": "x", "errorcode": "nopermissions", "message": "no"})
			}
		default:
			writeJSON(w, 200, map[string]any{"exception": "x", "errorcode": "invalidfunction", "message": "unknown"})
		}
	}))
	t.Cleanup(srv.Close)
	linkAccount(t, srv.URL, "tok")
}

func mustInt(s string) int64 {
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}

func TestSiteInfoAndCourses(t *testing.T) {
	newOverviewMoodle(t)
	cs := session(t)
	text, isErr := callText(t, cs, "moodle_site_info", nil)
	want := "Site: Uni\nAccount: stud (userid=42)\nMoodle version: 4.3\nAvailable functions: 2\n\ncore_a\nmod_quiz_x"
	if isErr || text != want {
		t.Fatalf("site info = %q", text)
	}
	text, isErr = callText(t, cs, "moodle_list_courses", nil)
	if want := "2 course(s)\n\n- [M1] Math (ID 1)\n- [P1] Physics (ID 2)"; isErr || text != want {
		t.Fatalf("courses = %q", text)
	}
}

func TestRecentUpdates(t *testing.T) {
	newOverviewMoodle(t)
	cs := session(t)
	text, isErr := callText(t, cs, "moodle_recent_updates", map[string]any{})
	var rows []map[string]any
	if isErr || json.Unmarshal([]byte(text), &rows) != nil || len(rows) != 2 {
		t.Fatalf("updates = %q", text)
	}
	// Newest first; course 2 refused and was skipped.
	want := map[string]any{"course_id": 1.0, "component": nil, "name": "fileslastmodified", "timeupdated": float64(testNow.Unix() - 86400),
		"itemurl": nil, "time_text": "2026-12-05 12:00"}
	if !reflect.DeepEqual(rows[0], want) || rows[1]["name"] != "configuration" {
		t.Fatalf("rows = %v", rows)
	}
	text, _ = callText(t, cs, "moodle_recent_updates", map[string]any{"course_ids": []int{2}, "days": 3})
	if text != "Nothing new in the last 3 days, or the site does not allow core_course_get_updates_since." {
		t.Fatalf("empty = %q", text)
	}
}

func TestPendingAssignments(t *testing.T) {
	newOverviewMoodle(t)
	cs := session(t)
	text, isErr := callText(t, cs, "moodle_pending_assignments", map[string]any{})
	var items []map[string]any
	if isErr || json.Unmarshal([]byte(text), &items) != nil {
		t.Fatalf("pending = %q", text)
	}
	got := []string{}
	for _, it := range items {
		days := "null"
		if d, ok := it["days_left"].(float64); ok {
			days = formatNumber(d)
		}
		got = append(got, it["name"].(string)+"/"+it["bucket"].(string)+"/"+days+"/"+it["status"].(string)+"/"+it["course"].(string))
	}
	want := []string{"Soon/due_soon/3/draft/Math", "Late/overdue/-5/new/Math", "Hidden/open/null/unknown(nopermissions)/Math",
		"In class/no_online_submission/-1/no_online_submission/Math", "Later/open/null/new/Physics"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pending = %v", got)
	}
	if !strings.Contains(text, `"due": "2026-12-09 12:00"`) || !strings.Contains(text, `"due": "unset"`) {
		t.Fatalf("due texts: %s", text)
	}
	text, _ = callText(t, cs, "moodle_pending_assignments", map[string]any{"course_ids": []int{}})
	if text != "No unsubmitted assignments." {
		t.Fatalf("none = %q", text)
	}
}

// Every way in which Moodle can answer about one assignment.
func TestSubmissionStates(t *testing.T) {
	for answer, want := range map[string]string{
		`{"lastattempt":{"submissionsenabled":true}}`:                                             "new",
		`{"lastattempt":{}}`:                                                                      "new",
		`{"lastattempt":{"submission":{"status":"reopened"}}}`:                                    "reopened",
		`{"lastattempt":{"submission":{"status":"new"},"teamsubmission":{"status":"submitted"}}}`: "submitted",
		`{"warnings":[]}`: "unknown(no_attempt_data)",
		`{"lastattempt":{"submission":{"status":"archived"}}}`:                             "unknown(unexpected_status: archived)",
		`{"lastattempt":{"submission":{"status":""}}}`:                                     "unknown(unexpected_status)",
		`{"lastattempt":{"submissionsenabled":false,"submission":{"status":"new"}}}`:       "no_online_submission",
		`{"lastattempt":{"submissionsenabled":false,"submission":{"status":"submitted"}}}`: "submitted",
	} {
		var status submissionStatus
		if err := json.Unmarshal([]byte(answer), &status); err != nil {
			t.Fatal(err)
		}
		if got := status.state(); got != want {
			t.Errorf("%s = %s, want %s", answer, got, want)
		}
	}
}

func TestWeeklyDigest(t *testing.T) {
	newOverviewMoodle(t)
	text, isErr := callText(t, session(t), "moodle_weekly_digest", map[string]any{"ahead_days": 30})
	if isErr {
		t.Fatal(text)
	}
	for _, want := range []string{
		"# Moodle digest\n\n- Site: Uni\n- Account: stud\n- Generated: 2026-12-06 12:00\n- Courses: 2",
		"## 1. New in the last 7 days\n\n| Course | Item | Updated |\n|---|---|---|\n| Math | fileslastmodified | 2026-12-05 12:00 |\n| Math | configuration | 2026-12-04 12:00 |",
		"## 2. Due in the next 30 days and not submitted\n\n| Course | Assignment | Due | Left |\n|---|---|---|---|\n| Math | Soon | 2026-12-09 12:00 | 3 days |\n| Physics | Later | 2026-12-26 12:00 | 20 days |",
		"## 3. Overdue and still not submitted\n\n| Course | Assignment | Due | Overdue |\n|---|---|---|---|\n| Math | Late | 2026-12-01 12:00 | 5 days |",
		"## 4. Not submitted, no deadline pressure\n\n- Math | Hidden (unknown(nopermissions)) | due: unset",
		"- Submitted/graded: 1\n- Not submitted: 3 (due soon 2, overdue 1, other 0)\n" +
			"- Unknown whether submitted: 1 (marked \"unknown\" above; Moodle did not say)\n- Without an online submission: 1 (In class)",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("digest lacks %q:\n%s", want, text)
		}
	}
}

func TestQuizStatus(t *testing.T) {
	newOverviewMoodle(t)
	cs := session(t)
	text, isErr := callText(t, cs, "moodle_quiz_status", map[string]any{})
	want := "| Course | Quiz | State | Window | Attempts | Best grade | Finished |\n|---|---|---|---|---|---|---|\n" +
		"| M1 | Quiz A | submitted | 2026-12-05 12:00 ~ 2026-12-07 12:00 · 30 min | 2 | 8/10 | 2026-12-06 11:00 |\n" +
		"| M1 | Quiz B | not attempted (window closed) | ? ~ 2026-12-05 12:00 | 0 | - | - |\n" +
		"| M1 | Quiz C | unverifiable | ? ~ ? | - | - | - |"
	if isErr || text != want {
		t.Fatalf("quizzes =\n%s", text)
	}
	text, _ = callText(t, cs, "moodle_quiz_status", map[string]any{"only_pending": true, "course_ids": []int{1}})
	if strings.Contains(text, "Quiz A") || !strings.Contains(text, "Quiz B") {
		t.Fatalf("only pending =\n%s", text)
	}
	text, _ = callText(t, cs, "moodle_quiz_status", map[string]any{"course_ids": []int{2}})
	if text != "No quizzes." {
		t.Fatalf("none = %q", text)
	}
}
