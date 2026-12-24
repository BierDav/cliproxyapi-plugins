package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/BierDav/cliproxyapi-plugins/framework"
	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	endpoint      = "https://mapstools.googleapis.com/v1:searchText"
	routeEndpoint = "https://mapstools.googleapis.com/v1:computeRoutes"
	maxQuery      = 1000
	// More stops between the first and the last point are billed at a higher
	// rate with a smaller free amount.
	maxPoints = 12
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

// RouteInput is the compute_route request.
type RouteInput struct {
	Points []Location `json:"points" jsonschema:"where the route starts, passes (in this order) and ends: 2 to 12 points, with coordinates from search_places"`
	Travel string     `json:"travel,omitempty" jsonschema:"drive (default) or walk"`
	Shape  bool       `json:"shape,omitempty" jsonschema:"only for drawing the route on a map: answer with JSON that has its line along the streets as an encoded polyline"`
}

// walkWarning is what Google wants shown with every walking route.
const walkWarning = "Walking routes are in beta and might sometimes be missing clear sidewalks or pedestrian paths."

// RouteOutput is a route along the streets, without live traffic.
type RouteOutput struct {
	DistanceMeters  int    `json:"distance_meters"`
	DurationSeconds int    `json:"duration_seconds"`
	Travel          string `json:"travel"`
	Attribution     string `json:"attribution"`
	Title           string `json:"title"`
	URL             string `json:"url"`
	Warning         string `json:"warning,omitempty"`
	Polyline        string `json:"polyline,omitempty"`
}

func newServer(key string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: serverName, Title: "Google Maps", Version: pluginVersion}, nil)
	openWorld := true
	mcp.AddTool(srv, &mcp.Tool{
		Name: "search_places",
		Description: "Ask Google Maps about places: find up to 5 of them, what is nearby, addresses, opening hours, phone numbers, ratings. " +
			"Read-only; it opens nothing and starts no navigation, and it knows no distances or travel times: compute_route does. " +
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
	mcp.AddTool(srv, &mcp.Tool{
		Name: "compute_route",
		Description: "Ask Google Maps how far it is and how long it takes along the streets, by car or on foot, through 2 to 12 points in order. " +
			"Read-only; it opens nothing and starts no navigation, and the time doesn't count live traffic. " +
			"Show its source directly after the answer, as a link labelled Google Maps, and its warning when it has one. When it fails, tell the user why instead of guessing.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &openWorld},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in RouteInput) (*mcp.CallToolResult, RouteOutput, error) {
		out, err := route(ctx, key, in)
		if err != nil {
			return nil, RouteOutput{}, err
		}
		if in.Shape {
			return nil, out, nil // The SDK writes the output as JSON text too.
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out.text()}}}, out, nil
	})
	return srv
}

func (o RouteOutput) text() string {
	by := "by car"
	if o.Travel == "walk" {
		by = "on foot"
	}
	text := fmt.Sprintf("%.1f km, %d min %s, without live traffic", float64(o.DistanceMeters)/1000, (o.DurationSeconds+30)/60, by)
	if o.Warning != "" {
		text += "\n\nWarning: " + o.Warning
	}
	return text + fmt.Sprintf("\n\nSource (%s): %s: %s", o.Attribution, o.Title, o.URL)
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
	body, err := post(ctx, key, endpoint, request)
	if err != nil {
		return SearchOutput{}, err
	}
	return parse(body)
}

func route(ctx context.Context, key string, in RouteInput) (RouteOutput, error) {
	modes := map[string]string{"": "DRIVE", "drive": "DRIVE", "walk": "WALK"}
	mode, known := modes[in.Travel]
	switch {
	case key == "":
		return RouteOutput{}, errors.New("Google Maps is not set up: the maps plugin has no api_key")
	case !known:
		return RouteOutput{}, errors.New("travel must be drive or walk")
	case len(in.Points) < 2 || len(in.Points) > maxPoints:
		return RouteOutput{}, fmt.Errorf("points must be 2 to %d", maxPoints)
	}
	waypoints := make([]any, len(in.Points))
	for i, p := range in.Points {
		if p.Latitude < -90 || p.Latitude > 90 || p.Longitude < -180 || p.Longitude > 180 {
			return RouteOutput{}, errors.New("latitude or longitude is out of range")
		}
		waypoints[i] = map[string]any{"latLng": p}
	}
	last := len(waypoints) - 1
	// Live traffic would be billed at a higher rate too, so callers can't ask for it.
	request := map[string]any{"origin": waypoints[0], "destination": waypoints[last], "travelMode": mode, "includePolyline": in.Shape}
	if last > 1 {
		request["intermediateWaypoints"] = waypoints[1:last]
	}
	body, err := post(ctx, key, routeEndpoint, request)
	if err != nil {
		return RouteOutput{}, err
	}
	var res struct {
		Routes []struct {
			DistanceMeters int    `json:"distanceMeters"`
			Duration       string `json:"duration"`
			Polyline       string `json:"encodedPolyline"`
			Attribution    struct {
				Title string `json:"title"`
				URL   string `json:"url"`
			} `json:"attribution"`
		} `json:"routes"`
	}
	if json.Unmarshal(body, &res) != nil {
		return RouteOutput{}, errors.New("Google returned an unreadable answer")
	}
	if len(res.Routes) == 0 {
		return RouteOutput{}, errors.New("Google Maps found no route between these points")
	}
	r := res.Routes[0]
	took, err := time.ParseDuration(r.Duration)
	if err != nil || r.Attribution.URL == "" {
		return RouteOutput{}, errors.New("Google returned an unreadable answer")
	}
	out := RouteOutput{DistanceMeters: r.DistanceMeters, DurationSeconds: int(took.Seconds()), Travel: "drive",
		Attribution: "Google Maps", Title: r.Attribution.Title, URL: r.Attribution.URL, Polyline: r.Polyline}
	if mode == "WALK" {
		out.Travel, out.Warning = "walk", walkWarning
	}
	return out, nil
}

// post sends request to Google and returns its answer.
func post(ctx context.Context, key, url string, request any) ([]byte, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	res, err := host().Do(ctx, mcpserver.CallbackID(ctx), framework.HTTPRequest{
		Method: http.MethodPost, URL: url, Body: body,
		Headers: http.Header{"X-Goog-Api-Key": {key}, "Content-Type": {"application/json"}},
	})
	if err != nil {
		return nil, errors.New("Google could not be reached")
	}
	if res.StatusCode == http.StatusTooManyRequests {
		return nil, errors.New("the Google Maps limit is used up for now; a daily one resets at midnight Pacific time")
	}
	if res.StatusCode != http.StatusOK {
		return nil, statusError(res.StatusCode, res.Body)
	}
	return res.Body, nil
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
