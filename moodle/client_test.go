package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Token-bearing Moodle requests do not follow a redirect to another site:
// Go would resend the POST body (with the token) on a 307.
func TestNoRedirectToOtherSite(t *testing.T) {
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		leaked = strings.Contains(string(body), "tok")
		writeJSON(w, 200, map[string]any{})
	}))
	defer other.Close()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer site.Close()
	var out any
	if err := newSite(site.URL, "tok").call(context.Background(), "core_webservice_get_site_info", nil, &out); err == nil || !strings.Contains(err.Error(), "refused redirect") {
		t.Fatalf("err = %v", err)
	}
	if leaked {
		t.Fatal("token sent to another site")
	}
}

// The token travels in the body, never in the URL or in error text.
func TestCallErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("wstoken") {
			t.Error("token in the URL")
		}
		_ = r.ParseForm()
		switch r.PostForm.Get("wstoken") {
		case "html":
			_, _ = w.Write([]byte("<html>login</html>"))
		case "down":
			http.Error(w, "maintenance", http.StatusServiceUnavailable)
		default:
			writeJSON(w, 200, map[string]any{"exception": "moodle_exception", "errorcode": "invalidtoken", "message": "Invalid token"})
		}
	}))
	defer srv.Close()
	var out any
	for token, want := range map[string]string{"bad": "moodle invalidtoken: Invalid token", "html": "not JSON", "down": "HTTP 503: maintenance"} {
		err := newSite(srv.URL, token).call(context.Background(), "core_webservice_get_site_info", nil, &out)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "wstoken") {
			t.Errorf("%s: err = %v", token, err)
		}
	}
}
