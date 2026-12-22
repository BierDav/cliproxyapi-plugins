package gws

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Calendar tools (workspace-mcp gcalendar/calendar_tools.py and
// calendar_helpers.py).

var weekdays = []string{"Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"}

var rfc3339DateTime = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T(?:[01]\d|2[0-3]):[0-5]\d:[0-5]\d(?:\.\d+)?(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)$`)
var allDayDate = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// boundary is one resolved start/end of an event (EventBoundary).
type boundary struct {
	raw       string
	localDate time.Time // midnight UTC of the local calendar date
	moment    *time.Time
	timezone  string
	resolved  bool
	allDay    bool
	exclEnd   bool
}

func isoWeekday(d time.Time) int {
	wd := int(d.Weekday())
	if wd == 0 {
		return 7
	}
	return wd
}

func (b *boundary) isoformat() string {
	if b.moment == nil || !b.resolved {
		return b.raw
	}
	return pyISO(*b.moment)
}

func (b *boundary) render() string {
	var evidence []string
	if b.timezone != "" {
		evidence = append(evidence, b.timezone)
	}
	wd := isoWeekday(b.localDate)
	evidence = append(evidence, "weekday: "+weekdays[wd-1], "ISO weekday: "+strconv.Itoa(wd))
	if b.exclEnd {
		evidence = append(evidence, "exclusive all-day end")
	}
	return b.isoformat() + " [" + strings.Join(evidence, "; ") + "]"
}

func loadZone(name string) (*time.Location, bool) {
	if name == "" || name == "Local" {
		return nil, false
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, false
	}
	return loc, true
}

func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// parseEventBoundary resolves item[field] (parse_event_boundary).
func parseEventBoundary(item jobj, field string) *boundary {
	b := item.obj(field)
	if b == nil {
		return nil
	}
	if b.has("dateTime") {
		value, ok := b.str("dateTime")
		if !ok || !rfc3339DateTime.MatchString(value) {
			return nil
		}
		moment, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return nil
		}
		tz, _ := b.str("timeZone")
		loc, resolved := loadZone(tz)
		if resolved {
			moment = moment.In(loc)
		}
		return &boundary{raw: value, localDate: dateOnly(moment), moment: &moment, timezone: tz, resolved: resolved}
	}
	value, ok := b.str("date")
	if !ok || !allDayDate.MatchString(value) {
		return nil
	}
	d, err := time.Parse("2006-01-02", value)
	if err != nil {
		return nil
	}
	return &boundary{raw: value, localDate: d, allDay: true, exclEnd: field == "end"}
}

// formatEventTime renders one boundary (_format_event_time).
func formatEventTime(item jobj, field string) string {
	boundaryField := field
	if item.obj(field) == nil && field == "start" && item.s("status", "") == "cancelled" {
		boundaryField = "originalStartTime"
	}
	if parsed := parseEventBoundary(item, boundaryField); parsed != nil {
		return parsed.render()
	}
	if b := item.obj(boundaryField); b != nil {
		if v, ok := b.str("dateTime"); ok {
			return v
		}
		if !b.has("dateTime") {
			if v, ok := b.str("date"); ok {
				return v
			}
		}
	}
	return "Unavailable"
}

func meetingLink(item jobj) string {
	if cd := item.obj("conferenceData"); cd != nil {
		for _, ep := range cd.objs("entryPoints") {
			if ep.s("entryPointType", "") == "video" {
				if uri := ep.s("uri", ""); uri != "" {
					return uri
				}
			}
		}
	}
	return item.s("hangoutLink", "")
}

func formatAttendeeDetails(attendees []jobj, indent string) string {
	if len(attendees) == 0 {
		return "None"
	}
	var lines []string
	for _, a := range attendees {
		parts := []string{a.s("email", "unknown") + ": " + a.s("responseStatus", "unknown")}
		if a.boolean("organizer") {
			parts = append(parts, "(organizer)")
		}
		if a.boolean("optional") {
			parts = append(parts, "(optional)")
		}
		if note := strings.Join(strings.Fields(a.s("comment", "")), " "); note != "" {
			raw, _ := json.Marshal(note)
			parts = append(parts, "(note: "+pyDumps(raw, false)+")")
		}
		lines = append(lines, strings.Join(parts, " "))
	}
	return strings.Join(lines, "\n"+indent)
}

func formatAttachmentDetails(attachments []jobj, indent string) string {
	if len(attachments) == 0 {
		return "None"
	}
	var out []string
	for _, a := range attachments {
		out = append(out, a.s("title", "Untitled")+"\n"+
			indent+"File URL: "+a.s("fileUrl", "No URL")+"\n"+
			indent+"File ID: "+a.s("fileId", "No ID")+"\n"+
			indent+"MIME Type: "+a.s("mimeType", "Unknown"))
	}
	return strings.Join(out, "\n"+indent)
}

func formatPerson(p jobj) string {
	if p == nil {
		return ""
	}
	name := strings.TrimSpace(p.s("displayName", ""))
	email := strings.TrimSpace(p.s("email", ""))
	switch {
	case name != "" && email != "":
		return name + " <" + email + ">"
	case name != "":
		return name
	case email != "":
		return "<" + email + ">"
	}
	return ""
}

// fieldOr renders item[key] as a Python f-string would, or def.
func fieldOr(item jobj, key, def string) string {
	if raw, ok := item[key]; ok {
		return pyValue(raw)
	}
	return def
}

func formatEventDetailLines(item jobj, prefix, indent string, includeAttachments bool) string {
	lines := []string{
		prefix + "Description: " + fieldOr(item, "description", "No Description"),
		prefix + "Location: " + fieldOr(item, "location", "No Location"),
		prefix + "Color ID: " + fieldOr(item, "colorId", "None"),
	}
	if id := item.s("recurringEventId", ""); id != "" {
		lines = append(lines, prefix+"Recurring Event ID: "+id)
	}
	if ost, ok := item["originalStartTime"]; ok && string(ost) != "null" && (item.s("status", "") != "confirmed" || item.obj("start") == nil) {
		lines = append(lines, prefix+"Original Start Time: "+pyDumps(ost, true))
	}
	if rec, ok := item["recurrence"]; ok && len(item.strs("recurrence")) > 0 {
		lines = append(lines, prefix+"Recurrence: "+pyDumps(rec, true))
	}
	if et := item.s("eventType", ""); et != "" && et != "default" {
		lines = append(lines, prefix+"Event Type: "+et)
	}
	if st := item.s("status", ""); st != "" && st != "confirmed" {
		lines = append(lines, prefix+"Status: "+st)
	}
	if rem := item.obj("reminders"); rem != nil && rem.has("useDefault") && !rem.boolean("useDefault") {
		overrides := json.RawMessage("[]")
		if raw, ok := rem["overrides"]; ok {
			overrides = raw
		}
		lines = append(lines, prefix+"Reminders: "+pyDumps(overrides, true))
	}
	if v := item.s("visibility", ""); v != "" && v != "default" {
		lines = append(lines, prefix+"Visibility: "+v)
	}
	if v := item.s("transparency", ""); v != "" && v != "opaque" {
		lines = append(lines, prefix+"Transparency: "+v)
	}
	if c := formatPerson(item.obj("creator")); c != "" {
		lines = append(lines, prefix+"Creator: "+c)
	}
	if o := formatPerson(item.obj("organizer")); o != "" {
		lines = append(lines, prefix+"Organizer: "+o)
	}
	if link := meetingLink(item); link != "" {
		lines = append(lines, prefix+"Meeting Link: "+link)
	}
	attendees := item.objs("attendees")
	emails := "None"
	if len(attendees) > 0 {
		var list []string
		for _, a := range attendees {
			list = append(list, a.s("email", ""))
		}
		emails = strings.Join(list, ", ")
	}
	lines = append(lines, prefix+"Attendees: "+emails, prefix+"Attendee Details: "+formatAttendeeDetails(attendees, indent))
	if includeAttachments {
		lines = append(lines, prefix+"Attachments: "+formatAttachmentDetails(item.objs("attachments"), indent))
	}
	return strings.Join(lines, "\n") + "\n"
}

// correctTimeFormat normalizes a time for list queries
// (_correct_time_format_for_api); "" means none.
func correctTimeFormat(value *string, timezone string) string {
	if value == nil {
		return ""
	}
	s := strings.TrimSpace(strings.Trim(strings.Trim(strings.TrimSpace(*value), `"`), "'"))
	if s == "" || strings.EqualFold(s, "null") || strings.EqualFold(s, "none") {
		return ""
	}
	toUTC := func(layout string) (string, bool) {
		loc := time.UTC
		if timezone != "" {
			if l, ok := loadZone(timezone); ok {
				loc = l
			}
		}
		t, err := time.ParseInLocation(layout, s, loc)
		if err != nil {
			return "", false
		}
		return strings.Replace(pyISO(t.UTC()), "+00:00", "Z", 1), true
	}
	if len(s) == 10 && strings.Count(s, "-") == 2 {
		if out, ok := toUTC("2006-01-02"); ok {
			return out
		}
		return s
	}
	if len(s) == 19 && s[10] == 'T' && strings.Count(s, ":") == 2 && !strings.HasSuffix(s, "Z") &&
		!strings.Contains(s[10:], "+") && !strings.Contains(s[10:], "-") {
		if out, ok := toUTC("2006-01-02T15:04:05"); ok {
			return out
		}
	}
	return s
}

var isoLayoutsTZ = []string{"2006-01-02T15:04:05.999999999-07:00", "2006-01-02T15:04-07:00", "2006-01-02T15-07:00"}
var isoLayoutsNaive = []string{"2006-01-02T15:04:05.999999999", "2006-01-02T15:04", "2006-01-02T15"}

// parseISO parses like datetime.fromisoformat after mapping Z to +00:00.
func parseISO(value string) (t time.Time, hasTZ bool, ok bool) {
	v := value
	if strings.HasSuffix(v, "Z") || strings.HasSuffix(v, "z") {
		v = v[:len(v)-1] + "+00:00"
	}
	for _, layout := range isoLayoutsTZ {
		if t, err := time.Parse(layout, v); err == nil {
			return t, true, true
		}
	}
	for _, layout := range isoLayoutsNaive {
		if t, err := time.Parse(layout, v); err == nil {
			return t, false, true
		}
	}
	return time.Time{}, false, false
}

// buildTimeBoundary builds an event start/end (_build_time_boundary). A nil
// timezone means none was given.
func buildTimeBoundary(value string, timezone *string) (map[string]any, error) {
	if !strings.Contains(value, "T") {
		if _, err := time.Parse("2006-01-02", value); err != nil || !allDayDate.MatchString(value) {
			return nil, userErrorf("Invalid all-day date %s. Use YYYY-MM-DD, for example '2026-11-10'.", pyQuote(value))
		}
		return map[string]any{"date": value}, nil
	}
	parsed, hasTZ, ok := parseISO(value)
	if !ok {
		return nil, userErrorf("Invalid RFC3339 timestamp %s. Use a value such as '2026-09-17T11:35:00' or '2026-09-17T11:35:00-07:00'.", pyQuote(value))
	}
	if timezone == nil {
		return map[string]any{"dateTime": value}, nil
	}
	loc, okZone := loadZone(*timezone)
	if !okZone {
		return nil, userErrorf("Unrecognized IANA timezone %s. Use a zone name such as 'America/New_York' or 'Europe/Amsterdam'.", pyQuote(*timezone))
	}
	if hasTZ {
		value = pyISO(parsed.In(loc))
	}
	return map[string]any{"dateTime": value, "timeZone": *timezone}, nil
}

// pyOptional renders an optional string as a Python f-string would.
func pyOptional(s *string) string {
	if s == nil {
		return "None"
	}
	return *s
}

// pyStrList is Python's repr() of a list of strings.
func pyStrList(list []string) string {
	if list == nil {
		list = []string{}
	}
	raw, _ := json.Marshal(list)
	return pyRepr(raw)
}

// pyQuote is Python's repr() of a string.
func pyQuote(s string) string {
	raw, _ := json.Marshal(s)
	return pyRepr(raw)
}

func savedEventTimes(event jobj) string {
	start, end := parseEventBoundary(event, "start"), parseEventBoundary(event, "end")
	lines := []string{"Saved start: " + formatEventTime(event, "start"), "Saved end: " + formatEventTime(event, "end")}
	if start != nil && end != nil {
		switch {
		case start.moment != nil && end.moment != nil:
			seconds := int64(end.moment.Sub(*start.moment).Round(time.Second) / time.Second)
			lines = append(lines, fmt.Sprintf("Elapsed duration: %s minutes (%d seconds)", pyFloatG(float64(seconds)/60), seconds))
		case start.allDay && end.allDay:
			days := int(end.localDate.Sub(start.localDate).Hours() / 24)
			unit := "days"
			if days == 1 {
				unit = "day"
			}
			lines = append(lines, fmt.Sprintf("All-day span: %d %s (end date exclusive)", days, unit))
		}
	}
	return "\n" + strings.Join(lines, "\n")
}

// --- list_calendars / get_events -------------------------------------------

func listCalendars(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	var in struct {
		MaxResults *int   `json:"max_results"`
		PageToken  string `json:"page_token"`
	}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	q := url.Values{}
	if in.MaxResults != nil {
		q.Set("maxResults", strconv.Itoa(*in.MaxResults))
	}
	if in.PageToken != "" {
		q.Set("pageToken", in.PageToken)
	}
	var resp struct {
		Items         []jobj `json:"items"`
		NextPageToken string `json:"nextPageToken"`
	}
	if err := t.c.get(ctx, t.c.calendar("users/me/calendarList", q), &resp); err != nil {
		return output{}, err
	}
	if len(resp.Items) == 0 {
		if resp.NextPageToken != "" {
			return textOut(fmt.Sprintf("No calendars on this page for %s, and more pages remain.\nNext page token: %s", t.email, resp.NextPageToken))
		}
		return textOut(fmt.Sprintf("No calendars found for %s.", t.email))
	}
	var lines []string
	for _, cal := range resp.Items {
		line := `- "` + cal.s("summary", "No Summary") + `"`
		if cal.boolean("primary") {
			line += " (Primary)"
		}
		line += " (ID: " + cal.s("id", "") + ")"
		if tz := cal.s("timeZone", ""); tz != "" {
			line += " (Time zone: " + tz + ")"
		}
		lines = append(lines, line)
	}
	text := fmt.Sprintf("Successfully listed %d calendars for %s:\n", len(resp.Items), t.email) + strings.Join(lines, "\n")
	if resp.NextPageToken != "" {
		text += "\n\nNext page token: " + resp.NextPageToken
	}
	return textOut(text)
}

func getEvents(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		CalendarID         string  `json:"calendar_id"`
		EventID            string  `json:"event_id"`
		TimeMin            *string `json:"time_min"`
		TimeMax            *string `json:"time_max"`
		MaxResults         int     `json:"max_results"`
		Query              string  `json:"query"`
		Detailed           bool    `json:"detailed"`
		IncludeAttachments bool    `json:"include_attachments"`
		SingleEvents       bool    `json:"single_events"`
		PageToken          string  `json:"page_token"`
	}{CalendarID: "primary", MaxResults: 25, SingleEvents: true}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	var items []jobj
	nextPageToken, paginationInfo := "", ""
	if in.EventID != "" {
		var ev jobj
		if err := t.c.get(ctx, t.c.calendar("calendars/"+seg(in.CalendarID)+"/events/"+seg(in.EventID), nil), &ev); err != nil {
			return output{}, err
		}
		items = []jobj{ev}
	} else {
		formattedMin := correctTimeFormat(in.TimeMin, "")
		if in.PageToken != "" && formattedMin == "" && in.SingleEvents {
			return output{}, userErrorf("[get_events] page_token requires time_min. Pass the Pagination time_min from the previous response to preserve the original range.")
		}
		effectiveMin := formattedMin
		if effectiveMin == "" && in.SingleEvents {
			effectiveMin = nowUTCISO()
		}
		q := url.Values{"maxResults": {strconv.Itoa(in.MaxResults)}, "singleEvents": {strconv.FormatBool(in.SingleEvents)}}
		if m := correctTimeFormat(in.TimeMax, ""); m != "" {
			q.Set("timeMax", m)
		}
		if effectiveMin != "" {
			q.Set("timeMin", effectiveMin)
		}
		if in.SingleEvents {
			q.Set("orderBy", "startTime")
		}
		if in.Query != "" {
			q.Set("q", in.Query)
		}
		if in.PageToken != "" {
			q.Set("pageToken", in.PageToken)
		}
		var resp struct {
			Items         []jobj `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := t.c.get(ctx, t.c.calendar("calendars/"+seg(in.CalendarID)+"/events", q), &resp); err != nil {
			return output{}, err
		}
		items, nextPageToken = resp.Items, resp.NextPageToken
		if nextPageToken != "" {
			paginationInfo = "Next page token: " + nextPageToken
			if effectiveMin != "" {
				paginationInfo += "\nPagination time_min: " + effectiveMin
			}
		}
	}
	if len(items) == 0 {
		switch {
		case in.EventID != "":
			return textOut(fmt.Sprintf("Event with ID '%s' not found in calendar '%s' for %s.", in.EventID, in.CalendarID, t.email))
		case nextPageToken != "":
			return textOut(fmt.Sprintf("No events on this page in calendar '%s' for %s for the specified time range, and more pages remain.\n%s", in.CalendarID, t.email, paginationInfo))
		default:
			return textOut(fmt.Sprintf("No events found in calendar '%s' for %s for the specified time range.", in.CalendarID, t.email))
		}
	}
	if in.EventID != "" && in.Detailed {
		item := items[0]
		text := "Event Details:\n- Title: " + item.s("summary", "No Title") + "\n- Starts: " + formatEventTime(item, "start") +
			"\n- Ends: " + formatEventTime(item, "end") + "\n" +
			formatEventDetailLines(item, "- ", "  ", in.IncludeAttachments) +
			"- Event ID: " + in.EventID + "\n- Link: " + item.s("htmlLink", "No Link")
		return textOut(text)
	}
	var list []string
	for _, item := range items {
		summary, start, end := item.s("summary", "No Title"), formatEventTime(item, "start"), formatEventTime(item, "end")
		link, id := item.s("htmlLink", "No Link"), item.s("id", "No ID")
		if in.Detailed {
			list = append(list, `- "`+summary+`" (Starts: `+start+", Ends: "+end+")\n"+
				formatEventDetailLines(item, "  ", "    ", in.IncludeAttachments)+"  ID: "+id+" | Link: "+link)
			continue
		}
		line := `- "` + summary + `" (Starts: ` + start + ", Ends: " + end + ")"
		if item.s("status", "") == "cancelled" {
			line += " Status: cancelled"
		}
		if m := meetingLink(item); m != "" {
			line += " Meeting: " + m
		}
		list = append(list, line+" ID: "+id+" | Link: "+link)
	}
	if in.EventID != "" {
		return textOut(fmt.Sprintf("Successfully retrieved event from calendar '%s' for %s:\n", in.CalendarID, t.email) + strings.Join(list, "\n"))
	}
	text := fmt.Sprintf("Successfully retrieved %d events from calendar '%s' for %s:\n", len(items), in.CalendarID, t.email) + strings.Join(list, "\n")
	if nextPageToken != "" {
		text += "\n\n" + paginationInfo
	}
	return textOut(text)
}

// --- manage_event ----------------------------------------------------------

type eventInput struct {
	Action                  string          `json:"action"`
	Summary                 *string         `json:"summary"`
	StartTime               *string         `json:"start_time"`
	EndTime                 *string         `json:"end_time"`
	EventID                 string          `json:"event_id"`
	CalendarID              string          `json:"calendar_id"`
	Description             *string         `json:"description"`
	Location                *string         `json:"location"`
	Attendees               json.RawMessage `json:"attendees"`
	Timezone                *string         `json:"timezone"`
	StartTimezone           *string         `json:"start_timezone"`
	EndTimezone             *string         `json:"end_timezone"`
	Attachments             *[]string       `json:"attachments"`
	AddGoogleMeet           *bool           `json:"add_google_meet"`
	ConferenceData          json.RawMessage `json:"conference_data"`
	ConferenceProvider      string          `json:"conference_provider"`
	ConferenceURI           string          `json:"conference_uri"`
	ConferencePasscode      string          `json:"conference_passcode"`
	ConferenceID            string          `json:"conference_id"`
	Reminders               json.RawMessage `json:"reminders"`
	UseDefaultReminders     *bool           `json:"use_default_reminders"`
	Transparency            *string         `json:"transparency"`
	Visibility              *string         `json:"visibility"`
	ColorID                 *string         `json:"color_id"`
	Recurrence              *[]string       `json:"recurrence"`
	GuestsCanModify         *bool           `json:"guests_can_modify"`
	GuestsCanInviteOthers   *bool           `json:"guests_can_invite_others"`
	GuestsCanSeeOtherGuests *bool           `json:"guests_can_see_other_guests"`
	SendUpdates             *string         `json:"send_updates"`
	Response                string          `json:"response"`
	RSVPComment             *string         `json:"rsvp_comment"`
	DestinationCalendarID   string          `json:"destination_calendar_id"`
	ThisAndFollowing        bool            `json:"this_and_following"`
}

func present(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null"
}

var eventColors = []struct{ name, id string }{
	{"lavender", "1"}, {"sage", "2"}, {"grape", "3"}, {"flamingo", "4"}, {"banana", "5"}, {"tangerine", "6"},
	{"peacock", "7"}, {"graphite", "8"}, {"blueberry", "9"}, {"basil", "10"}, {"tomato", "11"},
}

func resolveColorID(color *string) (*string, error) {
	if color == nil {
		return nil, nil
	}
	normalized := strings.ToLower(strings.TrimSpace(*color))
	for _, c := range eventColors {
		if normalized == c.name || normalized == c.id {
			id := c.id
			return &id, nil
		}
	}
	var opts []string
	for _, c := range eventColors {
		opts = append(opts, c.name+" ("+c.id+")")
	}
	return nil, userErrorf("Invalid color_id '%s'. Must be one of: %s", *color, strings.Join(opts, ", "))
}

var conferenceNames = map[string]string{"zoom": "Zoom Meeting", "webex": "Webex", "teams": "Microsoft Teams", "microsoft teams": "Microsoft Teams"}

func resolveConferenceData(in *eventInput) (any, error) {
	helper := in.ConferenceProvider != "" || in.ConferenceURI != "" || in.ConferencePasscode != "" || in.ConferenceID != ""
	if present(in.ConferenceData) && helper {
		return nil, userErrorf("Provide either conference_data (raw payload) or the conference_provider/conference_uri helper params, not both.")
	}
	var resolved any
	if present(in.ConferenceData) {
		resolved = in.ConferenceData
	}
	if helper {
		provider, uri := strings.TrimSpace(in.ConferenceProvider), strings.TrimSpace(in.ConferenceURI)
		if provider == "" || uri == "" {
			return nil, userErrorf("conference_provider and conference_uri are both required to attach a third-party conference.")
		}
		name := provider
		if n, ok := conferenceNames[strings.ToLower(provider)]; ok {
			name = n
		}
		entry := map[string]any{"entryPointType": "video", "uri": uri, "label": name}
		if in.ConferencePasscode != "" {
			entry["passcode"] = in.ConferencePasscode
		}
		cd := map[string]any{"conferenceSolution": map[string]any{"key": map[string]any{"type": "addOn"}, "name": name},
			"entryPoints": []any{entry}}
		if in.ConferenceID != "" {
			cd["conferenceId"] = in.ConferenceID
		}
		resolved = cd
	}
	if resolved != nil && deref(in.AddGoogleMeet) {
		return nil, userErrorf("Cannot attach a third-party conference and add_google_meet on the same event; choose one.")
	}
	return resolved, nil
}

// normalizeAttendees accepts email strings and attendee objects.
func normalizeAttendees(raw json.RawMessage) ([]any, error) {
	if !present(raw) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, userErrorf("attendees must be a list")
	}
	var out []any
	for _, item := range items {
		var s string
		if json.Unmarshal(item, &s) == nil {
			out = append(out, map[string]any{"email": s})
			continue
		}
		var o map[string]any
		if json.Unmarshal(item, &o) == nil && o != nil {
			if _, ok := o["email"]; ok {
				out = append(out, o)
				continue
			}
		}
		return nil, userErrorf("Each attendee must be an email string or an object with an 'email' key; got %s", pyTypeName(item))
	}
	return out, nil
}

func pyTypeName(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	switch {
	case s == "null":
		return "NoneType"
	case s == "true" || s == "false":
		return "bool"
	case strings.HasPrefix(s, "["):
		return "list"
	case strings.HasPrefix(s, "{"):
		return "dict"
	case strings.HasPrefix(s, `"`):
		return "str"
	case strings.ContainsAny(s, ".eE"):
		return "float"
	}
	return "int"
}

// parseReminders validates reminder overrides (_parse_reminders_json).
func parseReminders(raw json.RawMessage) []any {
	if !present(raw) {
		return nil
	}
	var list []json.RawMessage
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s == "" || json.Unmarshal([]byte(s), &list) != nil {
			return nil
		}
	} else if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	if len(list) > 5 {
		list = list[:5]
	}
	var out []any
	for _, item := range list {
		var r struct {
			Method  *string          `json:"method"`
			Minutes *json.RawMessage `json:"minutes"`
		}
		if json.Unmarshal(item, &r) != nil || r.Method == nil || r.Minutes == nil {
			continue
		}
		method := strings.ToLower(*r.Method)
		if method != "popup" && method != "email" {
			continue
		}
		minutes, err := strconv.Atoi(strings.TrimSpace(string(*r.Minutes)))
		if err != nil || minutes < 0 || minutes > 40320 {
			continue
		}
		out = append(out, map[string]any{"method": method, "minutes": minutes})
	}
	return out
}

func remindersEmpty(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s == `""` || s == "[]"
}

var driveFileID = regexp.MustCompile(`(?:/d/|/file/d/|id=)([\w-]+)`)

// attachmentEntries turns Drive file IDs or URLs into Calendar attachments.
// The plugin has no Drive scope, so the title and MIME type stay generic, as
// workspace-mcp's fallback.
func attachmentEntries(list []string) []any {
	out := []any{}
	for _, att := range list {
		id := att
		if strings.HasPrefix(att, "https://") {
			id = ""
			if m := driveFileID.FindStringSubmatch(att); m != nil {
				id = m[1]
			}
		}
		if id == "" {
			continue
		}
		out = append(out, map[string]any{"fileUrl": "https://drive.google.com/open?id=" + id, "title": "Drive Attachment",
			"mimeType": "application/vnd.google-apps.drive-sdk"})
	}
	return out
}

func newRequestID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func zoneOr(specific, shared *string) *string {
	if specific != nil {
		return specific
	}
	return shared
}

func manageEvent(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := eventInput{CalendarID: "primary"}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if in.SendUpdates != nil {
		switch *in.SendUpdates {
		case "all", "externalOnly", "none":
		default:
			return output{}, userErrorf("Invalid send_updates '%s'. Must be one of: ['all', 'externalOnly', 'none']", *in.SendUpdates)
		}
	}
	if in.ThisAndFollowing && action != "update" {
		return output{}, userErrorf("this_and_following applies only to the update action.")
	}
	var conference any
	if action == "create" || action == "update" {
		var err error
		if conference, err = resolveConferenceData(&in); err != nil {
			return output{}, err
		}
		if in.ColorID, err = resolveColorID(in.ColorID); err != nil {
			return output{}, err
		}
	}
	sendUpdates := func(def string) string {
		if in.SendUpdates != nil {
			return *in.SendUpdates
		}
		return def
	}
	switch action {
	case "create":
		if deref(in.Summary) == "" || deref(in.StartTime) == "" || deref(in.EndTime) == "" {
			return output{}, userErrorf("summary, start_time, and end_time are required for create action")
		}
		return createEvent(ctx, t, &in, conference, sendUpdates("all"))
	case "update":
		if in.EventID == "" {
			return output{}, userErrorf("event_id is required for update action")
		}
		return modifyEvent(ctx, t, &in, conference, sendUpdates("all"))
	case "delete":
		if in.EventID == "" {
			return output{}, userErrorf("event_id is required for delete action")
		}
		if err := verifyEventExists(ctx, t, in.CalendarID, in.EventID, true); err != nil {
			return output{}, err
		}
		q := url.Values{"sendUpdates": {sendUpdates("all")}}
		if err := t.c.do(ctx, http.MethodDelete, t.c.calendar("calendars/"+seg(in.CalendarID)+"/events/"+seg(in.EventID), q), nil, nil); err != nil {
			return output{}, err
		}
		return textOut(fmt.Sprintf("Successfully deleted event (ID: %s) from calendar '%s' for %s.", in.EventID, in.CalendarID, t.email))
	case "move":
		if in.EventID == "" || in.DestinationCalendarID == "" {
			return output{}, userErrorf("event_id and destination_calendar_id are required for move action")
		}
		q := url.Values{"destination": {in.DestinationCalendarID}, "sendUpdates": {sendUpdates("none")}}
		var ev jobj
		if err := t.c.do(ctx, http.MethodPost, t.c.calendar("calendars/"+seg(in.CalendarID)+"/events/"+seg(in.EventID)+"/move", q), nil, &ev); err != nil {
			return output{}, err
		}
		organizer := in.DestinationCalendarID
		if o := ev.obj("organizer"); o != nil {
			organizer = o.s("email", organizer)
		}
		return textOut(fmt.Sprintf("Moved event '%s' (ID: %s) from calendar '%s' to '%s'. Link: %s",
			ev.s("summary", "No Title"), ev.s("id", in.EventID), in.CalendarID, organizer, ev.s("htmlLink", "No link available")))
	case "rsvp":
		if in.EventID == "" {
			return output{}, userErrorf("event_id is required for rsvp action")
		}
		if in.Response == "" {
			return output{}, userErrorf("response is required for rsvp action")
		}
		return rsvpEvent(ctx, t, &in, sendUpdates("all"))
	}
	return output{}, userErrorf("Invalid action '%s'. Must be 'create', 'update', 'delete', 'move', or 'rsvp'.", action)
}

func applyCommonEventFields(body map[string]any, in *eventInput) {
	if in.Transparency != nil && (*in.Transparency == "opaque" || *in.Transparency == "transparent") {
		body["transparency"] = *in.Transparency
	}
	if in.Visibility != nil {
		switch *in.Visibility {
		case "default", "public", "private", "confidential":
			body["visibility"] = *in.Visibility
		}
	}
	if in.GuestsCanModify != nil {
		body["guestsCanModify"] = *in.GuestsCanModify
	}
	if in.GuestsCanInviteOthers != nil {
		body["guestsCanInviteOthers"] = *in.GuestsCanInviteOthers
	}
	if in.GuestsCanSeeOtherGuests != nil {
		body["guestsCanSeeOtherGuests"] = *in.GuestsCanSeeOtherGuests
	}
}

func meetCreateRequest() map[string]any {
	return map[string]any{"createRequest": map[string]any{"requestId": newRequestID(), "conferenceSolutionKey": map[string]any{"type": "hangoutsMeet"}}}
}

func createEvent(ctx context.Context, t *toolCall, in *eventInput, conference any, sendUpdates string) (output, error) {
	start, err := buildTimeBoundary(*in.StartTime, zoneOr(in.StartTimezone, in.Timezone))
	if err != nil {
		return output{}, err
	}
	end, err := buildTimeBoundary(*in.EndTime, zoneOr(in.EndTimezone, in.Timezone))
	if err != nil {
		return output{}, err
	}
	body := map[string]any{"summary": *in.Summary, "start": start, "end": end}
	if in.Recurrence != nil && len(*in.Recurrence) > 0 {
		body["recurrence"] = *in.Recurrence
	}
	if deref(in.Location) != "" {
		body["location"] = *in.Location
	}
	if deref(in.Description) != "" {
		body["description"] = *in.Description
	}
	attendees, err := normalizeAttendees(in.Attendees)
	if err != nil {
		return output{}, err
	}
	if attendees != nil {
		body["attendees"] = attendees
	}
	if in.ColorID != nil {
		body["colorId"] = *in.ColorID
	}
	useDefault := true
	if in.UseDefaultReminders != nil {
		useDefault = *in.UseDefaultReminders
	}
	if present(in.Reminders) || !useDefault {
		reminders := map[string]any{"useDefault": useDefault && !present(in.Reminders)}
		if v := parseReminders(in.Reminders); len(v) > 0 {
			reminders["overrides"] = v
		}
		body["reminders"] = reminders
	}
	applyCommonEventFields(body, in)
	addMeet := deref(in.AddGoogleMeet)
	if addMeet {
		body["conferenceData"] = meetCreateRequest()
	} else if conference != nil {
		body["conferenceData"] = conference
	}
	q := url.Values{"sendUpdates": {sendUpdates}, "conferenceDataVersion": {"0"}}
	if addMeet || conference != nil {
		q.Set("conferenceDataVersion", "1")
	}
	if in.Attachments != nil && len(*in.Attachments) > 0 {
		body["attachments"] = attachmentEntries(*in.Attachments)
		q.Set("supportsAttachments", "true")
	}
	var created jobj
	if err := t.c.do(ctx, http.MethodPost, t.c.calendar("calendars/"+seg(in.CalendarID)+"/events", q), body, &created); err != nil {
		return output{}, err
	}
	link := created.s("htmlLink", "No link available")
	text := fmt.Sprintf("Successfully created event '%s' for %s. Link: %s", created.s("summary", *in.Summary), t.email, link) + savedEventTimes(created)
	if addMeet || conference != nil {
		if m := meetingLink(created); m != "" {
			label := "Conference"
			if addMeet {
				label = "Google Meet"
			}
			text += " " + label + ": " + m
		}
	}
	return textOut(text)
}

func eventNotFound(eventID, calendarID string) error {
	return fmt.Errorf("Event not found during verification. The event with ID '%s' could not be found in calendar '%s'. This may be due to incorrect ID format or the event no longer exists.", eventID, calendarID)
}

func verifyEventExists(ctx context.Context, t *toolCall, calendarID, eventID string, _ bool) error {
	var ev jobj
	err := t.c.get(ctx, t.c.calendar("calendars/"+seg(calendarID)+"/events/"+seg(eventID), nil), &ev)
	if statusOf(err) == http.StatusNotFound {
		return eventNotFound(eventID, calendarID)
	}
	return nil
}

func modifyEvent(ctx context.Context, t *toolCall, in *eventInput, conference any, sendUpdates string) (output, error) {
	body := map[string]any{}
	if in.Summary != nil {
		body["summary"] = *in.Summary
	}
	if in.StartTime != nil {
		b, err := buildTimeBoundary(*in.StartTime, zoneOr(in.StartTimezone, in.Timezone))
		if err != nil {
			return output{}, err
		}
		body["start"] = b
	}
	if in.EndTime != nil {
		b, err := buildTimeBoundary(*in.EndTime, zoneOr(in.EndTimezone, in.Timezone))
		if err != nil {
			return output{}, err
		}
		body["end"] = b
	}
	if in.Description != nil {
		body["description"] = *in.Description
	}
	if in.Location != nil {
		body["location"] = *in.Location
	}
	attendees, err := normalizeAttendees(in.Attendees)
	if err != nil {
		return output{}, err
	}
	if attendees != nil {
		body["attendees"] = attendees
	}
	if in.ColorID != nil {
		body["colorId"] = *in.ColorID
	}
	if in.Recurrence != nil {
		body["recurrence"] = *in.Recurrence
	}
	eventURL := t.c.calendar("calendars/"+seg(in.CalendarID)+"/events/"+seg(in.EventID), nil)
	if present(in.Reminders) || in.UseDefaultReminders != nil {
		reminders := map[string]any{}
		if in.UseDefaultReminders != nil {
			reminders["useDefault"] = *in.UseDefaultReminders
		} else {
			var existing jobj
			reminders["useDefault"] = true
			if t.c.get(ctx, eventURL, &existing) == nil {
				if r := existing.obj("reminders"); r != nil && r.has("useDefault") {
					reminders["useDefault"] = r.boolean("useDefault")
				}
			}
		}
		if present(in.Reminders) {
			if reminders["useDefault"] == true {
				reminders["useDefault"] = false
			}
			if v := parseReminders(in.Reminders); len(v) > 0 {
				reminders["overrides"] = v
			}
		}
		body["reminders"] = reminders
	}
	applyCommonEventFields(body, in)
	if conference != nil {
		body["conferenceData"] = conference
	} else if in.AddGoogleMeet != nil {
		if *in.AddGoogleMeet {
			body["conferenceData"] = meetCreateRequest()
		} else {
			body["conferenceData"] = nil
		}
	}
	if in.Attachments != nil {
		body["attachments"] = attachmentEntries(*in.Attachments)
	}
	if len(body) == 0 {
		return output{}, fmt.Errorf("No fields provided to modify the event.")
	}
	if in.ThisAndFollowing {
		series, err := splitRecurringEvent(ctx, t, in.CalendarID, in.EventID, body, sendUpdates)
		if err != nil {
			return output{}, err
		}
		return textOut(fmt.Sprintf("Successfully modified '%s' from instance %s onward for %s. Earlier instances keep the original series; this and following instances are now series ID %s. Link: %s",
			series.s("summary", pyOptional(in.Summary)), in.EventID, t.email, series.s("id", ""), series.s("htmlLink", "No link available")) + savedEventTimes(series))
	}
	var existing jobj
	if err := t.c.get(ctx, eventURL, &existing); err != nil {
		if statusOf(err) == http.StatusNotFound {
			return output{}, eventNotFound(in.EventID, in.CalendarID)
		}
	} else {
		for _, field := range []string{"summary", "description", "location", "attendees", "colorId", "recurrence"} {
			if _, set := body[field]; !set && existing.has(field) {
				body[field] = existing[field]
			}
		}
	}
	q := url.Values{"supportsAttachments": {"true"}, "conferenceDataVersion": {"1"}, "sendUpdates": {sendUpdates}}
	var updated jobj
	if err := t.c.do(ctx, http.MethodPatch, t.c.calendar("calendars/"+seg(in.CalendarID)+"/events/"+seg(in.EventID), q), body, &updated); err != nil {
		return output{}, err
	}
	text := fmt.Sprintf("Successfully modified event '%s' (ID: %s) for %s. Link: %s", updated.s("summary", pyOptional(in.Summary)), in.EventID, t.email,
		updated.s("htmlLink", "No link available")) + savedEventTimes(updated)
	switch {
	case conference != nil:
		if m := meetingLink(updated); m != "" {
			text += " Conference: " + m
		}
	case in.AddGoogleMeet != nil && *in.AddGoogleMeet:
		if m := meetingLink(updated); m != "" {
			text += " Google Meet: " + m
		}
	case in.AddGoogleMeet != nil:
		text += " (Google Meet removed)"
	}
	return textOut(text)
}

var seriesServerFields = map[string]bool{"created": true, "creator": true, "etag": true, "hangoutLink": true, "htmlLink": true,
	"iCalUID": true, "id": true, "organizer": true, "sequence": true, "updated": true}

// truncateRecurrence ends every RRULE just before splitAt.
func truncateRecurrence(recurrence []string, splitAt *boundary) []string {
	var until string
	if splitAt.allDay {
		until = splitAt.localDate.AddDate(0, 0, -1).Format("20060102")
	} else {
		until = splitAt.moment.Add(-time.Second).UTC().Format("20060102T150405Z")
	}
	out := make([]string, 0, len(recurrence))
	for _, line := range recurrence {
		if strings.HasPrefix(strings.ToUpper(line), "RRULE:") {
			var parts []string
			for _, part := range strings.Split(line[len("RRULE:"):], ";") {
				upper := strings.ToUpper(part)
				if !strings.HasPrefix(upper, "COUNT=") && !strings.HasPrefix(upper, "UNTIL=") {
					parts = append(parts, part)
				}
			}
			line = "RRULE:" + strings.Join(append(parts, "UNTIL="+until), ";")
		}
		out = append(out, line)
	}
	return out
}

// splitRecurringEvent applies changes to a recurring instance and all later
// ones by ending the series before it and inserting a new series.
func splitRecurringEvent(ctx context.Context, t *toolCall, calendarID, instanceID string, changes map[string]any, sendUpdates string) (jobj, error) {
	eventsURL := func(id string) string { return t.c.calendar("calendars/"+seg(calendarID)+"/events/"+seg(id), nil) }
	var instance jobj
	if err := t.c.get(ctx, eventsURL(instanceID), &instance); err != nil {
		return nil, err
	}
	seriesID := instance.s("recurringEventId", "")
	splitAt := parseEventBoundary(instance, "originalStartTime")
	if seriesID == "" || splitAt == nil || instance.s("status", "") == "cancelled" {
		return nil, userErrorf("Event '%s' is not an active instance of a recurring series. Pass a recurring instance ID from get_events.", instanceID)
	}
	var seriesRaw json.RawMessage
	if err := t.c.get(ctx, eventsURL(seriesID), &seriesRaw); err != nil {
		return nil, err
	}
	var series jobj
	_ = json.Unmarshal(seriesRaw, &series)
	first, last := parseEventBoundary(series, "start"), parseEventBoundary(series, "end")
	if first == nil || last == nil {
		return nil, fmt.Errorf("Series '%s' has no readable start or end.", seriesID)
	}
	sameStart := first.localDate.Equal(splitAt.localDate)
	if first.moment != nil && splitAt.moment != nil {
		sameStart = first.moment.Equal(*splitAt.moment)
	}
	if sameStart {
		return nil, userErrorf("Event '%s' is the first instance of its series. Update the series '%s' directly instead.", instanceID, seriesID)
	}
	recurrence := series.strs("recurrence")
	_, recurrenceChanged := changes["recurrence"]
	for _, r := range recurrence {
		upper := strings.ToUpper(r)
		if strings.HasPrefix(upper, "RDATE") {
			return nil, userErrorf("This series has RDATE entries, which cannot be split. Update the series directly instead.")
		}
	}
	if !recurrenceChanged {
		for _, r := range recurrence {
			if strings.Contains(strings.ToUpper(r), "COUNT=") {
				return nil, userErrorf("This series ends after a fixed COUNT. Pass recurrence for the new series.")
			}
		}
	}
	var end map[string]any
	if splitAt.allDay {
		span := last.localDate.Sub(first.localDate)
		end = map[string]any{"date": splitAt.localDate.Add(span).Format("2006-01-02")}
	} else {
		if first.moment == nil || last.moment == nil || splitAt.moment == nil {
			return nil, fmt.Errorf("Series '%s' has no readable start or end.", seriesID)
		}
		_ = json.Unmarshal(series["end"], &end)
		end["dateTime"] = pyISO(splitAt.moment.Add(last.moment.Sub(*first.moment)))
	}
	newSeries := map[string]any{}
	var full map[string]any
	_ = json.Unmarshal(seriesRaw, &full)
	for k, v := range full {
		if !seriesServerFields[k] {
			newSeries[k] = v
		}
	}
	var start any
	_ = json.Unmarshal(instance["originalStartTime"], &start)
	newSeries["id"] = strings.ReplaceAll(newRequestID(), "-", "")
	newSeries["start"], newSeries["end"] = start, end
	for k, v := range changes {
		newSeries[k] = v
	}
	for _, key := range []string{"start", "end"} {
		zone := series.obj(key).s("timeZone", "")
		boundaryMap, ok := newSeries[key].(map[string]any)
		if zone != "" && ok {
			if _, hasDT := boundaryMap["dateTime"]; hasDT {
				merged := map[string]any{"timeZone": zone}
				for k, v := range boundaryMap {
					merged[k] = v
				}
				newSeries[key] = merged
			}
		}
	}
	setRecurrence := func(rules []string) error {
		q := url.Values{"sendUpdates": {sendUpdates}}
		return t.c.do(ctx, http.MethodPatch, t.c.calendar("calendars/"+seg(calendarID)+"/events/"+seg(seriesID), q), map[string]any{"recurrence": rules}, nil)
	}
	if err := setRecurrence(truncateRecurrence(recurrence, splitAt)); err != nil {
		return nil, err
	}
	q := url.Values{"supportsAttachments": {"true"}, "conferenceDataVersion": {"1"}, "sendUpdates": {sendUpdates}}
	var created jobj
	errInsert := t.c.do(ctx, http.MethodPost, t.c.calendar("calendars/"+seg(calendarID)+"/events", q), newSeries, &created)
	if errInsert == nil {
		return created, nil
	}
	var existing jobj
	if t.c.get(ctx, eventsURL(newSeries["id"].(string)), &existing) == nil {
		return existing, nil
	}
	if errRestore := setRecurrence(recurrence); errRestore != nil {
		return nil, fmt.Errorf("Could not create the new series or restore series '%s', which now ends before instance '%s'. Restore its recurrence to %s.",
			seriesID, instanceID, pyStrList(recurrence))
	}
	return nil, errInsert
}

func rsvpEvent(ctx context.Context, t *toolCall, in *eventInput, sendUpdates string) (output, error) {
	switch in.Response {
	case "accepted", "declined", "tentative", "needsAction":
	default:
		return output{}, userErrorf("Invalid response '%s'. Must be one of: ['accepted', 'declined', 'needsAction', 'tentative']", in.Response)
	}
	var existing jobj
	if err := t.c.get(ctx, t.c.calendar("calendars/"+seg(in.CalendarID)+"/events/"+seg(in.EventID), nil), &existing); err != nil {
		return output{}, err
	}
	var attendees []map[string]any
	_ = json.Unmarshal(existing["attendees"], &attendees)
	if len(attendees) == 0 {
		return output{}, fmt.Errorf("This event has no attendee list; cannot update RSVP.")
	}
	if existing.obj("organizer").boolean("self") {
		return output{}, fmt.Errorf("You are the organizer of this event. Organizers cannot respond to their own invitations.")
	}
	index := -1
	for i, a := range attendees {
		if self, _ := a["self"].(bool); self {
			index = i
			break
		}
	}
	if index < 0 {
		return output{}, fmt.Errorf("%s was not found in the event's attendee list.", t.email)
	}
	attendees[index]["responseStatus"] = in.Response
	if in.RSVPComment != nil {
		attendees[index]["comment"] = *in.RSVPComment
	}
	var updated jobj
	q := url.Values{"sendUpdates": {sendUpdates}}
	if err := t.c.do(ctx, http.MethodPatch, t.c.calendar("calendars/"+seg(in.CalendarID)+"/events/"+seg(in.EventID), q),
		map[string]any{"attendees": attendees}, &updated); err != nil {
		return output{}, err
	}
	return textOut(fmt.Sprintf("Successfully updated RSVP for '%s' (ID: %s) to '%s' for %s.", updated.s("summary", "Unknown event"), in.EventID, in.Response, t.email))
}

// --- Out of Office and Focus Time ------------------------------------------

type statusEventInput struct {
	Action          string    `json:"action"`
	StartTime       *string   `json:"start_time"`
	EndTime         *string   `json:"end_time"`
	Summary         *string   `json:"summary"`
	Description     *string   `json:"description"`
	AutoDeclineMode *string   `json:"auto_decline_mode"`
	DeclineMessage  *string   `json:"decline_message"`
	ChatStatus      *string   `json:"chat_status"`
	Recurrence      *[]string `json:"recurrence"`
	Timezone        *string   `json:"timezone"`
	TimeMin         *string   `json:"time_min"`
	TimeMax         *string   `json:"time_max"`
	MaxResults      int       `json:"max_results"`
	EventID         string    `json:"event_id"`
	CalendarID      string    `json:"calendar_id"`
	PageToken       string    `json:"page_token"`
}

// statusKind describes Out of Office or Focus Time events.
type statusKind struct {
	label      string // "Out of Office" / "Focus Time"
	listLabel  string // "out-of-office" / "Focus Time"
	eventType  string
	properties string
	fn         string // function name prefix for errors
	chat       bool
}

var oooKind = statusKind{label: "Out of Office", listLabel: "out-of-office", eventType: "outOfOffice", properties: "outOfOfficeProperties", fn: "ooo_event"}
var focusKind = statusKind{label: "Focus Time", listLabel: "Focus Time", eventType: "focusTime", properties: "focusTimeProperties", fn: "focus_time_event", chat: true}

var autoDeclineModes = []string{"declineAllConflictingInvitations", "declineNone", "declineOnlyNewConflictingInvitations"}

func validateAutoDecline(mode *string, fn string) (string, error) {
	if mode == nil {
		return "declineAllConflictingInvitations", nil
	}
	for _, m := range autoDeclineModes {
		if *mode == m {
			return m, nil
		}
	}
	return "", userErrorf("[%s] Invalid auto_decline_mode '%s'. Must be one of: %s", fn, *mode, strings.Join(autoDeclineModes, ", "))
}

func validateChatStatus(status, fn string) (string, error) {
	if status == "available" || status == "doNotDisturb" {
		return status, nil
	}
	return "", userErrorf("[%s] Invalid chat_status '%s'. Must be one of: available, doNotDisturb", fn, status)
}

var explicitOffset = regexp.MustCompile(`[+-]\d{2}:\d{2}$`)

func statusTimeEntry(value, label string, timezone *string) (map[string]any, error) {
	if !strings.Contains(value, "T") {
		value += "T00:00:00"
	}
	hasOffset := strings.HasSuffix(value, "Z") || explicitOffset.MatchString(value)
	if !hasOffset && deref(timezone) == "" {
		return nil, userErrorf("%s events require either a timezone parameter or a start/end timestamp with an explicit UTC offset.", label)
	}
	entry := map[string]any{"dateTime": value}
	if deref(timezone) != "" {
		entry["timeZone"] = *timezone
	}
	return entry, nil
}

func boundaryDisplay(ev jobj, field string) string {
	b := ev.obj(field)
	if b == nil {
		return "N/A"
	}
	if v, ok := b.str("date"); ok {
		return v
	}
	return b.s("dateTime", "N/A")
}

func manageOutOfOffice(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	return manageStatusEvent(ctx, t, raw, oooKind)
}

func manageFocusTime(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	return manageStatusEvent(ctx, t, raw, focusKind)
}

func manageStatusEvent(ctx context.Context, t *toolCall, raw json.RawMessage, k statusKind) (output, error) {
	in := statusEventInput{MaxResults: 10, CalendarID: "primary"}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	if !k.chat {
		in.ChatStatus, in.Description = nil, nil
	}
	eventsURL := func(id string, q url.Values) string {
		p := "calendars/" + seg(in.CalendarID) + "/events"
		if id != "" {
			p += "/" + seg(id)
		}
		return t.c.calendar(p, q)
	}
	switch action := strings.ToLower(strings.TrimSpace(in.Action)); action {
	case "create":
		if deref(in.StartTime) == "" || deref(in.EndTime) == "" {
			return output{}, userErrorf("start_time and end_time are required for create action")
		}
		summary := deref(in.Summary)
		if summary == "" {
			summary = k.label
		}
		mode, err := validateAutoDecline(in.AutoDeclineMode, "create_"+k.fn)
		if err != nil {
			return output{}, err
		}
		props := map[string]any{"autoDeclineMode": mode, "declineMessage": deref(in.DeclineMessage)}
		chat := ""
		if k.chat {
			chat = deref(in.ChatStatus)
			if chat == "" {
				chat = "doNotDisturb"
			}
			if chat, err = validateChatStatus(chat, "create_"+k.fn); err != nil {
				return output{}, err
			}
			props["chatStatus"] = chat
		}
		start, err := statusTimeEntry(*in.StartTime, k.label, in.Timezone)
		if err != nil {
			return output{}, err
		}
		end, err := statusTimeEntry(*in.EndTime, k.label, in.Timezone)
		if err != nil {
			return output{}, err
		}
		body := map[string]any{"eventType": k.eventType, "summary": summary, "start": start, "end": end, k.properties: props, "transparency": "opaque"}
		if k.chat && deref(in.Description) != "" {
			body["description"] = *in.Description
		}
		if in.Recurrence != nil && len(*in.Recurrence) > 0 {
			body["recurrence"] = *in.Recurrence
		}
		var created jobj
		if err := t.c.do(ctx, http.MethodPost, eventsURL("", nil), body, &created); err != nil {
			return output{}, err
		}
		decline := deref(in.DeclineMessage)
		if decline == "" {
			decline = "(none)"
		}
		lines := []string{
			fmt.Sprintf("Successfully created %s event for %s.", k.label, t.email),
			"- Summary: " + summary,
			"- Start: " + boundaryDisplay(created, "start"),
			"- End: " + boundaryDisplay(created, "end"),
			"- Auto-decline: " + mode,
			"- Decline message: " + decline,
		}
		if k.chat {
			lines = append(lines, "- Chat status: "+chat)
		}
		lines = append(lines, "- Event ID: "+created.s("id", "N/A"), "- Link: "+created.s("htmlLink", "N/A"))
		return textOut(strings.Join(lines, "\n"))
	case "list":
		formatted := correctTimeFormat(in.TimeMin, deref(in.Timezone))
		if in.PageToken != "" && formatted == "" {
			return output{}, userErrorf("[list_%ss] page_token requires time_min. Pass the Pagination time_min from the previous response to preserve the original range.", k.fn)
		}
		effectiveMin := formatted
		if effectiveMin == "" {
			effectiveMin = nowUTCISO()
		}
		q := url.Values{"timeMin": {effectiveMin}, "maxResults": {strconv.Itoa(in.MaxResults)}, "singleEvents": {"true"},
			"orderBy": {"startTime"}, "eventTypes": {k.eventType}}
		if m := correctTimeFormat(in.TimeMax, deref(in.Timezone)); m != "" {
			q.Set("timeMax", m)
		}
		if in.PageToken != "" {
			q.Set("pageToken", in.PageToken)
		}
		var resp struct {
			Items         []jobj `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := t.c.get(ctx, eventsURL("", q), &resp); err != nil {
			return output{}, err
		}
		pagination := ""
		if resp.NextPageToken != "" {
			pagination = "Next page token: " + resp.NextPageToken + "\nPagination time_min: " + effectiveMin
		}
		if len(resp.Items) == 0 {
			if resp.NextPageToken != "" {
				return textOut(fmt.Sprintf("No %s events on this page for %s, and more pages remain.\n%s", k.listLabel, t.email, pagination))
			}
			return textOut(fmt.Sprintf("No %s events found for %s.", k.listLabel, t.email))
		}
		lines := []string{fmt.Sprintf("Found %d %s event(s) for %s:\n", len(resp.Items), k.listLabel, t.email)}
		for i, item := range resp.Items {
			props := item.obj(k.properties)
			lines = append(lines, fmt.Sprintf(`%d. "%s" (%s to %s)`, i+1, item.s("summary", k.label), boundaryDisplay(item, "start"), boundaryDisplay(item, "end")),
				"   Auto-decline: "+props.s("autoDeclineMode", "N/A"))
			if msg := props.s("declineMessage", ""); msg != "" {
				lines = append(lines, "   Decline message: "+msg)
			}
			if k.chat {
				if cs := props.s("chatStatus", ""); cs != "" {
					lines = append(lines, "   Chat status: "+cs)
				}
			}
			lines = append(lines, "   Event ID: "+item.s("id", "N/A"), "")
		}
		if pagination != "" {
			lines = append(lines, pagination)
		}
		return textOut(strings.TrimRight(strings.Join(lines, "\n"), " \n\t"))
	case "update":
		if in.EventID == "" {
			return output{}, userErrorf("event_id is required for update action")
		}
		var existing jobj
		if err := t.c.get(ctx, eventsURL(in.EventID, nil), &existing); err != nil {
			return output{}, err
		}
		if existing.s("eventType", "") != k.eventType {
			article := "an"
			if k.chat {
				article = "a"
			}
			return output{}, userErrorf("Event '%s' is not %s %s event (type: '%s'). Use manage_event to update regular events.", in.EventID, article, k.label, existing.s("eventType", "default"))
		}
		patch := map[string]any{}
		if in.Summary != nil {
			patch["summary"] = *in.Summary
		}
		if in.Description != nil {
			patch["description"] = *in.Description
		}
		if in.StartTime != nil {
			e, err := statusTimeEntry(*in.StartTime, k.label, in.Timezone)
			if err != nil {
				return output{}, err
			}
			patch["start"] = e
		}
		if in.EndTime != nil {
			e, err := statusTimeEntry(*in.EndTime, k.label, in.Timezone)
			if err != nil {
				return output{}, err
			}
			patch["end"] = e
		}
		if in.Recurrence != nil {
			patch["recurrence"] = *in.Recurrence
		}
		if in.AutoDeclineMode != nil || in.DeclineMessage != nil || in.ChatStatus != nil {
			old := existing.obj(k.properties)
			props := map[string]any{"autoDeclineMode": old.s("autoDeclineMode", "declineAllConflictingInvitations"), "declineMessage": old.s("declineMessage", "")}
			if in.AutoDeclineMode != nil {
				mode, err := validateAutoDecline(in.AutoDeclineMode, "update_"+k.fn)
				if err != nil {
					return output{}, err
				}
				props["autoDeclineMode"] = mode
			}
			if in.DeclineMessage != nil {
				props["declineMessage"] = *in.DeclineMessage
			}
			if k.chat {
				if in.ChatStatus != nil {
					cs, err := validateChatStatus(*in.ChatStatus, "update_"+k.fn)
					if err != nil {
						return output{}, err
					}
					props["chatStatus"] = cs
				} else if cs := old.s("chatStatus", ""); cs != "" {
					props["chatStatus"] = cs
				}
			}
			patch[k.properties] = props
		}
		if len(patch) == 0 {
			return textOut(fmt.Sprintf("No changes specified for %s event '%s'.", k.label, in.EventID))
		}
		var updated jobj
		if err := t.c.do(ctx, http.MethodPatch, eventsURL(in.EventID, nil), patch, &updated); err != nil {
			return output{}, err
		}
		return textOut(strings.Join([]string{
			fmt.Sprintf("Successfully updated %s event (ID: %s) for %s.", k.label, in.EventID, t.email),
			"- Summary: " + updated.s("summary", k.label),
			"- Start: " + boundaryDisplay(updated, "start"),
			"- End: " + boundaryDisplay(updated, "end"),
			"- Link: " + updated.s("htmlLink", "N/A"),
		}, "\n"))
	case "delete":
		if in.EventID == "" {
			return output{}, userErrorf("event_id is required for delete action")
		}
		var existing jobj
		if err := t.c.get(ctx, eventsURL(in.EventID, nil), &existing); err != nil {
			if statusOf(err) == http.StatusNotFound {
				return output{}, fmt.Errorf("Event not found. The event with ID '%s' could not be found in calendar '%s'.", in.EventID, in.CalendarID)
			}
			return output{}, err
		}
		if existing.s("eventType", "") != k.eventType {
			article := "an"
			if k.chat {
				article = "a"
			}
			return output{}, userErrorf("Event '%s' is not %s %s event (type: '%s'). Use manage_event to delete regular events.", in.EventID, article, k.label, existing.s("eventType", "default"))
		}
		if err := t.c.do(ctx, http.MethodDelete, eventsURL(in.EventID, nil), nil, nil); err != nil {
			return output{}, err
		}
		return textOut(fmt.Sprintf("Successfully deleted %s event (ID: %s) from calendar '%s' for %s.", k.label, in.EventID, in.CalendarID, t.email))
	default:
		return output{}, userErrorf("Invalid action '%s'. Must be 'create', 'list', 'update', or 'delete'.", action)
	}
}

// --- query_freebusy / manage_calendar --------------------------------------

func queryFreebusy(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	var in struct {
		TimeMin              *string  `json:"time_min"`
		TimeMax              *string  `json:"time_max"`
		CalendarIDs          []string `json:"calendar_ids"`
		GroupExpansionMax    *int     `json:"group_expansion_max"`
		CalendarExpansionMax *int     `json:"calendar_expansion_max"`
	}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	if in.TimeMin == nil || in.TimeMax == nil {
		return output{}, userErrorf("time_min and time_max are required")
	}
	timeMin, timeMax := correctTimeFormat(in.TimeMin, ""), correctTimeFormat(in.TimeMax, "")
	ids := in.CalendarIDs
	if len(ids) == 0 {
		ids = []string{"primary"}
	}
	items := make([]map[string]string, 0, len(ids))
	for _, id := range ids {
		items = append(items, map[string]string{"id": id})
	}
	body := map[string]any{"timeMin": timeMin, "timeMax": timeMax, "items": items}
	if in.GroupExpansionMax != nil {
		body["groupExpansionMax"] = *in.GroupExpansionMax
	}
	if in.CalendarExpansionMax != nil {
		body["calendarExpansionMax"] = *in.CalendarExpansionMax
	}
	var resp struct {
		Calendars json.RawMessage `json:"calendars"`
		TimeMin   string          `json:"timeMin"`
		TimeMax   string          `json:"timeMax"`
	}
	if err := t.c.do(ctx, http.MethodPost, t.c.calendar("freeBusy", nil), body, &resp); err != nil {
		return output{}, err
	}
	keys := orderedKeys(resp.Calendars)
	if len(keys) == 0 {
		return textOut(fmt.Sprintf("No free/busy information found for the requested calendars for %s.", t.email))
	}
	var calendars map[string]struct {
		Errors []struct {
			Domain string `json:"domain"`
			Reason string `json:"reason"`
		} `json:"errors"`
		Busy []struct {
			Start string `json:"start"`
			End   string `json:"end"`
		} `json:"busy"`
	}
	_ = json.Unmarshal(resp.Calendars, &calendars)
	if resp.TimeMin == "" {
		resp.TimeMin = timeMin
	}
	if resp.TimeMax == "" {
		resp.TimeMax = timeMax
	}
	lines := []string{"Free/Busy information for " + t.email + ":", "Time range: " + resp.TimeMin + " to " + resp.TimeMax, ""}
	for _, id := range keys {
		data := calendars[id]
		lines = append(lines, "Calendar: "+id)
		if len(data.Errors) > 0 {
			lines = append(lines, "  Errors:")
			for _, e := range data.Errors {
				lines = append(lines, "    - "+orDefault(e.Domain, "unknown")+": "+orDefault(e.Reason, "unknown"))
			}
			lines = append(lines, "")
			continue
		}
		if len(data.Busy) == 0 {
			lines = append(lines, "  Status: Free (no busy periods)")
		} else {
			lines = append(lines, fmt.Sprintf("  Busy periods: %d", len(data.Busy)))
			for _, p := range data.Busy {
				lines = append(lines, "    - "+orDefault(p.Start, "Unknown")+" to "+orDefault(p.End, "Unknown"))
			}
		}
		lines = append(lines, "")
	}
	return textOut(strings.Join(lines, "\n"))
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

var aclRoles = []string{"none", "freeBusyReader", "reader", "writerWithoutPrivateAccess", "writer", "owner"}

func resolveACLRole(role *string, action string) (string, error) {
	if role == nil || strings.TrimSpace(*role) == "" {
		return "", userErrorf("role is required for %s action", action)
	}
	for _, r := range aclRoles {
		if strings.EqualFold(strings.TrimSpace(*role), r) {
			return r, nil
		}
	}
	return "", userErrorf("Invalid role '%s'. Must be one of: %s", *role, strings.Join(aclRoles, ", "))
}

func formatACLRule(rule jobj) string {
	scope := rule.obj("scope")
	target := joinNonEmpty(" ", scope.s("type", ""), scope.s("value", ""))
	return "- " + fieldOr(rule, "role", "None") + ": " + target + " (Rule ID: " + fieldOr(rule, "id", "None") + ")"
}

func manageCalendar(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		Action            string  `json:"action"`
		Summary           string  `json:"summary"`
		Description       string  `json:"description"`
		Timezone          string  `json:"timezone"`
		CalendarID        string  `json:"calendar_id"`
		Role              *string `json:"role"`
		ScopeType         string  `json:"scope_type"`
		ScopeValue        string  `json:"scope_value"`
		RuleID            string  `json:"rule_id"`
		SendNotifications bool    `json:"send_notifications"`
		PageToken         string  `json:"page_token"`
	}{CalendarID: "primary", ScopeType: "user", SendNotifications: true}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	aclURL := func(rule string, q url.Values) string {
		p := "calendars/" + seg(in.CalendarID) + "/acl"
		if rule != "" {
			p += "/" + seg(rule)
		}
		return t.c.calendar(p, q)
	}
	switch action {
	case "create":
		if in.Summary == "" {
			return output{}, userErrorf("summary is required for create action")
		}
		body := map[string]any{"summary": in.Summary}
		if in.Description != "" {
			body["description"] = in.Description
		}
		if in.Timezone != "" {
			body["timeZone"] = in.Timezone
		}
		var created jobj
		if err := t.c.do(ctx, http.MethodPost, t.c.calendar("calendars", nil), body, &created); err != nil {
			return output{}, err
		}
		return textOut(fmt.Sprintf("Created calendar '%s' (ID: %s)", created.s("summary", in.Summary), created.s("id", "")))
	case "list_sharing":
		q := url.Values{}
		if in.PageToken != "" {
			q.Set("pageToken", in.PageToken)
		}
		var resp struct {
			Items         []jobj `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := t.c.get(ctx, aclURL("", q), &resp); err != nil {
			return output{}, err
		}
		lines := []string{fmt.Sprintf("Found %d sharing rules for calendar '%s':", len(resp.Items), in.CalendarID)}
		for _, r := range resp.Items {
			lines = append(lines, formatACLRule(r))
		}
		if resp.NextPageToken != "" {
			lines = append(lines, "\nNext page token: "+resp.NextPageToken)
		}
		return textOut(strings.Join(lines, "\n"))
	case "share":
		role, err := resolveACLRole(in.Role, action)
		if err != nil {
			return output{}, err
		}
		scopeType := strings.ToLower(strings.TrimSpace(in.ScopeType))
		value := strings.TrimSpace(in.ScopeValue)
		var scope map[string]string
		switch scopeType {
		case "default":
			if value != "" {
				return output{}, userErrorf("scope_value must be omitted for scope_type 'default'")
			}
			scope = map[string]string{"type": "default"}
		case "user", "group", "domain":
			if value == "" {
				return output{}, userErrorf("scope_value is required for scope_type '%s'", scopeType)
			}
			scope = map[string]string{"type": scopeType, "value": value}
		default:
			return output{}, userErrorf("Invalid scope_type '%s'. Must be one of: default, user, group, domain", scopeType)
		}
		var rule jobj
		q := url.Values{"sendNotifications": {strconv.FormatBool(in.SendNotifications)}}
		if err := t.c.do(ctx, http.MethodPost, aclURL("", q), map[string]any{"role": role, "scope": scope}, &rule); err != nil {
			return output{}, err
		}
		return textOut(fmt.Sprintf("Shared calendar '%s':\n%s", in.CalendarID, formatACLRule(rule)))
	case "update_sharing", "unshare":
	default:
		return output{}, userErrorf("Invalid action '%s'. Must be 'create', 'list_sharing', 'share', 'update_sharing', or 'unshare'.", action)
	}
	ruleID := strings.TrimSpace(in.RuleID)
	if ruleID == "" {
		return output{}, userErrorf("rule_id is required for %s action. Use action 'list_sharing' to find it.", action)
	}
	owner := strings.ToLower(t.email)
	if (strings.EqualFold(in.CalendarID, "primary") || strings.ToLower(in.CalendarID) == owner) && strings.ToLower(ruleID) == "user:"+owner {
		return output{}, userErrorf("Rule '%s' is the owner's access to their primary calendar and cannot be changed or removed.", ruleID)
	}
	var err error
	var rule jobj
	if action == "update_sharing" {
		role, errRole := resolveACLRole(in.Role, action)
		if errRole != nil {
			return output{}, errRole
		}
		q := url.Values{"sendNotifications": {strconv.FormatBool(in.SendNotifications)}}
		err = t.c.do(ctx, http.MethodPatch, aclURL(ruleID, q), map[string]any{"role": role}, &rule)
	} else {
		err = t.c.do(ctx, http.MethodDelete, aclURL(ruleID, nil), nil, nil)
	}
	if statusOf(err) == http.StatusNotFound {
		return output{}, userErrorf("No sharing rule '%s' found on calendar '%s'. Use action 'list_sharing' to see rule IDs.", ruleID, in.CalendarID)
	}
	if err != nil {
		return output{}, err
	}
	if action == "update_sharing" {
		return textOut(fmt.Sprintf("Updated sharing on calendar '%s':\n%s", in.CalendarID, formatACLRule(rule)))
	}
	return textOut(fmt.Sprintf("Removed sharing rule '%s' from calendar '%s'.", ruleID, in.CalendarID))
}
