package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The read-only overview tools of Moodle-MCP 1.4.0
// (github.com/Faixiang/Moodle-MCP, server.py, MIT), which the gateway served
// as a connector. Names, descriptions and input schemas are unchanged; the
// results have the same shape, with the upstream's Chinese labels in English.
// moodle_setup_guide, moodle_config_status, moodle_course_files and
// moodle_download_week are not ported: the gateway hid them (setup is the
// dashboard sign-in, and the file tools return URLs that carry the token).

const noArgsSchema = `{"type":"object","properties":{},"additionalProperties":false}`

const courseIDsSchema = `{"type":"array","items":{"type":"integer"},"description":"Restrict to these course ids; omit for all courses"}`

var overviewTools = []struct {
	name, description, schema string
	handler                   func(context.Context, *site, overviewInput) (string, error)
}{
	{"moodle_site_info", "Validate the Moodle token and return site name, version, current user and the web-service functions the account may call (diagnostics).",
		noArgsSchema, siteInfoTool},
	{"moodle_list_courses", "List every course the account is enrolled in (id, shortname, fullname).",
		noArgsSchema, listCoursesTool},
	{"moodle_recent_updates", "Content added or updated in the last N days (assignments, resources, announcements), newest first.",
		`{"type":"object","properties":{"days":{"type":"integer","description":"How many days to look back (default 7)","default":7},"course_ids":` + courseIDsSchema + `}}`,
		recentUpdatesTool},
	{"moodle_pending_assignments", "Unsubmitted assignments split into due soon / overdue / no pressure, with deadline and days remaining. " +
		"The status unknown(...) means that Moodle did not say whether it is submitted; no_online_submission that there is nothing to submit in Moodle.",
		`{"type":"object","properties":{"ahead_days":{"type":"integer","description":"Due-soon window in days (default 14)","default":14},"course_ids":` + courseIDsSchema + `}}`,
		pendingAssignmentsTool},
	{"moodle_weekly_digest", "One-shot brief: recent additions + due soon + overdue + counts. Best starting point.",
		`{"type":"object","properties":{"days":{"type":"integer","description":"How many days of additions to look back (default 7)","default":7},"ahead_days":{"type":"integer","description":"Due-soon window in days (default 14)","default":14}}}`,
		weeklyDigestTool},
	{"moodle_quiz_status", "Per-quiz attempt state from mod_quiz_get_user_attempts: submitted / in_progress / not_attempted / attempt_abandoned, with best grade. Closes the quiz blind spot left by the assignment API.",
		`{"type":"object","properties":{"course_ids":` + courseIDsSchema + `,"only_pending":{"type":"boolean","description":"Return only quizzes without a finished attempt (default false)","default":false}}}`,
		quizStatusTool},
}

// overviewInput holds the arguments of every overview tool.
type overviewInput struct {
	Days        *int  `json:"days"`
	AheadDays   *int  `json:"ahead_days"`
	CourseIDs   []int `json:"course_ids"`
	OnlyPending bool  `json:"only_pending"`
}

func (in overviewInput) days() int      { return intOr(in.Days, 7) }
func (in overviewInput) aheadDays() int { return intOr(in.AheadDays, 14) }

func intOr(v *int, fallback int) int {
	if v == nil {
		return fallback
	}
	return *v
}

func registerOverviewTools(srv *mcp.Server) {
	for _, t := range overviewTools {
		var schema jsonschema.Schema
		if err := json.Unmarshal([]byte(t.schema), &schema); err != nil {
			panic("moodle: invalid schema of " + t.name + ": " + err.Error())
		}
		handler := t.handler
		mcp.AddTool(srv, &mcp.Tool{
			Name:        t.name,
			Description: t.description,
			InputSchema: &schema,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(true)},
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in overviewInput) (*mcp.CallToolResult, any, error) {
			s, err := linkedSite()
			if err != nil {
				return nil, nil, err
			}
			text, err := handler(ctx, s, in)
			if err != nil {
				return nil, nil, err
			}
			return textResult(text), nil, nil
		})
	}
}

// ts2s formats a Moodle timestamp in local time, as Moodle-MCP did.
func ts2s(epoch int64) string {
	if epoch == 0 {
		return "unset"
	}
	return time.Unix(epoch, 0).Format("2006-01-02 15:04")
}

// prettyJSON formats v as indented JSON without HTML escaping.
func prettyJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

func formatNumber(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// moodleConcurrency bounds parallel mod_assign_get_submission_status calls.
const moodleConcurrency = 6

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

func boolPtr(v bool) *bool { return &v }

// --- Site and courses ------------------------------------------------------

type siteInfo struct {
	SiteName  string `json:"sitename"`
	UserName  string `json:"username"`
	FullName  string `json:"fullname"`
	UserID    int    `json:"userid"`
	Release   string `json:"release"`
	Functions []struct {
		Name string `json:"name"`
	} `json:"functions"`
}

func (s *site) siteInfo(ctx context.Context) (siteInfo, error) {
	var info siteInfo
	err := s.call(ctx, "core_webservice_get_site_info", nil, &info)
	return info, err
}

type course struct {
	ID        int    `json:"id"`
	ShortName string `json:"shortname"`
	FullName  string `json:"fullname"`
}

type courseList struct {
	UserID   int
	UserName string
	Courses  []course
}

func (s *site) listCourses(ctx context.Context) (courseList, error) {
	info, err := s.siteInfo(ctx)
	if err != nil {
		return courseList{}, err
	}
	var courses []course
	if err := s.call(ctx, "core_enrol_get_users_courses", url.Values{"userid": {strconv.Itoa(info.UserID)}}, &courses); err != nil {
		return courseList{}, err
	}
	return courseList{UserID: info.UserID, UserName: info.UserName, Courses: courses}, nil
}

func (l courseList) ids() []int {
	ids := make([]int, 0, len(l.Courses))
	for _, c := range l.Courses {
		ids = append(ids, c.ID)
	}
	return ids
}

func siteInfoTool(ctx context.Context, s *site, _ overviewInput) (string, error) {
	info, err := s.siteInfo(ctx)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(info.Functions))
	for _, f := range info.Functions {
		names = append(names, f.Name)
	}
	sort.Strings(names)
	list := strings.Join(names, "\n")
	if list == "" {
		list = "(the site returned no function list; the service may not restrict its functions)"
	}
	release := info.Release
	if release == "" {
		release = "unknown"
	}
	return fmt.Sprintf("Site: %s\nAccount: %s (userid=%d)\nMoodle version: %s\nAvailable functions: %d\n\n%s",
		cleanText(info.SiteName, 200), cleanText(info.UserName, 200), info.UserID, cleanText(release, 100), len(info.Functions), list), nil
}

func listCoursesTool(ctx context.Context, s *site, _ overviewInput) (string, error) {
	data, err := s.listCourses(ctx)
	if err != nil {
		return "", err
	}
	lines := []string{fmt.Sprintf("%d course(s)", len(data.Courses)), ""}
	for _, c := range data.Courses {
		lines = append(lines, fmt.Sprintf("- [%s] %s (ID %d)", cleanText(c.ShortName, 200), cleanText(c.FullName, 500), c.ID))
	}
	return strings.Join(lines, "\n"), nil
}

// --- Recent updates --------------------------------------------------------

type updateRow struct {
	CourseID    int    `json:"course_id"`
	Component   any    `json:"component"`
	Name        any    `json:"name"`
	TimeUpdated *int64 `json:"timeupdated"`
	ItemURL     any    `json:"itemurl"`
	TimeText    string `json:"time_text"`
}

// recentUpdates lists the updates of the last days in courseIDs, newest
// first. A course whose updates cannot be read is skipped, as upstream.
func (s *site) recentUpdates(ctx context.Context, days int, courseIDs []int) []updateRow {
	since := now().Unix() - int64(days)*86400
	rows := []updateRow{}
	for _, cid := range courseIDs {
		var data struct {
			Instances []struct {
				Name    any `json:"name"`
				Updates []struct {
					Name        any    `json:"name"`
					TimeUpdated *int64 `json:"timeupdated"`
					URL         any    `json:"url"`
				} `json:"updates"`
			} `json:"instances"`
		}
		params := url.Values{"courseid": {strconv.Itoa(cid)}, "since": {strconv.FormatInt(since, 10)}}
		if err := s.call(ctx, "core_course_get_updates_since", params, &data); err != nil {
			continue
		}
		for _, inst := range data.Instances {
			for _, u := range inst.Updates {
				rows = append(rows, updateRow{CourseID: cid, Component: inst.Name, Name: u.Name, TimeUpdated: u.TimeUpdated, ItemURL: u.URL})
			}
		}
	}
	at := func(r updateRow) int64 {
		if r.TimeUpdated == nil {
			return 0
		}
		return *r.TimeUpdated
	}
	sort.SliceStable(rows, func(i, j int) bool { return at(rows[i]) > at(rows[j]) })
	for i := range rows {
		rows[i].TimeText = ts2s(at(rows[i]))
	}
	return rows
}

func recentUpdatesTool(ctx context.Context, s *site, in overviewInput) (string, error) {
	ids := in.CourseIDs
	if ids == nil {
		courses, err := s.listCourses(ctx)
		if err != nil {
			return "", err
		}
		ids = courses.ids()
	}
	rows := s.recentUpdates(ctx, in.days(), ids)
	if len(rows) == 0 {
		return fmt.Sprintf("Nothing new in the last %d days, or the site does not allow core_course_get_updates_since.", in.days()), nil
	}
	return prettyJSON(rows)
}

// --- Pending assignments ---------------------------------------------------

type pendingItem struct {
	CourseID   int
	CourseName string
	Name       string
	DueDate    int64
	DueText    string
	Status     string
	Submitted  bool
	// Unknown is set when Moodle did not say whether it is submitted.
	Unknown  bool
	Bucket   string
	DaysLeft *int
}

// statusNotOnline is the status and bucket of an assignment that takes no
// submission in Moodle, for example a grade for work in class.
const statusNotOnline = "no_online_submission"

func unknownStatus(reason string) string { return "unknown(" + reason + ")" }

// pendingReport sorts every assignment of courseIDs into done, overdue,
// due_soon (within aheadDays), open and no_online_submission.
func (s *site) pendingReport(ctx context.Context, courses courseList, aheadDays int, courseIDs []int) ([]pendingItem, error) {
	names := map[int]string{}
	for _, c := range courses.Courses {
		names[c.ID] = c.FullName
	}
	items := []pendingItem{}
	if len(courseIDs) == 0 {
		return items, nil
	}
	params := url.Values{}
	for i, id := range courseIDs {
		params.Set(fmt.Sprintf("courseids[%d]", i), strconv.Itoa(id))
	}
	var raw struct {
		Courses []struct {
			ID          int    `json:"id"`
			FullName    string `json:"fullname"`
			ShortName   string `json:"shortname"`
			Assignments []struct {
				ID      int    `json:"id"`
				Name    string `json:"name"`
				DueDate int64  `json:"duedate"`
			} `json:"assignments"`
		} `json:"courses"`
	}
	if err := s.call(ctx, "mod_assign_get_assignments", params, &raw); err != nil {
		return nil, err
	}
	var ids []int
	for _, c := range raw.Courses {
		courseName := names[c.ID]
		if courseName == "" {
			courseName = c.FullName
		}
		if courseName == "" {
			courseName = c.ShortName
		}
		for _, a := range c.Assignments {
			items = append(items, pendingItem{CourseID: c.ID, CourseName: cleanText(courseName, 500), Name: cleanText(a.Name, 500), DueDate: a.DueDate, DueText: ts2s(a.DueDate)})
			ids = append(ids, a.ID)
		}
	}
	states := s.submissionStates(ctx, ids)
	nowSec := now().Unix()
	horizon := nowSec + int64(aheadDays)*86400
	for i := range items {
		it := &items[i]
		it.Status = states[i]
		it.Submitted = it.Status == "submitted"
		it.Unknown = strings.HasPrefix(it.Status, "unknown(")
		due := it.DueDate
		switch {
		case it.Submitted:
			it.Bucket = "done"
		case it.Status == statusNotOnline:
			it.Bucket = statusNotOnline
			if due != 0 {
				it.DaysLeft = daysUntil(due, nowSec)
			}
		case due != 0 && due < nowSec:
			it.Bucket = "overdue"
			it.DaysLeft = daysUntil(due, nowSec)
		case due != 0 && due <= horizon:
			it.Bucket = "due_soon"
			it.DaysLeft = daysUntil(due, nowSec)
		default:
			it.Bucket = "open"
		}
	}
	return items, nil
}

// daysUntil is the floored number of days from now to due.
func daysUntil(due, now int64) *int {
	d := int(math.Floor(float64(due-now) / 86400))
	return &d
}

// submissionStatus is the answer of mod_assign_get_submission_status.
type submissionStatus struct {
	// LastAttempt is missing when the user may not see their own submission,
	// for example with a teacher's role in the course.
	LastAttempt *struct {
		SubmissionsEnabled *bool `json:"submissionsenabled"`
		Submission         *struct {
			Status string `json:"status"`
		} `json:"submission"`
		TeamSubmission *struct {
			Status string `json:"status"`
		} `json:"teamsubmission"`
	} `json:"lastattempt"`
}

// state names the status: Moodle's own (new when there is no attempt), that
// the assignment takes no submission, or that Moodle did not say.
func (s submissionStatus) state() string {
	la := s.LastAttempt
	if la == nil {
		return unknownStatus("no_attempt_data")
	}
	status := "new"
	if la.Submission != nil {
		status = la.Submission.Status
	}
	// A team hands in once for everybody.
	if (status == "" || status == "new") && la.TeamSubmission != nil && la.TeamSubmission.Status != "" {
		status = la.TeamSubmission.Status
	}
	if status != "submitted" && la.SubmissionsEnabled != nil && !*la.SubmissionsEnabled {
		return statusNotOnline
	}
	switch status {
	case "new", "draft", "submitted", "reopened":
		return status
	case "":
		return unknownStatus("unexpected_status")
	}
	return unknownStatus("unexpected_status: " + cleanText(status, 50))
}

// submissionStates reads the submission status of each assignment: submitted,
// draft, new, reopened, no_online_submission, or unknown(<reason>) when Moodle
// refuses or says nothing usable.
func (s *site) submissionStates(ctx context.Context, assignIDs []int) []string {
	states := make([]string, len(assignIDs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, moodleConcurrency)
	for i, id := range assignIDs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var st submissionStatus
			if err := s.call(ctx, "mod_assign_get_submission_status", url.Values{"assignid": {strconv.Itoa(id)}}, &st); err != nil {
				code := "error"
				var mErr *moodleError
				if errors.As(err, &mErr) && mErr.Code != "" {
					code = mErr.Code
				}
				states[i] = unknownStatus(code)
				return
			}
			states[i] = st.state()
		}()
	}
	wg.Wait()
	return states
}

func pendingAssignmentsTool(ctx context.Context, s *site, in overviewInput) (string, error) {
	courses, err := s.listCourses(ctx)
	if err != nil {
		return "", err
	}
	ids := in.CourseIDs
	if ids == nil {
		ids = courses.ids()
	}
	items, err := s.pendingReport(ctx, courses, in.aheadDays(), ids)
	if err != nil {
		return "", err
	}
	type slim struct {
		Course   string `json:"course"`
		Name     string `json:"name"`
		Due      string `json:"due"`
		Bucket   string `json:"bucket"`
		DaysLeft *int   `json:"days_left"`
		Status   string `json:"status"`
	}
	out := []slim{}
	for _, it := range items {
		if !it.Submitted {
			out = append(out, slim{Course: it.CourseName, Name: it.Name, Due: it.DueText, Bucket: it.Bucket, DaysLeft: it.DaysLeft, Status: it.Status})
		}
	}
	if len(out) == 0 {
		return "No unsubmitted assignments.", nil
	}
	return prettyJSON(out)
}

// --- Weekly digest ---------------------------------------------------------

func weeklyDigestTool(ctx context.Context, s *site, in overviewInput) (string, error) {
	days, aheadDays := in.days(), in.aheadDays()
	info, err := s.siteInfo(ctx)
	if err != nil {
		return "", err
	}
	courses, err := s.listCourses(ctx)
	if err != nil {
		return "", err
	}
	ids := courses.ids()
	var lines []string
	add := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }

	add("# Moodle digest")
	add("")
	add("- Site: %s", cleanText(info.SiteName, 200))
	add("- Account: %s", cleanText(info.UserName, 200))
	add("- Generated: %s", now().Format("2006-01-02 15:04"))
	add("- Courses: %d", len(ids))
	add("")

	add("## 1. New in the last %d days", days)
	add("")
	updates := s.recentUpdates(ctx, days, ids)
	if len(updates) > 0 {
		names := map[int]string{}
		for _, c := range courses.Courses {
			names[c.ID] = c.FullName
		}
		add("| Course | Item | Updated |")
		add("|---|---|---|")
		for _, u := range updates[:min(len(updates), 60)] {
			courseName := cleanText(names[u.CourseID], 500)
			if courseName == "" {
				courseName = strconv.Itoa(u.CourseID)
			}
			name := "-"
			if u.Name != nil {
				name = cleanText(fmt.Sprint(u.Name), 500)
			}
			add("| %s | %s | %s |", courseName, name, u.TimeText)
		}
	} else {
		add("> Nothing new (or the site does not allow core_course_get_updates_since).")
	}
	add("")

	items, err := s.pendingReport(ctx, courses, aheadDays, ids)
	if err != nil {
		return "", err
	}
	var soon, overdue, open, done []pendingItem
	var notOnline []string
	unknown := map[string]int{}
	for _, it := range items {
		if it.Unknown {
			unknown[it.Bucket]++
			it.Name += " (" + it.Status + ")"
		}
		switch it.Bucket {
		case "due_soon":
			soon = append(soon, it)
		case "overdue":
			overdue = append(overdue, it)
		case "open":
			open = append(open, it)
		case "done":
			done = append(done, it)
		case statusNotOnline:
			notOnline = append(notOnline, it.Name)
		}
	}

	add("## 2. Due in the next %d days and not submitted", aheadDays)
	add("")
	if len(soon) > 0 {
		slices.SortStableFunc(soon, func(a, b pendingItem) int { return compareInt64(a.DueDate, b.DueDate) })
		add("| Course | Assignment | Due | Left |")
		add("|---|---|---|---|")
		for _, it := range soon {
			add("| %s | %s | %s | %d days |", it.CourseName, it.Name, it.DueText, *it.DaysLeft)
		}
	} else {
		add("> Nothing due soon.")
	}
	add("")

	add("## 3. Overdue and still not submitted")
	add("")
	if len(overdue) > 0 {
		slices.SortStableFunc(overdue, func(a, b pendingItem) int { return compareInt64(b.DueDate, a.DueDate) })
		add("| Course | Assignment | Due | Overdue |")
		add("|---|---|---|---|")
		for _, it := range overdue {
			add("| %s | %s | %s | %d days |", it.CourseName, it.Name, it.DueText, abs(*it.DaysLeft))
		}
	} else {
		add("> None.")
	}
	add("")

	add("## 4. Not submitted, no deadline pressure")
	add("")
	if len(open) > 0 {
		key := func(it pendingItem) int64 {
			if it.DueDate == 0 {
				return math.MaxInt64
			}
			return it.DueDate
		}
		slices.SortStableFunc(open, func(a, b pendingItem) int { return compareInt64(key(a), key(b)) })
		for _, it := range open {
			add("- %s | %s | due: %s", it.CourseName, it.Name, it.DueText)
		}
	} else {
		add("> None.")
	}
	add("")

	add("## 5. Counts")
	add("")
	add("- Submitted/graded: %d", len(done))
	missing := []int{len(soon) - unknown["due_soon"], len(overdue) - unknown["overdue"], len(open) - unknown["open"]}
	add("- Not submitted: %d (due soon %d, overdue %d, other %d)", missing[0]+missing[1]+missing[2], missing[0], missing[1], missing[2])
	if n := unknown["due_soon"] + unknown["overdue"] + unknown["open"]; n > 0 {
		add("- Unknown whether submitted: %d (marked \"unknown\" above; Moodle did not say)", n)
	}
	if len(notOnline) > 0 {
		add("- Without an online submission: %d (%s)", len(notOnline), strings.Join(notOnline, ", "))
	}
	add("")
	add("> Limits: Turnitin (turnitintooltwo) is outside the standard web service API, so check it separately; quiz state: see moodle_quiz_status.")
	return strings.Join(lines, "\n"), nil
}

func compareInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// --- Quizzes ---------------------------------------------------------------

type quizRow struct {
	Course       string
	Name         string
	MaxGrade     float64
	OpensAt      string
	ClosesAt     string
	TimeLimitMin int
	State        string
	Attempts     *int
	BestGrade    *float64
	FinishedAt   string
	Expired      bool
}

// quizReport reads the attempt state of every quiz in courseIDs. A course
// whose quizzes cannot be read is skipped; a quiz whose attempts cannot be
// read is "unverifiable".
func (s *site) quizReport(ctx context.Context, courses courseList, courseIDs []int) []quizRow {
	names := map[int]string{}
	for _, c := range courses.Courses {
		names[c.ID] = c.ShortName
		if names[c.ID] == "" {
			names[c.ID] = c.FullName
		}
	}
	nowSec := now().Unix()
	rows := []quizRow{}
	for _, cid := range courseIDs {
		var data struct {
			Quizzes []struct {
				ID        int     `json:"id"`
				Name      string  `json:"name"`
				Grade     float64 `json:"grade"`
				TimeOpen  int64   `json:"timeopen"`
				TimeClose int64   `json:"timeclose"`
				TimeLimit int64   `json:"timelimit"`
			} `json:"quizzes"`
		}
		if err := s.call(ctx, "mod_quiz_get_quizzes_by_courses", url.Values{"courseids[0]": {strconv.Itoa(cid)}}, &data); err != nil {
			continue
		}
		courseName := cleanText(names[cid], 500)
		if courseName == "" {
			courseName = strconv.Itoa(cid)
		}
		for _, q := range data.Quizzes {
			row := quizRow{Course: courseName, Name: cleanText(q.Name, 500), MaxGrade: q.Grade, TimeLimitMin: int(q.TimeLimit / 60)}
			if q.TimeOpen != 0 {
				row.OpensAt = ts2s(q.TimeOpen)
			}
			if q.TimeClose != 0 {
				row.ClosesAt = ts2s(q.TimeClose)
			}
			var att struct {
				Attempts []struct {
					State      string   `json:"state"`
					SumGrades  *float64 `json:"sumgrades"`
					TimeFinish int64    `json:"timefinish"`
				} `json:"attempts"`
			}
			params := url.Values{"quizid": {strconv.Itoa(q.ID)}, "userid": {strconv.Itoa(courses.UserID)}, "status": {"all"}}
			if err := s.call(ctx, "mod_quiz_get_user_attempts", params, &att); err != nil {
				row.State = "unverifiable"
				rows = append(rows, row)
				continue
			}
			finished, running := 0, 0
			var best float64
			var finishedAt int64
			for _, a := range att.Attempts {
				switch a.State {
				case "finished":
					grade := 0.0
					if a.SumGrades != nil {
						grade = *a.SumGrades
					}
					if finished == 0 || grade > best {
						best = grade
					}
					finished++
					finishedAt = max(finishedAt, a.TimeFinish)
				case "inprogress", "overdue":
					running++
				}
			}
			switch {
			case finished > 0:
				row.State = "submitted"
				row.BestGrade = &best
				row.FinishedAt = ts2s(finishedAt)
			case running > 0:
				row.State = "in_progress"
			case len(att.Attempts) > 0:
				row.State = "attempt_abandoned"
			default:
				row.State = "not_attempted"
			}
			total := len(att.Attempts)
			row.Attempts = &total
			row.Expired = q.TimeClose != 0 && q.TimeClose < nowSec && row.State != "submitted"
			rows = append(rows, row)
		}
	}
	return rows
}

var quizStateLabels = map[string]string{
	"submitted":         "submitted",
	"in_progress":       "in progress",
	"not_attempted":     "not attempted",
	"attempt_abandoned": "attempt abandoned",
	"unverifiable":      "unverifiable",
}

func quizStatusTool(ctx context.Context, s *site, in overviewInput) (string, error) {
	courses, err := s.listCourses(ctx)
	if err != nil {
		return "", err
	}
	ids := in.CourseIDs
	if ids == nil {
		ids = courses.ids()
	}
	rows := s.quizReport(ctx, courses, ids)
	if in.OnlyPending {
		rows = slices.DeleteFunc(rows, func(r quizRow) bool { return r.State == "submitted" })
	}
	if len(rows) == 0 {
		return "No quizzes.", nil
	}
	lines := []string{"| Course | Quiz | State | Window | Attempts | Best grade | Finished |", "|---|---|---|---|---|---|---|"}
	orDash := func(v, fallback string) string {
		if v == "" {
			return fallback
		}
		return v
	}
	for _, r := range rows {
		state := quizStateLabels[r.State]
		if r.Expired {
			state += " (window closed)"
		}
		window := orDash(r.OpensAt, "?") + " ~ " + orDash(r.ClosesAt, "?")
		if r.TimeLimitMin > 0 {
			window += fmt.Sprintf(" · %d min", r.TimeLimitMin)
		}
		attempts, score := "-", "-"
		if r.Attempts != nil {
			attempts = strconv.Itoa(*r.Attempts)
		}
		if r.BestGrade != nil {
			score = formatNumber(*r.BestGrade) + "/" + formatNumber(r.MaxGrade)
		}
		lines = append(lines, fmt.Sprintf("| %s | %s | %s | %s | %s | %s | %s |", r.Course, r.Name, state, window, attempts, score, orDash(r.FinishedAt, "-")))
	}
	return strings.Join(lines, "\n"), nil
}
