// Package zlibrary is a librarymcp backend for Z-Library's JSON API ("EAPI",
// the API of its mobile apps). Searching and metadata work anonymously;
// downloads need an account, either as a remix_userid/remix_userkey session
// or as email and password.
//
// Z-Library changes domains often and fronts some of them with an anti-bot
// wall that answers with an HTML page instead of JSON. The backend tries the
// configured base URLs in order and sticks with the first one that answers
// with JSON. It does not try to pass anti-bot challenges.
package zlibrary

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"encoding/json"
	"github.com/BierDav/cliproxyapi-plugins/library/librarymcp"
)

// DefaultBaseURLs are tried in order when Config.BaseURLs is empty.
var DefaultBaseURLs = []string{"https://z-library.sk", "https://z-library.ec", "https://z-lib.gd"}

// Formats are the file formats the EAPI accepts as extension filters.
var Formats = []string{"pdf", "epub", "mobi", "azw3", "azw", "fb2", "djvu", "txt", "rtf", "lit", "cbz"}

const (
	defaultUserAgent = "Mozilla/5.0 (compatible; library-mcp/1)"
	// Connection setup timeouts only. Once a server answers, requests are
	// bound by the caller's context alone (see AGENTS.md).
	dialTimeout      = 10 * time.Second
	handshakeTimeout = 10 * time.Second
	maxJSONBytes     = 8 << 20
)

// Config configures the backend.
type Config struct {
	// BaseURLs are the Z-Library origins to use, in order of preference.
	BaseURLs []string
	// UserID and UserKey are an existing session (the remix_userid and
	// remix_userkey cookies). They take precedence over Email and Password.
	UserID  string
	UserKey string
	// Email and Password sign in when no session is configured.
	Email    string
	Password string
	// UserAgent overrides the User-Agent header.
	UserAgent string
	// HTTPClient overrides the HTTP client (tests).
	HTTPClient *http.Client
}

// Backend implements librarymcp.Backend.
type Backend struct {
	bases     []*url.URL
	client    *http.Client
	userAgent string
	email     string
	password  string

	mu         sync.Mutex
	active     int // index into bases of the last origin that answered
	userID     string
	userKey    string
	fromLogin  bool
	loginError string
}

// New validates cfg and returns a backend.
func New(cfg Config) (*Backend, error) {
	raw := cfg.BaseURLs
	if len(raw) == 0 {
		raw = DefaultBaseURLs
	}
	b := &Backend{
		client:    cfg.HTTPClient,
		userAgent: cfg.UserAgent,
		email:     strings.TrimSpace(cfg.Email),
		password:  cfg.Password,
		userID:    strings.TrimSpace(cfg.UserID),
		userKey:   strings.TrimSpace(cfg.UserKey),
	}
	for _, r := range raw {
		u, err := url.Parse(strings.TrimRight(strings.TrimSpace(r), "/"))
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return nil, fmt.Errorf("zlibrary: invalid base URL %q", r)
		}
		b.bases = append(b.bases, u)
	}
	if (b.userID == "") != (b.userKey == "") {
		return nil, errors.New("zlibrary: user-id and user-key must be set together")
	}
	if (b.email == "") != (b.password == "") {
		return nil, errors.New("zlibrary: email and password must be set together")
	}
	if b.client == nil {
		b.client = &http.Client{Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout: handshakeTimeout,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        16,
			IdleConnTimeout:     90 * time.Second,
		}}
	}
	if b.userAgent == "" {
		b.userAgent = defaultUserAgent
	}
	return b, nil
}

// envelope is the common EAPI response frame.
type envelope struct {
	Success flexInt `json:"success"`
	Error   string  `json:"error"`
}

type book struct {
	ID          flexString `json:"id"`
	Hash        string     `json:"hash"`
	Title       string     `json:"title"`
	Author      string     `json:"author"`
	Volume      string     `json:"volume"`
	Year        flexInt    `json:"year"`
	Edition     string     `json:"edition"`
	Publisher   string     `json:"publisher"`
	Identifier  string     `json:"identifier"`
	Language    string     `json:"language"`
	Pages       flexInt    `json:"pages"`
	Series      string     `json:"series"`
	Cover       string     `json:"cover"`
	Filesize    flexInt    `json:"filesize"`
	Extension   string     `json:"extension"`
	MD5         string     `json:"md5"`
	SHA256      string     `json:"sha256"`
	Href        string     `json:"href"`
	Description string     `json:"description"`
}

type pagination struct {
	Current    flexInt `json:"current"`
	TotalItems flexInt `json:"total_items"`
	TotalPages flexInt `json:"total_pages"`
}

// Describe implements librarymcp.Backend.
func (b *Backend) Describe(ctx context.Context) librarymcp.SourceInfo {
	info := librarymcp.SourceInfo{
		Kind:        "zlibrary",
		Description: "Z-Library: books and articles in many languages. Search is anonymous; downloads need an account and count against its daily limit.",
		Formats:     Formats,
		Filters:     []string{"formats", "languages", "year_from", "year_to", "exact_match"},
	}
	if !b.hasCredentials() {
		info.Problem = "no account configured; search works, downloads do not"
		return info
	}
	var resp struct {
		envelope
		User struct {
			DownloadsToday flexInt `json:"downloads_today"`
			DownloadsLimit flexInt `json:"downloads_limit"`
		} `json:"user"`
	}
	if err := b.authedJSON(ctx, http.MethodGet, "/eapi/user/profile", nil, &resp); err != nil {
		info.Problem = err.Error()
		info.Account = &librarymcp.AccountInfo{}
		return info
	}
	info.CanDownload = true
	info.Account = &librarymcp.AccountInfo{
		SignedIn:       true,
		DownloadsToday: int(resp.User.DownloadsToday),
		DownloadsLimit: int(resp.User.DownloadsLimit),
	}
	return info
}

// Search implements librarymcp.Backend.
func (b *Backend) Search(ctx context.Context, q librarymcp.Query) (*librarymcp.SearchPage, error) {
	form := url.Values{}
	form.Set("message", q.Text)
	form.Set("page", strconv.Itoa(max(q.Page, 1)))
	if q.PageSize > 0 {
		form.Set("limit", strconv.Itoa(q.PageSize))
	}
	if q.ExactMatch {
		form.Set("exact", "1")
	}
	if q.YearFrom > 0 {
		form.Set("yearFrom", strconv.Itoa(q.YearFrom))
	}
	if q.YearTo > 0 {
		form.Set("yearTo", strconv.Itoa(q.YearTo))
	}
	for _, l := range q.Languages {
		form.Add("languages[]", l)
	}
	for _, f := range q.Formats {
		form.Add("extensions[]", f)
	}
	var resp struct {
		envelope
		Books      []book     `json:"books"`
		Pagination pagination `json:"pagination"`
	}
	if err := b.doJSON(ctx, http.MethodPost, "/eapi/book/search", form, false, &resp); err != nil {
		return nil, err
	}
	page := &librarymcp.SearchPage{
		Items:      make([]librarymcp.Item, 0, len(resp.Books)),
		Page:       max(int(resp.Pagination.Current), max(q.Page, 1)),
		TotalItems: int(resp.Pagination.TotalItems),
		TotalPages: int(resp.Pagination.TotalPages),
	}
	page.HasMore = page.Page < page.TotalPages
	for _, bk := range resp.Books {
		page.Items = append(page.Items, b.toItem(bk, false))
	}
	return page, nil
}

// Get implements librarymcp.Backend.
func (b *Backend) Get(ctx context.Context, id string) (*librarymcp.Item, error) {
	bk, err := b.book(ctx, id)
	if err != nil {
		return nil, err
	}
	item := b.toItem(*bk, true)
	return &item, nil
}

func (b *Backend) book(ctx context.Context, id string) (*book, error) {
	bookID, hash, err := parseID(id)
	if err != nil {
		return nil, err
	}
	var resp struct {
		envelope
		Book book `json:"book"`
	}
	if err = b.doJSON(ctx, http.MethodGet, "/eapi/book/"+bookID+"/"+hash, nil, false, &resp); err != nil {
		return nil, err
	}
	if string(resp.Book.ID) == "" {
		return nil, librarymcp.ErrNotFound
	}
	return &resp.Book, nil
}

// Open implements librarymcp.Backend.
func (b *Backend) Open(ctx context.Context, id string) (*librarymcp.File, error) {
	if !b.hasCredentials() {
		return nil, fmt.Errorf("%w: configure a Z-Library session or email and password", librarymcp.ErrAuthRequired)
	}
	bk, err := b.book(ctx, id)
	if err != nil {
		return nil, err
	}
	bookID, hash, _ := parseID(id)
	var resp struct {
		envelope
		File struct {
			Description   string `json:"description"`
			Author        string `json:"author"`
			Extension     string `json:"extension"`
			AllowDownload *bool  `json:"allowDownload"`
			DownloadLink  string `json:"downloadLink"`
		} `json:"file"`
	}
	if err = b.authedJSON(ctx, http.MethodGet, "/eapi/book/"+bookID+"/"+hash+"/file", nil, &resp); err != nil {
		return nil, err
	}
	if resp.File.AllowDownload != nil && !*resp.File.AllowDownload {
		return nil, errors.New("the source does not allow downloading this item")
	}
	if resp.File.DownloadLink == "" {
		return nil, errors.New("the source returned no download link (daily limit reached?)")
	}
	link, err := b.base().Parse(resp.File.DownloadLink)
	if err != nil || (link.Scheme != "https" && link.Scheme != "http") {
		return nil, fmt.Errorf("the source returned an invalid download link")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", b.userAgent)
	// Send the session only to the configured origins, never to the CDN
	// hosts that signed download links usually point at.
	if b.isOrigin(link) {
		b.mu.Lock()
		userID, userKey := b.userID, b.userKey
		b.mu.Unlock()
		req.AddCookie(&http.Cookie{Name: "remix_userid", Value: userID})
		req.AddCookie(&http.Cookie{Name: "remix_userkey", Value: userKey})
	}
	res, err := b.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download: %w", err)
	}
	mediaType, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if res.StatusCode != http.StatusOK || mediaType == "text/html" || mediaType == "application/json" {
		snippet, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		_ = res.Body.Close()
		return nil, fmt.Errorf("download failed: HTTP %d %s: %s", res.StatusCode, mediaType, strings.TrimSpace(string(snippet)))
	}

	title := strings.TrimSpace(resp.File.Description)
	if title == "" {
		title = bk.Title
	}
	author := firstAuthor(resp.File.Author)
	if author == "" {
		author = firstAuthor(bk.Author)
	}
	ext := strings.ToLower(strings.TrimPrefix(firstNonEmpty(resp.File.Extension, bk.Extension), "."))
	name := title
	if author != "" {
		name += " - " + author
	}
	if bk.Year > 0 {
		name += fmt.Sprintf(" (%d)", int(bk.Year))
	}
	if ext != "" {
		name += "." + ext
	}
	size := res.ContentLength
	if size <= 0 {
		size = -1
	}
	return &librarymcp.File{
		Body:      res.Body,
		Name:      name,
		MediaType: mediaType,
		Size:      size,
		SHA256:    strings.ToLower(bk.SHA256),
		MD5:       strings.ToLower(bk.MD5),
	}, nil
}

func (b *Backend) toItem(bk book, full bool) librarymcp.Item {
	item := librarymcp.Item{
		ID:        string(bk.ID) + ":" + bk.Hash,
		Title:     strings.TrimSpace(bk.Title),
		Authors:   splitAuthors(bk.Author),
		Year:      int(bk.Year),
		Language:  strings.ToLower(strings.TrimSpace(bk.Language)),
		Publisher: strings.TrimSpace(bk.Publisher),
		Series:    strings.TrimSpace(bk.Series),
		Edition:   strings.TrimSpace(bk.Edition),
		Pages:     int(bk.Pages),
		Format:    strings.ToLower(bk.Extension),
		SizeBytes: int64(bk.Filesize),
		URL:       bk.Href,
		CoverURL:  bk.Cover,
	}
	if v := strings.TrimSpace(bk.Volume); v != "" && item.Series == "" {
		item.Series = "vol. " + v
	}
	ids := map[string]string{}
	if v := strings.TrimSpace(bk.Identifier); v != "" {
		ids["isbn"] = v
	}
	if full {
		if bk.MD5 != "" {
			ids["md5"] = strings.ToLower(bk.MD5)
		}
		if bk.SHA256 != "" {
			ids["sha256"] = strings.ToLower(bk.SHA256)
		}
		item.Description = librarymcp.HTMLToText(bk.Description)
	}
	if len(ids) > 0 {
		item.Identifiers = ids
	}
	return item
}

// authedJSON performs an authenticated EAPI call, signing in first when the
// backend uses email and password, and once more when the session expired.
func (b *Backend) authedJSON(ctx context.Context, method, path string, form url.Values, out any) error {
	if err := b.ensureSession(ctx); err != nil {
		return err
	}
	err := b.doJSON(ctx, method, path, form, true, out)
	if !errors.Is(err, librarymcp.ErrAuthRequired) || !b.canRelogin() {
		return err
	}
	b.mu.Lock()
	b.userID, b.userKey = "", ""
	b.mu.Unlock()
	if errLogin := b.ensureSession(ctx); errLogin != nil {
		return errLogin
	}
	return b.doJSON(ctx, method, path, form, true, out)
}

func (b *Backend) hasCredentials() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.userID != "" || b.email != ""
}

func (b *Backend) canRelogin() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.email != "" && b.fromLogin
}

func (b *Backend) ensureSession(ctx context.Context) error {
	b.mu.Lock()
	if b.userID != "" {
		b.mu.Unlock()
		return nil
	}
	email, password := b.email, b.password
	b.mu.Unlock()
	if email == "" {
		return fmt.Errorf("%w: configure a Z-Library session or email and password", librarymcp.ErrAuthRequired)
	}
	var resp struct {
		envelope
		User struct {
			ID      flexString `json:"id"`
			UserKey string     `json:"remix_userkey"`
		} `json:"user"`
	}
	form := url.Values{"email": {email}, "password": {password}}
	if err := b.doJSON(ctx, http.MethodPost, "/eapi/user/login", form, false, &resp); err != nil {
		if errors.Is(err, librarymcp.ErrAuthRequired) {
			return err
		}
		return fmt.Errorf("sign in: %w", err)
	}
	if resp.User.ID == "" || resp.User.UserKey == "" {
		return fmt.Errorf("%w: sign in returned no session", librarymcp.ErrAuthRequired)
	}
	b.mu.Lock()
	b.userID, b.userKey, b.fromLogin = string(resp.User.ID), resp.User.UserKey, true
	b.mu.Unlock()
	return nil
}

func (b *Backend) isOrigin(u *url.URL) bool {
	for _, base := range b.bases {
		if strings.EqualFold(base.Host, u.Host) && base.Scheme == u.Scheme {
			return true
		}
	}
	return false
}

func (b *Backend) base() *url.URL {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bases[b.active]
}

// errNotAPI marks a response from an origin that does not serve the EAPI
// (anti-bot page, parked domain, outage); the next origin is tried.
var errNotAPI = errors.New("origin did not answer with the JSON API")

// doJSON calls path on the active origin, failing over to the next origins
// when one is unreachable or does not answer with JSON.
func (b *Backend) doJSON(ctx context.Context, method, path string, form url.Values, authed bool, out any) error {
	b.mu.Lock()
	start := b.active
	userID, userKey := b.userID, b.userKey
	b.mu.Unlock()

	var errs []string
	for i := range b.bases {
		idx := (start + i) % len(b.bases)
		body, err := b.call(ctx, b.bases[idx], method, path, form, authed, userID, userKey)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errs = append(errs, b.bases[idx].Host+": "+err.Error())
			continue
		}
		b.mu.Lock()
		b.active = idx
		b.mu.Unlock()
		var env envelope
		if err = json.Unmarshal(body, &env); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		if env.Success != 1 {
			return apiError(env.Error)
		}
		if err = json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		return nil
	}
	return fmt.Errorf("no Z-Library origin reachable: %s", strings.Join(errs, "; "))
}

func (b *Backend) call(ctx context.Context, base *url.URL, method, path string, form url.Values, authed bool, userID, userKey string) ([]byte, error) {
	target := base.JoinPath(path).String()
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(form.Encode())
	} else if len(form) > 0 {
		target += "?" + form.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", b.userAgent)
	req.Header.Set("Accept", "application/json")
	// The EAPI rejects requests that do not identify as a mobile app client.
	req.Header.Set("source", "android")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if authed && userID != "" {
		req.AddCookie(&http.Cookie{Name: "remix_userid", Value: userID})
		req.AddCookie(&http.Cookie{Name: "remix_userkey", Value: userKey})
	}
	res, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxJSONBytes))
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(data))
	if !strings.HasPrefix(trimmed, "{") {
		return nil, fmt.Errorf("%w (HTTP %d)", errNotAPI, res.StatusCode)
	}
	return data, nil
}

func apiError(msg string) error {
	msg = strings.TrimSpace(msg)
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "login"), strings.Contains(lower, "incorrect email or password"):
		return fmt.Errorf("%w: %s", librarymcp.ErrAuthRequired, msg)
	case strings.Contains(lower, "invalid hash"), strings.Contains(lower, "not found"):
		return librarymcp.ErrNotFound
	case msg == "":
		return errors.New("the source reported an unspecified error")
	}
	return errors.New(msg)
}

// parseID splits a native ID "<book id>:<hash>".
func parseID(id string) (string, string, error) {
	bookID, hash, ok := strings.Cut(id, ":")
	if !ok || bookID == "" || hash == "" || !isAlnum(bookID) || !isAlnum(hash) {
		return "", "", fmt.Errorf("invalid Z-Library item ID %q", id)
	}
	return bookID, hash, nil
}

func isAlnum(s string) bool {
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}

func splitAuthors(s string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ';' || r == ',' }) {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func firstAuthor(s string) string {
	if authors := splitAuthors(s); len(authors) > 0 {
		return authors[0]
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// flexInt decodes a JSON number, numeric string, boolean or null.
type flexInt int64

func (f *flexInt) UnmarshalJSON(data []byte) error {
	s := strings.Trim(strings.TrimSpace(string(data)), `"`)
	switch s {
	case "", "null", "false":
		*f = 0
		return nil
	case "true":
		*f = 1
		return nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		*f = flexInt(n)
		return nil
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		*f = flexInt(v)
		return nil
	}
	*f = 0
	return nil
}

// flexString decodes a JSON string or number as a string.
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "null" {
		*f = ""
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var v string
		if err := json.Unmarshal(data, &v); err != nil {
			return err
		}
		*f = flexString(v)
		return nil
	}
	*f = flexString(s)
	return nil
}
