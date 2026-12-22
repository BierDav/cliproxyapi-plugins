package zlibrary

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BierDav/cliproxyapi-plugins/library/librarymcp"
)

const fileBody = "%PDF-1.4 fake book content"

func digests() (string, string) {
	s := sha256.Sum256([]byte(fileBody))
	m := md5.Sum([]byte(fileBody))
	return hex.EncodeToString(s[:]), hex.EncodeToString(m[:])
}

// fakeEAPI serves the EAPI endpoints the backend uses. cdn is the host the
// download link points at.
type fakeEAPI struct {
	t          *testing.T
	cdnURL     string
	logins     atomic.Int32
	validKey   atomic.Value // string
	lastSearch atomic.Value // url.Values encoded
}

func (f *fakeEAPI) handler() http.Handler {
	sha, sum5 := digests()
	mux := http.NewServeMux()
	mux.HandleFunc("/eapi/book/search", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("source") != "android" {
			_, _ = io.WriteString(w, `{"success":0,"error":"bad client"}`)
			return
		}
		_ = r.ParseForm()
		f.lastSearch.Store(r.PostForm.Encode())
		_, _ = io.WriteString(w, `{"success":1,"books":[{"id":42,"hash":"abc123","title":"A Book","author":"Ann Author, Bob Writer","year":"2001","language":"English","pages":120,"filesize":26,"extension":"PDF","identifier":"9780000000000","edition":null,"publisher":null}],
			"pagination":{"limit":1,"current":1,"before":false,"next":2,"total_items":3,"total_pages":3}}`)
	})
	mux.HandleFunc("/eapi/book/42/abc123", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"success":1,"book":{"id":42,"hash":"abc123","title":"A Book","author":"Ann Author","year":2001,"extension":"pdf","filesize":26,
			"md5":"`+sum5+`","sha256":"`+sha+`","description":"<p>First&nbsp;line.</p><p>Second <b>line</b>.</p>"}}`)
	})
	mux.HandleFunc("/eapi/book/1/ffffff", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"success":0,"error":"Invalid hash"}`)
	})
	mux.HandleFunc("/eapi/user/login", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("email") != "me@example.com" || r.PostForm.Get("password") != "pw" {
			_, _ = io.WriteString(w, `{"success":0,"error":"Incorrect email or password"}`)
			return
		}
		n := f.logins.Add(1)
		key := "key" + string(rune('0'+n))
		f.validKey.Store(key)
		_, _ = io.WriteString(w, `{"success":1,"user":{"id":7,"remix_userkey":"`+key+`"}}`)
	})
	authed := func(r *http.Request) bool {
		id, errID := r.Cookie("remix_userid")
		key, errKey := r.Cookie("remix_userkey")
		want, _ := f.validKey.Load().(string)
		return errID == nil && errKey == nil && id.Value == "7" && key.Value == want
	}
	mux.HandleFunc("/eapi/user/profile", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			_, _ = io.WriteString(w, `{"success":0,"error":"Please login"}`)
			return
		}
		_, _ = io.WriteString(w, `{"success":1,"user":{"downloads_today":2,"downloads_limit":"10"}}`)
	})
	mux.HandleFunc("/eapi/book/42/abc123/file", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			_, _ = io.WriteString(w, `{"success":0,"error":"Please login"}`)
			return
		}
		_, _ = io.WriteString(w, `{"success":1,"file":{"description":"A Book","author":"Ann Author","extension":"pdf","allowDownload":true,"downloadLink":"`+f.cdnURL+`/dl/signed"}}`)
	})
	return mux
}

func newFake(t *testing.T) (*fakeEAPI, *httptest.Server) {
	t.Helper()
	f := &fakeEAPI{t: t}
	f.validKey.Store("")
	f.cdnURL = "https://cdn.example"
	api := httptest.NewServer(f.handler())
	t.Cleanup(api.Close)
	return f, api
}

func TestSearchMapsQueryAndResults(t *testing.T) {
	f, api := newFake(t)
	b, err := New(Config{BaseURLs: []string{api.URL}})
	if err != nil {
		t.Fatal(err)
	}
	page, err := b.Search(context.Background(), librarymcp.Query{
		Text: "a book", Formats: []string{"pdf"}, Languages: []string{"english"},
		YearFrom: 1990, YearTo: 2005, ExactMatch: true, Page: 1, PageSize: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := f.lastSearch.Load().(string)
	for _, want := range []string{"message=a+book", "extensions%5B%5D=pdf", "languages%5B%5D=english", "yearFrom=1990", "yearTo=2005", "exact=1", "limit=1", "page=1"} {
		if !strings.Contains(got, want) {
			t.Errorf("search form %q lacks %q", got, want)
		}
	}
	if len(page.Items) != 1 || !page.HasMore || page.TotalItems != 3 {
		t.Fatalf("page = %+v", page)
	}
	it := page.Items[0]
	if it.ID != "42:abc123" || it.Year != 2001 || it.Format != "pdf" || it.Language != "english" ||
		len(it.Authors) != 2 || it.Authors[1] != "Bob Writer" || it.Identifiers["isbn"] != "9780000000000" {
		t.Fatalf("item = %+v", it)
	}
}

func TestGetReturnsPlainDescriptionAndNotFound(t *testing.T) {
	_, api := newFake(t)
	b, _ := New(Config{BaseURLs: []string{api.URL}})
	item, err := b.Get(context.Background(), "42:abc123")
	if err != nil {
		t.Fatal(err)
	}
	if item.Description != "First line.\n\nSecond line." {
		t.Fatalf("description = %q", item.Description)
	}
	if item.Identifiers["sha256"] == "" {
		t.Fatal("missing sha256 identifier")
	}
	if _, err = b.Get(context.Background(), "1:ffffff"); !errors.Is(err, librarymcp.ErrNotFound) {
		t.Fatalf("err = %v, want not found", err)
	}
	if _, err = b.Get(context.Background(), "../etc:x"); err == nil {
		t.Fatal("accepted malformed ID")
	}
}

func TestLocateSignsInWithoutLeakingSession(t *testing.T) {
	f, api := newFake(t)
	b, _ := New(Config{BaseURLs: []string{api.URL}, Email: "me@example.com", Password: "pw"})
	file, err := b.Locate(context.Background(), "42:abc123")
	if err != nil {
		t.Fatal(err)
	}
	sha, sum5 := digests()
	if file.URL != "https://cdn.example/dl/signed" || file.Item.Identifiers["sha256"] != sha || file.Item.Identifiers["md5"] != sum5 || file.Item.SizeBytes != 26 {
		t.Fatalf("file = %+v", file)
	}
	if file.Item.Title != "A Book" || file.Item.Authors[0] != "Ann Author" || file.Item.Format != "pdf" {
		t.Fatalf("item = %+v", file.Item)
	}
	if file.Headers["Cookie"] != "" || file.Headers["User-Agent"] == "" {
		t.Fatalf("headers for the download host = %v", file.Headers)
	}
	if f.logins.Load() != 1 {
		t.Fatalf("logins = %d", f.logins.Load())
	}

	// A file on the origin itself needs the session.
	f.cdnURL = ""
	if file, err = b.Locate(context.Background(), "42:abc123"); err != nil {
		t.Fatal(err)
	}
	if file.URL != api.URL+"/dl/signed" || file.Headers["Cookie"] != "remix_userid=7; remix_userkey=key1" {
		t.Fatalf("file on the origin = %+v", file)
	}
}

func TestLocateSignsInAgainWhenSessionExpires(t *testing.T) {
	f, api := newFake(t)
	b, _ := New(Config{BaseURLs: []string{api.URL}, Email: "me@example.com", Password: "pw"})
	info := b.Describe(context.Background())
	if !info.CanDownload || info.Account == nil || info.Account.DownloadsLimit != 10 {
		t.Fatalf("info = %+v", info)
	}
	f.validKey.Store("rotated-elsewhere")
	if _, err := b.Locate(context.Background(), "42:abc123"); err != nil {
		t.Fatal(err)
	}
	if f.logins.Load() != 2 {
		t.Fatalf("logins = %d, want 2", f.logins.Load())
	}
}

func TestLocateWithoutCredentialsAndWithWrongPassword(t *testing.T) {
	_, api := newFake(t)
	b, _ := New(Config{BaseURLs: []string{api.URL}})
	if _, err := b.Locate(context.Background(), "42:abc123"); !errors.Is(err, librarymcp.ErrAuthRequired) {
		t.Fatalf("err = %v", err)
	}
	if info := b.Describe(context.Background()); info.CanDownload || info.Problem == "" {
		t.Fatalf("info = %+v", info)
	}
	b, _ = New(Config{BaseURLs: []string{api.URL}, Email: "me@example.com", Password: "wrong"})
	if _, err := b.Locate(context.Background(), "42:abc123"); !errors.Is(err, librarymcp.ErrAuthRequired) {
		t.Fatalf("err = %v", err)
	}
}

func TestFailsOverFromOriginsThatDoNotServeTheAPI(t *testing.T) {
	_, api := newFake(t)
	var wallHits atomic.Int32
	wall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wallHits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "<html>checking your browser</html>")
	}))
	defer wall.Close()
	b, _ := New(Config{BaseURLs: []string{wall.URL, "http://127.0.0.1:1", api.URL}})
	for i := 0; i < 2; i++ {
		if _, err := b.Search(context.Background(), librarymcp.Query{Text: "x", Page: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if wallHits.Load() != 1 {
		t.Fatalf("wall hit %d times, want 1 (sticky failover)", wallHits.Load())
	}
}

func TestNewValidatesConfig(t *testing.T) {
	for _, cfg := range []Config{
		{BaseURLs: []string{"ftp://x"}},
		{UserID: "1"},
		{Email: "a@b"},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("New(%+v) accepted invalid config", cfg)
		}
	}
}
