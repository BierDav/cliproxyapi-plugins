package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultStops = 5
	maxStops     = 20
	maxStopQuery = 200

	defaultConnections = 3
	// maxConnections is what the timetable gives for one question.
	maxConnections = 6
)

// StopsInput is the search_stops request.
type StopsInput struct {
	Query      string `json:"query" jsonschema:"name of the stop, with its town, e.g. 'Kaprun Ortsmitte'"`
	MaxResults int    `json:"max_results,omitempty" jsonschema:"1 to 20 stops, 5 by default"`
}

// Stop is a stop or station.
type Stop struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Modes     []string `json:"modes" jsonschema:"what stops there: train, bus, tram, underground, ship, on_call"`
	Latitude  float64  `json:"latitude,omitempty"`
	Longitude float64  `json:"longitude,omitempty"`
}

// StopsOutput is the search_stops answer, best match first.
type StopsOutput struct {
	Stops []Stop `json:"stops"`
}

// ConnectionsInput is the search_connections request.
type ConnectionsInput struct {
	From        string `json:"from" jsonschema:"stop ID from search_stops"`
	To          string `json:"to" jsonschema:"stop ID from search_stops"`
	ArriveBy    string `json:"arrive_by,omitempty" jsonschema:"latest planned arrival, e.g. 2027-01-07T08:00:00+01:00; without an offset it is Austrian time"`
	DepartAfter string `json:"depart_after,omitempty" jsonschema:"earliest departure, in the same format; give this or arrive_by, or neither for now"`
	MaxResults  int    `json:"max_results,omitempty" jsonschema:"1 to 6 connections, those closest to the asked time; 3 by default"`
	Stops       bool   `json:"include_stops,omitempty" jsonschema:"also list the stops each leg passes"`
}

// The answers of search_connections that are not errors.
const (
	statusOK               = "ok"
	statusNoConnection     = "no_connection"
	statusOutsideTimetable = "outside_timetable"
)

// ConnectionsOutput is the search_connections answer. Connections is absent,
// not empty, when the timetable doesn't cover the date, so that nobody reads
// that as "nothing runs".
type ConnectionsOutput struct {
	Status      string       `json:"status" jsonschema:"ok, no_connection, or outside_timetable (the date is not covered; says nothing about connections)"`
	Connections []Connection `json:"connections,omitzero" jsonschema:"in order of time; absent when status is outside_timetable"`
	Timetable   *Period      `json:"timetable,omitempty" jsonschema:"the dates the timetable covers, when status is outside_timetable"`
}

// Period is a range of dates, both included.
type Period struct {
	FirstDay string `json:"first_day"`
	LastDay  string `json:"last_day"`
}

// Value is a time or platform: as in the timetable and, if there is live data,
// as expected now.
type Value struct {
	Planned  string `json:"planned,omitempty" jsonschema:"from the timetable"`
	Expected string `json:"expected,omitempty" jsonschema:"live; absent when there is no live data"`
}

// Connection is one way to get there.
type Connection struct {
	Departure Value `json:"departure"`
	Arrival   Value `json:"arrival"`
	Changes   int   `json:"changes"`
	Cancelled bool  `json:"cancelled" jsonschema:"whether any leg is cancelled"`
	Legs      []Leg `json:"legs"`
}

// Leg is one ride or walk.
type Leg struct {
	Mode      string `json:"mode" jsonschema:"train, bus, tram, underground, ship, on_call (on demand, usually to be booked by phone), walk or other"`
	Line      string `json:"line,omitempty"`
	Direction string `json:"direction,omitempty"`
	From      Call   `json:"from"`
	To        Call   `json:"to"`
	Cancelled bool   `json:"cancelled"`
	Missed    bool   `json:"missed,omitempty" jsonschema:"delays make this leg unreachable from the one before"`
	Stops     []Call `json:"stops,omitempty" jsonschema:"the stops in between"`
}

// Call is a stop on a leg.
type Call struct {
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	Arrival   *Value `json:"arrival,omitempty"`
	Departure *Value `json:"departure,omitempty"`
	Platform  *Value `json:"platform,omitempty"`
	Cancelled bool   `json:"cancelled,omitempty"`
}

func newServer() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: serverName, Title: "ÖBB timetable", Version: pluginVersion}, nil)
	openWorld := true
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &openWorld}
	mcp.AddTool(srv, &mcp.Tool{
		Name: "search_stops",
		Description: "Find public transport stops and stations in Austria by name, with the IDs that search_connections needs. " +
			"The timetable always suggests something, also for a name that doesn't exist, so check the names. An ID stays the same and can be stored.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in StopsInput) (*mcp.CallToolResult, StopsOutput, error) {
		out, err := searchStops(ctx, in)
		return nil, out, err
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "search_connections",
		Description: "Find connections between two stops in Austria with trains, regional buses, trams and undergrounds, arriving by or departing after a time, " +
			"up to about a year ahead. Read-only: it buys no tickets. Times are planned (timetable) and, close to departure, expected (live). " +
			"When nothing suitable runs that day, the answer can hold connections of the day before or after, so check the dates.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ConnectionsInput) (*mcp.CallToolResult, ConnectionsOutput, error) {
		out, err := searchConnections(ctx, in)
		return nil, out, err
	})
	return srv
}

// limit reads an optional count.
func limit(n, standard, most int) (int, error) {
	if n == 0 {
		return standard, nil
	}
	if n < 1 || n > most {
		return 0, fmt.Errorf("max_results must be 1 to %d", most)
	}
	return n, nil
}

var viennaMain = regexp.MustCompile(`(?i)\bWien\s+Hauptbahnhof\b`)

func searchStops(ctx context.Context, in StopsInput) (StopsOutput, error) {
	query := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(in.Query), "?"))
	n, err := limit(in.MaxResults, defaultStops, maxStops)
	switch {
	case err != nil:
		return StopsOutput{}, err
	case query == "":
		return StopsOutput{}, errors.New("query must not be empty")
	case len(query) > maxStopQuery:
		return StopsOutput{}, fmt.Errorf("query must be at most %d bytes", maxStopQuery)
	}
	var res struct {
		Match struct {
			Locations []location `json:"locL"`
		} `json:"match"`
	}
	// The timetable answers "Wien Hauptbahnhof" with other stations only. Other
	// towns are left alone: some have no "Hbf" and are found by "Hauptbahnhof".
	query = viennaMain.ReplaceAllString(query, "Wien Hbf")
	// The question mark asks for similar names too.
	request := map[string]any{"input": map[string]any{"field": "S", "maxLoc": n, "loc": map[string]string{"type": "S", "name": query + "?"}}}
	out := StopsOutput{Stops: []Stop{}}
	var refused *hafasError
	if err := ask(ctx, "LocMatch", request, &res); errors.As(err, &refused) && refused.Code == "NO_MATCH" {
		return out, nil
	} else if err != nil {
		return StopsOutput{}, err
	}
	for _, l := range res.Match.Locations {
		if l.ID == "" {
			continue
		}
		s := Stop{ID: l.ID, Name: l.Name, Modes: modes(l.Class)}
		if l.Coord != nil {
			s.Latitude, s.Longitude = float64(l.Coord.Y)/1e6, float64(l.Coord.X)/1e6
		}
		out.Stops = append(out.Stops, s)
	}
	return out, nil
}

// classes are ÖBB's product classes. 2 is rail replacement.
var classes = []struct {
	mask int
	mode string
}{
	{1 | 4 | 8 | 16 | 32 | 4096, "train"},
	{2 | 64, "bus"},
	{512, "tram"},
	{256, "underground"},
	{128, "ship"},
	{2048, "on_call"},
}

func modes(class int) []string {
	out := []string{}
	for _, c := range classes {
		if class&c.mask != 0 {
			out = append(out, c.mode)
		}
	}
	return out
}

var stopID = regexp.MustCompile(`^[0-9]{1,12}$`)

// parseTime reads a time with an offset, or without one as Austrian time.
func parseTime(name, value string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t.In(vienna), nil
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if t, err := time.ParseInLocation(layout, value, vienna); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("%s must be a time like 2027-01-07T08:00:00+01:00", name)
}

func searchConnections(ctx context.Context, in ConnectionsInput) (ConnectionsOutput, error) {
	from, to := strings.TrimSpace(in.From), strings.TrimSpace(in.To)
	n, err := limit(in.MaxResults, defaultConnections, maxConnections)
	switch {
	case err != nil:
		return ConnectionsOutput{}, err
	case !stopID.MatchString(from) || !stopID.MatchString(to):
		return ConnectionsOutput{}, errors.New("from and to must be stop IDs from search_stops")
	case in.ArriveBy != "" && in.DepartAfter != "":
		return ConnectionsOutput{}, errors.New("give arrive_by or depart_after, not both")
	}
	when, arrive := now().In(vienna), in.ArriveBy != ""
	if arrive {
		when, err = parseTime("arrive_by", in.ArriveBy)
	} else if in.DepartAfter != "" {
		when, err = parseTime("depart_after", in.DepartAfter)
	}
	if err != nil {
		return ConnectionsOutput{}, err
	}
	stop := func(id string) []any { return []any{map[string]string{"type": "S", "lid": "A=1@L=" + id + "@"}} }
	var res trip
	err = ask(ctx, "TripSearch", map[string]any{
		"depLocL": stop(from), "arrLocL": stop(to),
		"outDate": when.Format("20060102"), "outTime": when.Format("150405"), "outFrwd": !arrive,
		"numF": maxConnections, "getPasslist": in.Stops, "getPolyline": false, "getTariff": false,
	}, &res)
	var refused *hafasError
	if errors.As(err, &refused) {
		switch refused.Code {
		case "H890", "H891":
			return ConnectionsOutput{Status: statusNoConnection, Connections: []Connection{}}, nil
		case "H9360":
			return ConnectionsOutput{Status: statusOutsideTimetable, Timetable: period(refused.Text)}, nil
		case "H9380", "H895":
			return ConnectionsOutput{}, fmt.Errorf("%s: from and to are the same stop or next to each other", codeSameStop)
		case "LOCATION", "H9260", "H9300":
			return ConnectionsOutput{}, fmt.Errorf("%s: the ÖBB timetable doesn't know the stop ID %s or %s; look it up again with search_stops", codeUnknownStop, from, to)
		}
	}
	if err != nil {
		return ConnectionsOutput{}, err
	}
	out := ConnectionsOutput{Status: statusOK, Connections: []Connection{}}
	for i := range res.Connections {
		c, fits, err := res.connection(i, when, arrive, in.Stops)
		if err != nil {
			return ConnectionsOutput{}, fmt.Errorf("%s: the ÖBB timetable's answer was not readable", codeUnavailable)
		}
		if fits {
			out.Connections = append(out.Connections, c)
		}
	}
	if extra := len(out.Connections) - n; extra > 0 && arrive {
		out.Connections = out.Connections[extra:]
	} else if extra > 0 {
		out.Connections = out.Connections[:n]
	}
	if len(out.Connections) == 0 {
		out.Status = statusNoConnection
	}
	return out, nil
}

// now is replaced by the tests.
var now = time.Now

var periodPattern = regexp.MustCompile(`\((\d{2})\.(\d{2})\.(\d{4}) - (\d{2})\.(\d{2})\.(\d{4})\)`)

// period finds the timetable's dates in the server's error text.
func period(text string) *Period {
	m := periodPattern.FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	return &Period{FirstDay: m[3] + "-" + m[2] + "-" + m[1], LastDay: m[6] + "-" + m[5] + "-" + m[4]}
}

var errReference = errors.New("reference to a missing entry")

// connection reads the i-th connection, and whether it keeps to the asked
// time. A late vehicle that can still be caught departs after it.
func (t *trip) connection(i int, when time.Time, arrive, stops bool) (Connection, bool, error) {
	raw := t.Connections[i]
	c := Connection{Changes: raw.Changes, Cancelled: raw.Departure.DepartureCancelled || raw.Arrival.ArrivalCancelled, Legs: []Leg{}}
	depPlanned, depLive, err := raw.Departure.departure(raw.Date)
	if err != nil {
		return c, false, err
	}
	arrPlanned, arrLive, err := raw.Arrival.arrival(raw.Date)
	if err != nil {
		return c, false, err
	}
	if (depPlanned.IsZero() && depLive.IsZero()) || (arrPlanned.IsZero() && arrLive.IsZero()) {
		return c, false, errors.New("connection without times")
	}
	c.Departure, c.Arrival = value(depPlanned, depLive), value(arrPlanned, arrLive)
	for _, s := range raw.Sections {
		leg, err := t.leg(s, raw.Date, stops)
		if err != nil {
			return c, false, err
		}
		// Changing within a stop is a walk from the stop to itself.
		if leg.Mode == "walk" && leg.From.ID != "" && leg.From.ID == leg.To.ID {
			continue
		}
		c.Cancelled = c.Cancelled || leg.Cancelled
		c.Legs = append(c.Legs, leg)
	}
	if arrive {
		if arrPlanned.IsZero() {
			arrPlanned = arrLive
		}
		return c, !arrPlanned.After(when), nil
	}
	return c, !depPlanned.Before(when.Truncate(time.Minute)) || !depLive.Before(when.Truncate(time.Minute)), nil
}

func (t *trip) leg(s section, date string, stops bool) (Leg, error) {
	leg := Leg{Mode: "other", Cancelled: s.Departure.DepartureCancelled || s.Arrival.ArrivalCancelled}
	switch {
	case s.Type == "WALK" || s.Type == "TRSF":
		leg.Mode = "walk"
		// The server can leave the offset of a walk's first end at 0.
		if d, a := s.Departure.DepartureOffset, s.Arrival.ArrivalOffset; d != nil && a != nil && *d == 0 {
			s.Departure.DepartureOffset = a
		} else if d != nil && a != nil && *a == 0 {
			s.Arrival.ArrivalOffset = d
		}
	case s.Journey != nil:
		if p := s.Journey.Product; p < 0 || p >= len(t.Common.Products) {
			return leg, errReference
		}
		line := t.Common.Products[s.Journey.Product]
		if m := modes(line.Class); len(m) > 0 {
			leg.Mode = m[0]
		}
		leg.Line, leg.Direction = strings.TrimSpace(line.Name), strings.TrimSpace(s.Journey.Direction)
		leg.Cancelled = leg.Cancelled || s.Journey.Cancelled
		leg.Missed = s.Journey.Reachable != nil && !*s.Journey.Reachable
	}
	var err error
	if leg.From, err = t.call(s.Departure, date, false, true); err != nil {
		return leg, err
	}
	if leg.To, err = t.call(s.Arrival, date, true, false); err != nil {
		return leg, err
	}
	if stops && s.Journey != nil && len(s.Journey.Stops) > 2 {
		for _, st := range s.Journey.Stops[1 : len(s.Journey.Stops)-1] {
			c, err := t.call(st, date, true, true)
			if err != nil {
				return leg, err
			}
			leg.Stops = append(leg.Stops, c)
		}
	}
	return leg, nil
}

// call reads a stop with its arrival, departure or both.
func (t *trip) call(s stopTime, date string, arrival, departure bool) (Call, error) {
	if s.Location < 0 || s.Location >= len(t.Common.Locations) {
		return Call{}, errReference
	}
	l := t.Common.Locations[s.Location]
	c := Call{ID: l.ID, Name: l.Name}
	if arrival {
		planned, live, err := s.arrival(date)
		if err != nil {
			return c, err
		}
		c.Arrival = optional(value(planned, live))
		c.Platform = optional(Value{Planned: s.ArrivalPlatform.text(), Expected: s.ArrivalPlatformR.text()})
		c.Cancelled = s.ArrivalCancelled
	}
	if departure {
		planned, live, err := s.departure(date)
		if err != nil {
			return c, err
		}
		c.Departure = optional(value(planned, live))
		if p := optional(Value{Planned: s.DeparturePlatform.text(), Expected: s.DeparturePlatformR.text()}); p != nil {
			c.Platform = p
		}
		c.Cancelled = c.Cancelled || s.DepartureCancelled
	}
	return c, nil
}

func (p *platform) text() string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(p.Text)
}

func (s stopTime) departure(date string) (planned, live time.Time, err error) {
	return both(date, s.Departure, s.DepartureLive, s.DepartureOffset)
}

func (s stopTime) arrival(date string) (planned, live time.Time, err error) {
	return both(date, s.Arrival, s.ArrivalLive, s.ArrivalOffset)
}

func both(date, planned, live string, offset *int) (p, l time.Time, err error) {
	if p, err = at(date, planned, offset); err == nil {
		l, err = at(date, live, offset)
	}
	return p, l, err
}

func value(planned, live time.Time) Value {
	format := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.Format(time.RFC3339)
	}
	return Value{Planned: format(planned), Expected: format(live)}
}

// optional is nil for an empty value.
func optional(v Value) *Value {
	if v == (Value{}) {
		return nil
	}
	return &v
}
