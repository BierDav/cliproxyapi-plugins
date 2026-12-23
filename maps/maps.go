package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	endpoint = "https://mapstools.googleapis.com/v1:searchText"
	maxQuery = 1000
)

// SearchInput is the search_places request.
type SearchInput struct {
	Query     string   `json:"query" jsonschema:"what to find or know, with the town unless coordinates are given, e.g. 'Lentos Kunstmuseum Linz opening hours'"`
	Latitude  *float64 `json:"latitude,omitempty" jsonschema:"where to search around; give both coordinates or neither"`
	Longitude *float64 `json:"longitude,omitempty" jsonschema:"where to search around; give both coordinates or neither"`
	Language  string   `json:"language,omitempty" jsonschema:"language of the answer, e.g. de; English by default"`
}

// Source is a place on Google Maps that the answer rests on.
type Source struct {
	Title    string    `json:"title"`
	URL      string    `json:"url"`
	PlaceID  string    `json:"place_id,omitempty"`
	Location *Location `json:"location,omitempty"`
}

// Location is where a place is, for showing it on a map.
type Location struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

// SearchOutput is an answer with the sources that must be shown with it. A
// citation such as [0] in Answer is the index of its source.
type SearchOutput struct {
	Answer      string   `json:"answer"`
	Attribution string   `json:"attribution"`
	Sources     []Source `json:"sources"`
}

func newServer(key string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: serverName, Title: "Google Maps", Version: pluginVersion}, nil)
	openWorld := true
	mcp.AddTool(srv, &mcp.Tool{
		Name: "search_places",
		Description: "Ask Google Maps about places: find up to 5 of them, what is nearby, addresses, opening hours, phone numbers, ratings. " +
			"Read-only; it opens nothing and starts no navigation, and it knows no distances, routes, traffic or driving times. " +
			"Show the sources directly after the answer, as links labelled Google Maps. " +
			"When it fails, tell the user why instead of guessing.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &openWorld},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in SearchInput) (*mcp.CallToolResult, SearchOutput, error) {
		out, err := search(ctx, key, in)
		if err != nil {
			return nil, SearchOutput{}, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out.text()}}}, out, nil
	})
	return srv
}

func (o SearchOutput) text() string {
	var b strings.Builder
	b.WriteString(o.Answer + "\n\nSources (" + o.Attribution + "):")
	for i, s := range o.Sources {
		fmt.Fprintf(&b, "\n- [%d] %s: %s", i, s.Title, s.URL)
		if s.Location != nil {
			fmt.Fprintf(&b, " (at %v, %v)", s.Location.Latitude, s.Location.Longitude)
		}
	}
	return b.String()
}

func search(ctx context.Context, key string, in SearchInput) (SearchOutput, error) {
	query := strings.TrimSpace(in.Query)
	switch {
	case key == "":
		return SearchOutput{}, errors.New("Google Maps is not set up: the maps plugin has no api_key")
	case query == "":
		return SearchOutput{}, errors.New("query must not be empty")
	case len(query) > maxQuery:
		return SearchOutput{}, fmt.Errorf("query must be at most %d bytes", maxQuery)
	case (in.Latitude == nil) != (in.Longitude == nil):
		return SearchOutput{}, errors.New("give both latitude and longitude, or neither")
	case in.Latitude != nil && (*in.Latitude < -90 || *in.Latitude > 90 || *in.Longitude < -180 || *in.Longitude > 180):
		return SearchOutput{}, errors.New("latitude or longitude is out of range")
	}
	// Extended details and more than 5 places would be billed at a higher
	// rate with a smaller free amount, so callers can't ask for them.
	request := map[string]any{"textQuery": query, "pageSize": 5}
	if in.Language != "" {
		request["languageCode"] = in.Language
	}
	if in.Latitude != nil {
		request["locationBias"] = map[string]any{"circle": map[string]any{
			"center": map[string]float64{"latitude": *in.Latitude, "longitude": *in.Longitude}}}
	}
	body, err := json.Marshal(request)
	if err != nil {
		return SearchOutput{}, err
	}
	res, err := host().Do(ctx, mcpserver.CallbackID(ctx), framework.HTTPRequest{
		Method: http.MethodPost, URL: endpoint, Body: body,
		Headers: http.Header{"X-Goog-Api-Key": {key}, "Content-Type": {"application/json"}},
	})
	if err != nil {
		return SearchOutput{}, errors.New("Google could not be reached")
	}
	if res.StatusCode == http.StatusTooManyRequests {
		return SearchOutput{}, errors.New("the Google Maps limit is used up for now; a daily one resets at midnight Pacific time")
	}
	if res.StatusCode != http.StatusOK {
		return SearchOutput{}, statusError(res.StatusCode, res.Body)
	}
	return parse(res.Body)
}

var reasonPattern = regexp.MustCompile(`^[A-Z_]{1,64}$`)

// statusError names the problem by Google's reason code, such as
// API_KEY_INVALID or BILLING_DISABLED. Google's message is left out because it
// can hold project details.
func statusError(status int, body []byte) error {
	var res struct {
		Error struct {
			Details []struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &res)
	for _, d := range res.Error.Details {
		if reasonPattern.MatchString(d.Reason) {
			return fmt.Errorf("Google Maps refused the request (HTTP %d, %s)", status, d.Reason)
		}
	}
	return fmt.Errorf("Google Maps refused the request (HTTP %d)", status)
}

// parse reads the answer. Google requires its sources to be shown, so an
// answer without them is an error.
func parse(body []byte) (SearchOutput, error) {
	var res struct {
		Summary string `json:"summary"`
		Places  []struct {
			ID       string    `json:"id"`
			Location *Location `json:"location"`
			Links    struct {
				Place string `json:"placeUrl"`
			} `json:"googleMapsLinks"`
			Attribution struct {
				Title string `json:"title"`
				URL   string `json:"url"`
			} `json:"attribution"`
		} `json:"places"`
	}
	if json.Unmarshal(body, &res) != nil {
		return SearchOutput{}, errors.New("Google returned an unreadable answer")
	}
	out := SearchOutput{Answer: strings.TrimSpace(res.Summary), Attribution: "Google Maps"}
	for _, p := range res.Places {
		s := Source{Title: p.Attribution.Title, URL: p.Links.Place, PlaceID: p.ID, Location: p.Location}
		if s.URL == "" {
			s.URL = p.Attribution.URL
		}
		if s.Title == "" {
			s.Title = "Google Maps"
		}
		out.Sources = append(out.Sources, s)
	}
	if out.Answer == "" || len(out.Sources) == 0 {
		return SearchOutput{}, errors.New("Google Maps returned no result for this question")
	}
	return out, nil
}
