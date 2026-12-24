package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
)

// The files in testdata are answers of the timetable from December 2026,
// shortened to what the plugin reads.

// timetable answers every request with one body and keeps the last request.
type timetable struct {
	status int
	body   string
	sent   map[string]any
	calls  int
}

func install(t *testing.T, f *timetable) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Services []struct {
				Method  string         `json:"meth"`
				Request map[string]any `json:"req"`
			} `json:"svcReqL"`
		}
		if json.Unmarshal(raw, &body) != nil || len(body.Services) != 1 || r.Method != http.MethodPost {
			t.Errorf("request = %s", raw)
			return
		}
		f.calls++
		f.sent = body.Services[0].Request
		if f.status != 0 {
			w.WriteHeader(f.status)
		}
		_, _ = io.WriteString(w, f.body)
	}))
	t.Cleanup(srv.Close)
	oldEndpoint, oldNow := endpoint, now
	t.Cleanup(func() { endpoint, now = oldEndpoint, oldNow })
	endpoint = srv.URL
	now = func() time.Time { return time.Date(2026, 12, 24, 12, 20, 0, 0, time.UTC) }
	if raw, failed := plugin.Call("plugin.register", []byte(`{}`)); failed || !strings.Contains(string(raw), `"mcp_servers":[{"name":"oebb"`) {
		t.Fatalf("register = %s", raw)
	}
}

func recorded(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

type result struct {
	IsError    bool
	Text       string
	Structured json.RawMessage
}

func call(t *testing.T, tool, arguments string) result {
	t.Helper()
	raw, failed := plugin.Call(mcpserver.MethodToolsCall, []byte(`{"server":"oebb","name":"`+tool+`","arguments":`+arguments+`}`))
	if failed {
		t.Fatalf("call failed: %s", raw)
	}
	var envelope struct {
		Result struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				Structured json.RawMessage `json:"structuredContent"`
			} `json:"result"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || len(envelope.Result.Result.Content) != 1 {
		t.Fatalf("answer = %s (%v)", raw, err)
	}
	r := envelope.Result.Result
	return result{r.IsError, r.Content[0].Text, r.Structured}
}

func connections(t *testing.T, arguments string) ConnectionsOutput {
	t.Helper()
	r := call(t, "search_connections", arguments)
	var out ConnectionsOutput
	if r.IsError || json.Unmarshal(r.Structured, &out) != nil {
		t.Fatalf("search_connections = %+v", r)
	}
	var same ConnectionsOutput
	if json.Unmarshal([]byte(r.Text), &same) != nil || !reflect.DeepEqual(out, same) {
		t.Errorf("the text differs from the structured answer: %s", r.Text)
	}
	return out
}

func TestSearchStops(t *testing.T) {
	f := &timetable{body: recorded(t, "stops")}
	install(t, f)
	r := call(t, "search_stops", `{"query":" Zell am See Postplatz? ","max_results":3}`)
	var out StopsOutput
	if r.IsError || json.Unmarshal(r.Structured, &out) != nil || len(out.Stops) != 3 {
		t.Fatalf("stops = %+v", r)
	}
	if want := (Stop{ID: "596359", Name: "Zell am See Postplatz", Modes: []string{"train", "bus"}, Latitude: 47.32337, Longitude: 12.795902}); !reflect.DeepEqual(out.Stops[0], want) {
		t.Errorf("stop = %+v", out.Stops[0])
	}
	if out.Stops[1].Modes[0] != "bus" || len(out.Stops[1].Modes) != 1 {
		t.Errorf("modes = %v", out.Stops[1].Modes)
	}
	input := f.sent["input"].(map[string]any)
	if input["maxLoc"] != 3.0 || input["loc"].(map[string]any)["name"] != "Zell am See Postplatz?" {
		t.Errorf("sent = %v", f.sent)
	}
}

func TestViennaMainStationIsSearchedAsHbf(t *testing.T) {
	f := &timetable{body: recorded(t, "stops")}
	install(t, f)
	for query, want := range map[string]string{
		"Wien Hauptbahnhof":  "Wien Hbf?",
		"wien hauptbahnhof":  "Wien Hbf?",
		"Krems Hauptbahnhof": "Krems Hauptbahnhof?",
	} {
		if r := call(t, "search_stops", `{"query":"`+query+`"}`); r.IsError {
			t.Fatalf("search_stops = %+v", r)
		}
		if got := f.sent["input"].(map[string]any)["loc"].(map[string]any)["name"]; got != want {
			t.Errorf("%q was sent as %q, want %q", query, got, want)
		}
	}
}

func TestBusTwoWeeksAheadHasPlannedTimesOnly(t *testing.T) {
	f := &timetable{body: recorded(t, "bus")}
	install(t, f)
	out := connections(t, `{"from":"596359","to":"596082","arrive_by":"2027-01-07T08:00:00+01:00","max_results":2}`)
	if out.Status != "ok" || len(out.Connections) != 2 {
		t.Fatalf("answer = %+v", out)
	}
	// The two closest to the asked arrival, in order of time.
	c := out.Connections[1]
	if c.Departure != (Value{Planned: "2027-01-07T07:35:00+01:00"}) || c.Arrival != (Value{Planned: "2027-01-07T07:58:00+01:00"}) || c.Cancelled || c.Changes != 0 {
		t.Errorf("connection = %+v", c)
	}
	want := Leg{Mode: "bus", Line: "Bus 660", Direction: c.Legs[0].Direction,
		From: Call{ID: "596359", Name: "Zell am See Postplatz", Departure: &Value{Planned: "2027-01-07T07:35:00+01:00"}},
		To:   Call{ID: "596082", Name: "Kaprun Ortsmitte", Arrival: &Value{Planned: "2027-01-07T07:58:00+01:00"}}}
	if len(c.Legs) != 1 || !reflect.DeepEqual(c.Legs[0], want) || !strings.HasPrefix(c.Legs[0].Direction, "Kitzsteinhorn") {
		t.Errorf("legs = %+v", c.Legs)
	}
	if f.sent["outDate"] != "20270107" || f.sent["outTime"] != "080000" || f.sent["outFrwd"] != false {
		t.Errorf("sent = %v", f.sent)
	}
}

func TestIntermediateStopsOnRequest(t *testing.T) {
	install(t, &timetable{body: recorded(t, "bus")})
	out := connections(t, `{"from":"596359","to":"596082","arrive_by":"2027-01-07T08:00:00+01:00","include_stops":true}`)
	stops := out.Connections[0].Legs[0].Stops
	if len(stops) < 3 || stops[0].Arrival.Planned != "2027-01-07T07:23:00+01:00" || stops[0].Departure.Planned != "2027-01-07T07:23:00+01:00" || stops[0].Name == "" {
		t.Errorf("stops = %+v", stops)
	}
}

func TestLiveDataStandsNextToThePlan(t *testing.T) {
	f := &timetable{body: recorded(t, "train")}
	install(t, f)
	out := connections(t, `{"from":"1290401","to":"8100002"}`)
	if len(out.Connections) != 3 {
		t.Fatalf("answer = %+v", out)
	}
	late := out.Connections[1]
	if late.Departure != (Value{"2026-12-24T13:28:00+01:00", "2026-12-24T13:38:00+01:00"}) || late.Arrival != (Value{"2026-12-24T15:53:00+01:00", "2026-12-24T15:53:00+01:00"}) {
		t.Errorf("late train = %+v", late)
	}
	if p := out.Connections[0].Legs[0].From.Platform; p == nil || *p != (Value{"7A-B", "4A-B"}) {
		t.Errorf("changed platform = %+v", p)
	}
	// Changing trains within a station is no leg of its own.
	change := out.Connections[2]
	if change.Changes != 1 || len(change.Legs) != 2 || change.Legs[1].Line != "WB 732" || change.Legs[1].Mode != "train" {
		t.Errorf("connection with a change = %+v", change)
	}
	// Without a time it asks for now, in Austrian time.
	if f.sent["outDate"] != "20261224" || f.sent["outTime"] != "132000" || f.sent["outFrwd"] != true {
		t.Errorf("sent = %v", f.sent)
	}
}

func TestCancelledAndMissedLegs(t *testing.T) {
	// Made up from the recorded train: no real one was cancelled that day.
	body := strings.Replace(recorded(t, "train"), `"dProgType":"PROGNOSED"`, `"dCncl":true,"dProgType":"PROGNOSED"`, 2)
	i := strings.LastIndex(body, `"isRchbl":true`)
	body = body[:i] + `"isRchbl":false` + body[i+len(`"isRchbl":true`):]
	install(t, &timetable{body: body})
	out := connections(t, `{"from":"1290401","to":"8100002"}`)
	if len(out.Connections) != 3 {
		t.Fatalf("answer = %+v", out)
	}
	if c := out.Connections[0]; !c.Cancelled || !c.Legs[0].Cancelled || !c.Legs[0].From.Cancelled {
		t.Errorf("cancelled = %+v", c)
	}
	if c := out.Connections[2]; c.Cancelled || c.Legs[0].Missed || !c.Legs[1].Missed {
		t.Errorf("missed = %+v", c)
	}
}

func TestArrivalAfterMidnight(t *testing.T) {
	install(t, &timetable{body: recorded(t, "midnight")})
	out := connections(t, `{"from":"1290401","to":"8100002","depart_after":"2027-01-07T22:30"}`)
	if c := out.Connections[0]; c.Departure.Planned != "2027-01-07T22:44:00+01:00" || c.Arrival.Planned != "2027-01-08T01:49:00+01:00" {
		t.Errorf("connection = %+v", c)
	}
}

// A date that isn't covered, no connection, and a source that is down are
// three different answers.
func TestNothingToShow(t *testing.T) {
	ask := `{"from":"596359","to":"596082","arrive_by":"2027-01-07T08:00:00+01:00"}`
	install(t, &timetable{body: recorded(t, "none")})
	if r := call(t, "search_connections", ask); r.IsError || string(r.Structured) != `{"connections":[],"status":"no_connection"}` && string(r.Structured) != `{"status":"no_connection","connections":[]}` {
		t.Errorf("no connection = %+v %s", r, r.Structured)
	}
	install(t, &timetable{body: recorded(t, "outside")})
	r := call(t, "search_connections", ask)
	var out map[string]any
	_ = json.Unmarshal(r.Structured, &out)
	want := map[string]any{"status": "outside_timetable", "timetable": map[string]any{"first_day": "2026-10-22", "last_day": "2027-12-11"}}
	if r.IsError || !reflect.DeepEqual(out, want) {
		t.Errorf("outside the timetable = %+v", r)
	}
	// Connections that all miss the asked time are none.
	install(t, &timetable{body: recorded(t, "bus")})
	if out := connections(t, `{"from":"596359","to":"596082","arrive_by":"2027-01-07T06:00:00+01:00"}`); out.Status != "no_connection" || len(out.Connections) != 0 {
		t.Errorf("too late = %+v", out)
	}
}

func TestErrorsStartWithACode(t *testing.T) {
	service := func(code string) string { return `{"err":"OK","svcResL":[{"err":"` + code + `"}]}` }
	for name, c := range map[string]struct {
		f    timetable
		want string
	}{
		"unknown stop":   {timetable{body: recorded(t, "unknown")}, "unknown_stop: "},
		"same stop":      {timetable{body: recorded(t, "same")}, "same_stop: "},
		"outage":         {timetable{status: 503}, "source_unavailable: the ÖBB timetable answered HTTP 503"},
		"internal error": {timetable{body: service("H9240")}, "source_unavailable: the ÖBB timetable failed with H9240"},
		"refused client": {timetable{body: `{"err":"AUTH"}`}, "source_unavailable: the ÖBB timetable failed with AUTH"},
		"maintenance":    {timetable{body: "<html>"}, "source_unavailable: the ÖBB timetable's answer was not readable"},
		"empty":          {timetable{body: `{"err":"OK"}`}, "source_unavailable: the ÖBB timetable's answer was not readable"},
		"odd code":       {timetable{body: service("no <code>")}, "source_unavailable: the ÖBB timetable's answer was not readable"},
		"bad reference": {timetable{body: `{"err":"OK","svcResL":[{"err":"OK","res":{"outConL":[{"date":"20270107","dep":{"dTimeS":"070000"},"arr":{"aTimeS":"073000"},"secL":[{"type":"JNY","jny":{"prodX":9}}]}]}}]}`},
			"source_unavailable: the ÖBB timetable's answer was not readable"},
	} {
		t.Run(name, func(t *testing.T) {
			install(t, &c.f)
			if r := call(t, "search_connections", `{"from":"596359","to":"596082"}`); !r.IsError || !strings.HasPrefix(r.Text, c.want) {
				t.Errorf("answer = %+v", r)
			}
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		install(t, &timetable{})
		endpoint = "http://127.0.0.1:1"
		if r := call(t, "search_stops", `{"query":"x"}`); !r.IsError || r.Text != "source_unavailable: the ÖBB timetable could not be reached" {
			t.Errorf("answer = %+v", r)
		}
	})
}

func TestBadInputAsksNothing(t *testing.T) {
	f := &timetable{}
	install(t, f)
	for input, want := range map[string]string{
		`{"from":"Zell am See","to":"596082"}`:                                                             "stop IDs",
		`{"from":"596359","to":"596082@X=1"}`:                                                              "stop IDs",
		`{"from":"596359","to":"596082","arrive_by":"tomorrow"}`:                                           "arrive_by must be a time",
		`{"from":"596359","to":"596082","depart_after":"2027-01-07"}`:                                      "depart_after must be a time",
		`{"from":"596359","to":"596082","arrive_by":"2027-01-07T08:00","depart_after":"2027-01-07T07:00"}`: "not both",
		`{"from":"596359","to":"596082","max_results":7}`:                                                  "1 to 6",
	} {
		if r := call(t, "search_connections", input); !r.IsError || !strings.Contains(r.Text, want) {
			t.Errorf("%s = %+v", input, r)
		}
	}
	if r := call(t, "search_stops", `{"query":" ? "}`); !r.IsError || !strings.Contains(r.Text, "must not be empty") {
		t.Errorf("empty query = %+v", r)
	}
	if f.calls != 0 {
		t.Errorf("%d requests were sent", f.calls)
	}
}

func TestTimesWithoutLiveOffset(t *testing.T) {
	for _, c := range []struct {
		clock  string
		offset *int
		want   string
	}{
		{"073000", nil, "2026-07-01T07:30:00+02:00"}, // Austrian summer time.
		{"073000", new(int), "2026-07-01T07:30:00Z"},
		{"01002300", nil, "2026-07-02T00:23:00+02:00"},
	} {
		got, err := at("20260701", c.clock, c.offset)
		if err != nil || got.Format(time.RFC3339) != c.want {
			t.Errorf("at(%s) = %s %v", c.clock, got, err)
		}
	}
	for _, bad := range []string{"73000", "996100", "x1073000"} {
		if _, err := at("20260701", bad, nil); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}
