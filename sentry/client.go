package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	// maxResponseBytes caps a response body read from Sentry.
	maxResponseBytes = 32 << 20
	// maxErrorText caps Sentry error text quoted in tool errors.
	maxErrorText = 500
	// requestTimeout bounds one Sentry request.
	requestTimeout = 40 * time.Second

	saasURL = "https://sentry.io"
)

// client is the web API of one Sentry server with a token.
type client struct {
	base  string // origin, without trailing slash
	token string
}

// apiError is a non-2xx answer from Sentry.
type apiError struct {
	Status     int
	Detail     string
	RetryAfter string
}

func (e *apiError) Error() string {
	text := fmt.Sprintf("Sentry answered HTTP %d", e.Status)
	if e.Detail != "" {
		text += ": " + e.Detail
	}
	switch e.Status {
	case http.StatusUnauthorized:
		text += " (the account's token is invalid or was revoked; link the account again in the dashboard)"
	case http.StatusForbidden:
		text += " (the token's permissions or the account's role do not allow this; list_accounts shows the token's scopes)"
	case http.StatusTooManyRequests:
		if e.RetryAfter != "" {
			text += " (retry after " + e.RetryAfter + " s)"
		}
	}
	return text
}

// page is what a response says besides its body.
type page struct {
	// Next is the cursor of the next page, empty on the last one.
	Next string
	// URL is where the response came from, after redirects.
	URL *url.URL
}

// apiPath joins path segments below /api/0/, each escaped.
func apiPath(segments ...string) (string, error) {
	var b strings.Builder
	b.WriteString("/api/0/")
	for _, s := range segments {
		if s == "" || s == "." || s == ".." {
			return "", fmt.Errorf("invalid name or ID %q", s)
		}
		b.WriteString(url.PathEscape(s))
		b.WriteByte('/')
	}
	return b.String(), nil
}

// get reads the resource at segments into out.
func (c *client) get(ctx context.Context, out any, query url.Values, segments ...string) (page, error) {
	path, err := apiPath(segments...)
	if err != nil {
		return page{}, err
	}
	return c.send(ctx, http.MethodGet, path, query, nil, out)
}

// write sends body as JSON to the resource at segments.
func (c *client) write(ctx context.Context, method string, body, out any, segments ...string) error {
	path, err := apiPath(segments...)
	if err != nil {
		return err
	}
	_, err = c.send(ctx, method, path, nil, body, out)
	return err
}

func (c *client) send(ctx context.Context, method, path string, query url.Values, body, out any) (page, error) {
	target := c.base + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return page{}, err
		}
		reader = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return page{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return page{}, fmt.Errorf("cannot reach Sentry: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return page{}, fmt.Errorf("read Sentry's answer: %w", err)
	}
	if len(data) > maxResponseBytes {
		return page{}, fmt.Errorf("Sentry's answer is larger than %d MB; narrow the request", maxResponseBytes>>20)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return page{}, &apiError{Status: resp.StatusCode, Detail: errorDetail(data), RetryAfter: clip(resp.Header.Get("Retry-After"), 20)}
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if !json.Valid(data) {
			return page{}, errors.New("the answer is not JSON; is this the address of a Sentry server?")
		}
		if err := json.Unmarshal(data, out); err != nil {
			return page{}, fmt.Errorf("unexpected answer from Sentry: %w", err)
		}
	}
	return page{Next: nextCursor(resp.Header.Get("Link")), URL: resp.Request.URL}, nil
}

// errorDetail returns the message of an error body: {"detail": "..."},
// {"detail": {"message": "..."}} or field errors, as compact JSON.
func errorDetail(body []byte) string {
	var doc struct {
		Detail json.RawMessage `json:"detail"`
	}
	if json.Unmarshal(body, &doc) == nil && len(doc.Detail) > 0 {
		var text string
		if json.Unmarshal(doc.Detail, &text) == nil {
			return clip(text, maxErrorText)
		}
		var nested struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(doc.Detail, &nested) == nil && nested.Message != "" {
			return clip(nested.Message, maxErrorText)
		}
		return clip(string(doc.Detail), maxErrorText)
	}
	if json.Valid(body) {
		return clip(string(body), maxErrorText)
	}
	return "" // an HTML error page says nothing useful
}

var linkPattern = regexp.MustCompile(`<[^>]*>([^<]*)`)
var linkParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

// nextCursor reads the next page's cursor from a Link header. Sentry always
// sends one and marks with results="false" that the page would be empty.
func nextCursor(header string) string {
	for _, link := range linkPattern.FindAllStringSubmatch(header, -1) {
		params := map[string]string{}
		for _, p := range linkParam.FindAllStringSubmatch(link[1], -1) {
			params[p[1]] = p[2]
		}
		if params["rel"] == "next" && params["results"] == "true" {
			return params["cursor"]
		}
	}
	return ""
}

// normalizeSite turns an address, or any link copied from Sentry, into the
// server's origin. http is only used when it is written out, for servers
// without TLS. Every sentry.io address becomes https://sentry.io, which
// forwards organization requests to the organization's region.
func normalizeSite(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errors.New("the Sentry address must be a URL such as https://sentry.example.com")
	}
	if isSaaS(u.Hostname()) {
		return saasURL, nil
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), nil
}

func isSaaS(hostname string) bool {
	hostname = strings.ToLower(hostname)
	return hostname == "sentry.io" || strings.HasSuffix(hostname, ".sentry.io")
}

// sameHostClient returns a copy of c that refuses redirects to another host
// or from https to http, so the token stays with the linked server.
func sameHostClient(c *http.Client) *http.Client {
	out := *c
	out.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		first := via[0].URL
		if req.URL.Host != first.Host || (first.Scheme == "https" && req.URL.Scheme != "https") {
			return fmt.Errorf("refused a redirect to another host (%s)", req.URL.Host)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &out
}

// clip makes text one line of valid UTF-8 with at most n runes.
func clip(s string, n int) string {
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "")), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
