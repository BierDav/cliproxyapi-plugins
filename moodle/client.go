package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// maxResponseBytes caps a response body read from Moodle.
	maxResponseBytes = 16 << 20
	// maxErrorText caps Moodle error text quoted in tool errors.
	maxErrorText = 300
	// requestTimeout bounds one Moodle request, as Moodle-MCP did (40 s).
	requestTimeout = 40 * time.Second
)

// site is the web service API of one Moodle site with a token.
type site struct {
	url    string // without trailing slash
	token  string
	client *http.Client
}

func newSite(siteURL, token string) *site {
	return &site{url: strings.TrimRight(siteURL, "/"), token: token, client: httpClient}
}

// moodleError is a Moodle web service exception.
type moodleError struct {
	Code    string
	Message string
}

func (e *moodleError) Error() string {
	return "moodle " + e.Code + ": " + shorten(e.Message, maxErrorText)
}

// httpError is a non-2xx answer from Moodle.
type httpError struct {
	Status int
	Body   []byte
}

func (e *httpError) Error() string {
	text := shorten(strings.TrimSpace(cleanText(string(e.Body), maxErrorText)), maxErrorText)
	if text == "" {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, text)
}

// call calls a web service function. The token travels in the POST body,
// never in the URL, so it cannot leak into error text or logs.
func (s *site) call(ctx context.Context, function string, params url.Values, out any) error {
	endpoint := s.url + "/webservice/rest/server.php?" +
		url.Values{"moodlewsrestformat": {"json"}, "wsfunction": {function}}.Encode()
	form := url.Values{}
	for k, v := range params {
		form[k] = v
	}
	form.Set("wstoken", s.token)
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("%s: build request: %w", function, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	body, err := s.do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", function, err)
	}
	body = []byte(strings.TrimSpace(string(body)))
	if len(body) == 0 {
		return nil
	}
	if body[0] == '{' {
		var exc struct {
			Exception string `json:"exception"`
			ErrorCode string `json:"errorcode"`
			Message   string `json:"message"`
		}
		if json.Unmarshal(body, &exc) == nil && (exc.Exception != "" || exc.ErrorCode != "") {
			return fmt.Errorf("%s: %w", function, &moodleError{Code: exc.ErrorCode, Message: exc.Message})
		}
	}
	if !json.Valid(body) {
		return fmt.Errorf("%s: the answer is not JSON, possibly a login page or a firewall", function)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%s: decode response: %w", function, err)
	}
	return nil
}

// do sends req and returns the body of a 2xx answer.
func (s *site) do(req *http.Request) ([]byte, error) {
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, cleanURLError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if len(body) > maxResponseBytes {
		return nil, fmt.Errorf("response larger than %d bytes", maxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &httpError{Status: resp.StatusCode, Body: body[:min(len(body), 4096)]}
	}
	return body, nil
}

// normalizeSite turns a Moodle address into an https origin and path
// without trailing slash.
func normalizeSite(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.Scheme != "https" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("the Moodle address must be an https URL")
	}
	return raw, nil
}

// sameSiteClient returns a copy of client that refuses redirects to another
// host or from https to http. Go resends a POST body on 307 and 308
// redirects, and Moodle requests carry the token in the body.
func sameSiteClient(client *http.Client) *http.Client {
	c := *client
	next := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		first := via[0].URL
		if req.URL.Host != first.Host || (first.Scheme == "https" && req.URL.Scheme != "https") {
			return fmt.Errorf("refused redirect to another site (%s)", req.URL.Host)
		}
		if next != nil {
			return next(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &c
}

// cleanURLError drops the query string from a *url.Error so tokens passed in
// URLs never reach error text.
func cleanURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		u, errParse := url.Parse(urlErr.URL)
		if errParse == nil {
			u.RawQuery = ""
			u.Fragment = ""
			u.User = nil
			return fmt.Errorf("%s %s: %w", urlErr.Op, u.String(), urlErr.Err)
		}
		return fmt.Errorf("%s: %w", urlErr.Op, urlErr.Err)
	}
	return err
}

// shorten cuts s to at most n runes.
func shorten(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// cleanText makes untrusted text safe to return: valid UTF-8, no control
// characters, runs of white space collapsed to one space, at most n runes.
func cleanText(s string, n int) string {
	s = strings.ToValidUTF8(s, "")
	var b strings.Builder
	b.Grow(min(len(s), n*4))
	space := false
	count := 0
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '\u200b' || r == '\u200c' || r == '\u034f' || r == '\ufeff' {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			if count >= n {
				break
			}
			b.WriteByte(' ')
			count++
		}
		space = false
		if count >= n {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}
