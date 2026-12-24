package gws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Endpoints are the Google API base URLs. Tests point them at fake servers.
type Endpoints struct {
	// Gmail is the users/me base, for example https://gmail.googleapis.com/gmail/v1/users/me.
	Gmail    string
	Calendar string
	People   string
	Tasks    string
	Token    string
}

// DefaultEndpoints are Google's production endpoints.
func DefaultEndpoints() Endpoints {
	return Endpoints{
		Gmail:    "https://gmail.googleapis.com/gmail/v1/users/me",
		Calendar: "https://www.googleapis.com/calendar/v3",
		People:   "https://people.googleapis.com/v1",
		Tasks:    "https://tasks.googleapis.com/tasks/v1",
		Token:    "https://oauth2.googleapis.com/token",
	}
}

const (
	maxResponseBytes = 64 << 20
	// tokenEarlyRefresh renews a cached access token this long before expiry.
	tokenEarlyRefresh = 2 * time.Minute
)

// apiError is a non-2xx answer from a Google API.
type apiError struct {
	Status  int
	Message string
	// Reasons are the error reasons Google reported (errors[].reason,
	// details[].reason, or the OAuth error code).
	Reasons []string
	Body    []byte
}

func (e *apiError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
}

func (e *apiError) hasReason(reason string) bool {
	for _, r := range e.Reasons {
		if r == reason {
			return true
		}
	}
	return false
}

func newAPIError(status int, body []byte) *apiError {
	e := &apiError{Status: status, Body: body}
	var doc struct {
		Error json.RawMessage `json:"error"`
		Desc  string          `json:"error_description"`
	}
	if json.Unmarshal(body, &doc) == nil && len(doc.Error) > 0 {
		var obj struct {
			Message string `json:"message"`
			Status  string `json:"status"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
			Details []struct {
				Reason string `json:"reason"`
			} `json:"details"`
		}
		var code string
		if json.Unmarshal(doc.Error, &obj) == nil {
			e.Message = obj.Message
			if e.Message == "" {
				e.Message = obj.Status
			}
			for _, r := range obj.Errors {
				e.Reasons = append(e.Reasons, r.Reason)
			}
			for _, r := range obj.Details {
				e.Reasons = append(e.Reasons, r.Reason)
			}
		} else if json.Unmarshal(doc.Error, &code) == nil {
			e.Message = strings.TrimSpace(code + " " + doc.Desc)
			e.Reasons = append(e.Reasons, code)
		}
	}
	if e.Message == "" {
		e.Message = strings.TrimSpace(string(body))
		if len(e.Message) > 300 {
			e.Message = e.Message[:300]
		}
	}
	return e
}

// statusOf returns the HTTP status of an API error, or 0.
func statusOf(err error) int {
	var e *apiError
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

var quotaMarkers = []string{"dailylimitexceeded", "quotaexceeded", "ratelimitexceeded", "userratelimitexceeded", "usagelimits", "quota", "rate limit"}

func isQuotaError(err error) bool {
	var e *apiError
	if !errors.As(err, &e) {
		return false
	}
	text := strings.ToLower(e.Message + " " + string(e.Body) + " " + strings.Join(e.Reasons, " "))
	for _, m := range quotaMarkers {
		if strings.Contains(text, m) {
			return true
		}
	}
	return false
}

// retryable reports a transient failure that is safe to retry for reads.
func retryable(err error) bool {
	var e *apiError
	if errors.As(err, &e) {
		return e.Status == http.StatusTooManyRequests || e.Status >= 500 || isQuotaError(err)
	}
	return err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !isUserError(err)
}

// retryDelay is the backoff before retry attempt n (0-based); tests set it
// to zero.
var retryDelay = func(attempt int) time.Duration { return time.Second << attempt }

// tokenCache keeps access tokens per refresh token.
type tokenCache struct {
	mu     sync.Mutex
	tokens map[string]cachedToken
	now    func() time.Time
}

type cachedToken struct {
	token  string
	expiry time.Time
}

func newTokenCache() *tokenCache {
	return &tokenCache{tokens: map[string]cachedToken{}, now: time.Now}
}

// client calls Google APIs for one tool call.
type client struct {
	hc     *http.Client
	ep     Endpoints
	creds  Credentials
	tokens *tokenCache
}

// RefreshError is a refresh token Google refused.
type RefreshError struct{ Err error }

func (e *RefreshError) Error() string {
	return "Google refused the account's refresh token (" + e.Err.Error() + "); link the Google account again from the dashboard"
}
func (e *RefreshError) Unwrap() error { return e.Err }

// AccessToken exchanges a refresh token for an access token. The plugin uses
// it to check a credential.
func AccessToken(ctx context.Context, hc *http.Client, tokenURL string, creds Credentials) (string, time.Duration, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {creds.RefreshToken},
		"client_id":     {creds.ClientID},
		"client_secret": {creds.ClientSecret},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := send(hc, req, &out); err != nil {
		if e := (*apiError)(nil); errors.As(err, &e) && (e.Status == http.StatusBadRequest || e.Status == http.StatusUnauthorized) {
			return "", 0, &RefreshError{Err: err}
		}
		return "", 0, fmt.Errorf("google token refresh failed: %w", err)
	}
	if out.AccessToken == "" {
		return "", 0, errors.New("google token refresh failed: no access token in response")
	}
	if out.ExpiresIn <= 0 {
		out.ExpiresIn = 3600
	}
	return out.AccessToken, time.Duration(out.ExpiresIn) * time.Second, nil
}

func (c *client) token(ctx context.Context) (string, error) {
	tc := c.tokens
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if t, ok := tc.tokens[c.creds.RefreshToken]; ok && tc.now().Before(t.expiry.Add(-tokenEarlyRefresh)) {
		return t.token, nil
	}
	token, lifetime, err := AccessToken(ctx, c.hc, c.ep.Token, c.creds)
	if err != nil {
		return "", err
	}
	tc.tokens[c.creds.RefreshToken] = cachedToken{token: token, expiry: tc.now().Add(lifetime)}
	return token, nil
}

func (c *client) dropToken(token string) {
	c.tokens.mu.Lock()
	defer c.tokens.mu.Unlock()
	if t, ok := c.tokens.tokens[c.creds.RefreshToken]; ok && t.token == token {
		delete(c.tokens.tokens, c.creds.RefreshToken)
	}
}

// send performs req and decodes a 2xx JSON answer into out (nil: discard).
func send(hc *http.Client, req *http.Request, out any) error {
	resp, err := hc.Do(req)
	if err != nil {
		return cleanURLError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if len(body) > maxResponseBytes {
		return fmt.Errorf("response larger than %d bytes", maxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return newAPIError(resp.StatusCode, body)
	}
	if out == nil || len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// cleanURLError drops query strings from transport errors.
func cleanURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if u, errParse := url.Parse(urlErr.URL); errParse == nil {
			u.RawQuery, u.Fragment, u.User = "", "", nil
			return fmt.Errorf("%s %s: %w", urlErr.Op, u.String(), urlErr.Err)
		}
	}
	return err
}

// do sends a JSON request with the account's bearer token. A 401 drops the
// cached token and retries once with a fresh one.
func (c *client) do(ctx context.Context, method, rawURL string, body, out any) error {
	var data []byte
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
	}
	for attempt := 0; ; attempt++ {
		token, err := c.token(ctx)
		if err != nil {
			return err
		}
		var reader io.Reader
		if data != nil {
			reader = bytes.NewReader(data)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
		if err != nil {
			return err
		}
		if data != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		err = send(c.hc, req, out)
		if attempt == 0 && statusOf(err) == http.StatusUnauthorized {
			c.dropToken(token)
			continue
		}
		return err
	}
}

func (c *client) get(ctx context.Context, rawURL string, out any) error {
	return c.do(ctx, http.MethodGet, rawURL, nil, out)
}

// getRetry is get with up to three retries of transient failures.
func (c *client) getRetry(ctx context.Context, rawURL string, out any) error {
	var err error
	for attempt := 0; ; attempt++ {
		if err = c.get(ctx, rawURL, out); err == nil || !retryable(err) || attempt == 3 {
			return err
		}
		if !sleepCtx(ctx, retryDelay(attempt)) {
			return err
		}
	}
}

// sleepCtx waits for d and reports false when ctx ends first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func buildURL(base, path string, query url.Values) string {
	u := strings.TrimRight(base, "/") + "/" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return u
}

func (c *client) gmail(path string, query url.Values) string {
	return buildURL(c.ep.Gmail, path, query)
}
func (c *client) calendar(path string, query url.Values) string {
	return buildURL(c.ep.Calendar, path, query)
}
func (c *client) people(path string, query url.Values) string {
	return buildURL(c.ep.People, path, query)
}

func (c *client) tasks(path string, query url.Values) string {
	return buildURL(c.ep.Tasks, path, query)
}

func seg(s string) string { return url.PathEscape(s) }

// parallel runs fn for 0..n-1 with at most limit at a time.
func parallel(n, limit int, fn func(i int)) {
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			fn(i)
		}(i)
	}
	wg.Wait()
}
