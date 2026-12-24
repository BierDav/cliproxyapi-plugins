package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"
	_ "time/tzdata" // The host image may lack zoneinfo.
)

// The client of ÖBB's timetable interface: HAFAS "mgate", the one ÖBB's Scotty
// app uses. ÖBB doesn't document it; the public-transport/hafas-client project
// describes it, and the client identification below is the one published there.

// endpoint is a variable for the tests.
var endpoint = "https://fahrplan.oebb.at/bin/mgate.exe"

const (
	requestTimeout = 25 * time.Second
	maxAnswerBytes = 8 << 20
)

var httpClient = &http.Client{}

var vienna = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Vienna")
	if err != nil {
		panic(err)
	}
	return loc
}()

// Error codes that start a tool's error text, so that a script can tell the
// causes apart.
const (
	codeUnavailable = "source_unavailable"
	codeUnknownStop = "unknown_stop"
	codeSameStop    = "same_stop"
)

// hafasError is an error code of the timetable server.
type hafasError struct {
	Code string
	// Text is the server's German text for users.
	Text string
}

func (e *hafasError) Error() string {
	return fmt.Sprintf("%s: the ÖBB timetable failed with %s", codeUnavailable, e.Code)
}

var codePattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,32}$`)

// ask calls one method of the interface and decodes its result into out.
func ask(ctx context.Context, method string, request, out any) error {
	body, err := json.Marshal(map[string]any{
		"id": "1", "ver": "1.45", "lang": "deu", "formatted": false,
		"auth":    map[string]string{"type": "AID", "aid": "OWDL4fE4ixNiPBBm"},
		"client":  map[string]string{"type": "IPH", "id": "OEBB", "v": "6030600", "name": "oebbPROD-ADHOC"},
		"svcReqL": []any{map[string]any{"meth": method, "req": request}},
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%s: the ÖBB timetable did not answer in time", codeUnavailable)
		}
		return fmt.Errorf("%s: the ÖBB timetable could not be reached", codeUnavailable)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: the ÖBB timetable answered HTTP %d", codeUnavailable, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes+1))
	if err != nil {
		return fmt.Errorf("%s: the ÖBB timetable's answer broke off", codeUnavailable)
	}
	unreadable := fmt.Errorf("%s: the ÖBB timetable's answer was not readable", codeUnavailable)
	var answer struct {
		Err      string `json:"err"`
		Services []struct {
			Err    string          `json:"err"`
			Text   string          `json:"errTxtOut"`
			Result json.RawMessage `json:"res"`
		} `json:"svcResL"`
	}
	if len(raw) > maxAnswerBytes || json.Unmarshal(raw, &answer) != nil {
		return unreadable
	}
	code, text := answer.Err, ""
	if code == "OK" && len(answer.Services) > 0 {
		code, text = answer.Services[0].Err, answer.Services[0].Text
	}
	if code != "OK" && codePattern.MatchString(code) {
		return &hafasError{Code: code, Text: text}
	}
	if code != "OK" || len(answer.Services) == 0 || json.Unmarshal(answer.Services[0].Result, out) != nil {
		return unreadable
	}
	return nil
}

// location is a stop, as search results and the locations of a trip have it.
type location struct {
	Name  string `json:"name"`
	ID    string `json:"extId"`
	Class int    `json:"pCls"`
	Coord *struct {
		X int `json:"x"`
		Y int `json:"y"`
	} `json:"crd"`
}

// product is a line.
type product struct {
	Name  string `json:"name"`
	Class int    `json:"cls"`
}

type platform struct {
	Text string `json:"txt"`
}

// trip is a TripSearch result. Its parts refer to the lists in Common.
type trip struct {
	Common struct {
		Locations []location `json:"locL"`
		Products  []product  `json:"prodL"`
	} `json:"common"`
	Connections []struct {
		Date      string    `json:"date"`
		Changes   int       `json:"chg"`
		Departure stopTime  `json:"dep"`
		Arrival   stopTime  `json:"arr"`
		Sections  []section `json:"secL"`
	} `json:"outConL"`
}

// section is one part of a connection: a ride (JNY), a walk (WALK, TRSF) or
// something rarer.
type section struct {
	Type      string   `json:"type"`
	Departure stopTime `json:"dep"`
	Arrival   stopTime `json:"arr"`
	Journey   *struct {
		Product   int        `json:"prodX"`
		Direction string     `json:"dirTxt"`
		Reachable *bool      `json:"isRchbl"`
		Cancelled bool       `json:"isCncl"`
		Stops     []stopTime `json:"stopL"`
	} `json:"jny"`
}

// stopTime is a stop with its times: S is the timetable, R is live.
type stopTime struct {
	Location int `json:"locX"`

	Departure          string    `json:"dTimeS"`
	DepartureLive      string    `json:"dTimeR"`
	DepartureOffset    *int      `json:"dTZOffset"`
	DeparturePlatform  *platform `json:"dPltfS"`
	DeparturePlatformR *platform `json:"dPltfR"`
	DepartureCancelled bool      `json:"dCncl"`

	Arrival          string    `json:"aTimeS"`
	ArrivalLive      string    `json:"aTimeR"`
	ArrivalOffset    *int      `json:"aTZOffset"`
	ArrivalPlatform  *platform `json:"aPltfS"`
	ArrivalPlatformR *platform `json:"aPltfR"`
	ArrivalCancelled bool      `json:"aCncl"`
}

// at reads a time of the connection that starts on date (YYYYMMDD): HHMMSS,
// after midnight with the number of days in front (01002300).
func at(date, clock string, offset *int) (time.Time, error) {
	if clock == "" {
		return time.Time{}, nil
	}
	if len(clock) < 6 {
		return time.Time{}, fmt.Errorf("invalid time %q", clock)
	}
	days, split := 0, len(clock)-6
	if split > 0 {
		var err error
		if days, err = strconv.Atoi(clock[:split]); err != nil {
			return time.Time{}, err
		}
	}
	zone := vienna
	if offset != nil {
		zone = time.FixedZone("", *offset*60)
	}
	t, err := time.ParseInLocation("20060102150405", date+clock[split:], zone)
	if err != nil {
		return time.Time{}, err
	}
	return t.AddDate(0, 0, days), nil
}
