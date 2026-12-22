package librarymcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"encoding/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type fakeBackend struct {
	items   map[string]Item
	content string
	sha256  string
	name    string
	size    int64
	lastQ   Query
	failErr error
}

func (f *fakeBackend) Describe(context.Context) SourceInfo {
	return SourceInfo{Kind: "fake", CanDownload: true}
}

func (f *fakeBackend) Search(_ context.Context, q Query) (*SearchPage, error) {
	f.lastQ = q
	if f.failErr != nil {
		return nil, f.failErr
	}
	page := &SearchPage{Page: q.Page, HasMore: true}
	for _, it := range f.items {
		it.Description = "long text"
		page.Items = append(page.Items, it)
	}
	return page, nil
}

func (f *fakeBackend) Get(_ context.Context, id string) (*Item, error) {
	it, ok := f.items[id]
	if !ok {
		return nil, ErrNotFound
	}
	return &it, nil
}

func (f *fakeBackend) Open(_ context.Context, id string) (*File, error) {
	if _, ok := f.items[id]; !ok {
		return nil, ErrNotFound
	}
	size := f.size
	if size == 0 {
		size = -1
	}
	return &File{Body: io.NopCloser(strings.NewReader(f.content)), Name: f.name, Size: size, SHA256: f.sha256}, nil
}

func connect(t *testing.T, sources []Source, opts Options) *mcp.ClientSession {
	t.Helper()
	srv, err := NewServer(sources, opts)
	if err != nil {
		t.Fatal(err)
	}
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func call[T any](t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (T, *mcp.CallToolResult) {
	t.Helper()
	var out T
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		return out, res
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out, res
}

func errorText(res *mcp.CallToolResult) string {
	if res == nil || !res.IsError || len(res.Content) == 0 {
		return ""
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); ok {
		return tc.Text
	}
	return ""
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestSearchPrefixesIDsNormalizesFiltersAndReportsPerSourceErrors(t *testing.T) {
	good := &fakeBackend{items: map[string]Item{"1": {ID: "1", Title: "T"}}}
	bad := &fakeBackend{failErr: errors.New("down")}
	cs := connect(t, []Source{{Name: "a", Backend: good}, {Name: "b", Backend: bad}}, Options{DownloadDir: t.TempDir()})

	out, res := call[SearchOutput](t, cs, "library_search", map[string]any{
		"query": " t ", "formats": []string{".PDF"}, "languages": []string{"de", "French"}, "page_size": 500,
	})
	if res.IsError {
		t.Fatal(errorText(res))
	}
	if len(out.Items) != 1 || out.Items[0].ID != "a:1" || out.Items[0].Source != "a" || out.Items[0].Description != "" {
		t.Fatalf("items = %+v", out.Items)
	}
	if out.Sources[1].Error != "down" || !out.Sources[0].HasMore {
		t.Fatalf("sources = %+v", out.Sources)
	}
	q := good.lastQ
	if q.Text != "t" || q.Formats[0] != "pdf" || q.Languages[0] != "german" || q.Languages[1] != "french" || q.PageSize != maxPageSize || q.Page != 1 {
		t.Fatalf("query = %+v", q)
	}

	_, res = call[SearchOutput](t, cs, "library_search", map[string]any{"query": "t", "sources": []string{"b"}})
	if !strings.Contains(errorText(res), "down") {
		t.Fatalf("all-failed search: %q", errorText(res))
	}
	_, res = call[SearchOutput](t, cs, "library_search", map[string]any{"query": "t", "sources": []string{"zzz"}})
	if !strings.Contains(errorText(res), "unknown source") {
		t.Fatalf("unknown source: %q", errorText(res))
	}
}

func TestGetResolvesIDs(t *testing.T) {
	fb := &fakeBackend{items: map[string]Item{"x:y": {ID: "x:y", Title: "T"}}}
	cs := connect(t, []Source{{Name: "src", Backend: fb}}, Options{DownloadDir: t.TempDir()})
	item, res := call[Item](t, cs, "library_get", map[string]any{"id": "src:x:y"})
	if res.IsError || item.ID != "src:x:y" || item.Source != "src" {
		t.Fatalf("item = %+v err %q", item, errorText(res))
	}
	for _, id := range []string{"nope", "other:1", "src:"} {
		if _, res = call[Item](t, cs, "library_get", map[string]any{"id": id}); !res.IsError {
			t.Errorf("id %q accepted", id)
		}
	}
}

func TestDownloadSavesVerifiesAndNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	content := "book bytes"
	fb := &fakeBackend{
		items:   map[string]Item{"1": {ID: "1", Title: "T"}},
		content: content, sha256: digest(content), name: "../../Evil: Name?.epub", size: int64(len(content)),
	}
	cs := connect(t, []Source{{Name: "s", Backend: fb}}, Options{DownloadDir: dir})

	out, res := call[DownloadOutput](t, cs, "library_download", map[string]any{"id": "s:1"})
	if res.IsError {
		t.Fatal(errorText(res))
	}
	if filepath.Dir(out.Path) != dir || out.Filename != "_.._Evil_ Name_.epub" || !out.Verified || out.SHA256 != digest(content) {
		t.Fatalf("out = %+v", out)
	}
	if data, _ := os.ReadFile(out.Path); string(data) != content {
		t.Fatalf("saved %q", data)
	}

	again, res := call[DownloadOutput](t, cs, "library_download", map[string]any{"id": "s:1", "filename": "../../x.epub", "inline": true})
	if res.IsError {
		t.Fatal(errorText(res))
	}
	if filepath.Dir(again.Path) != dir || again.Filename != "_.._x.epub" || !again.Inline {
		t.Fatalf("again = %+v", again)
	}
	third, _ := call[DownloadOutput](t, cs, "library_download", map[string]any{"id": "s:1", "filename": "_.._x"})
	if third.Filename != "_.._x (2).epub" {
		t.Fatalf("third = %+v", third)
	}
	var embedded *mcp.EmbeddedResource
	for _, c := range res.Content {
		if e, ok := c.(*mcp.EmbeddedResource); ok {
			embedded = e
		}
	}
	if embedded == nil || string(embedded.Resource.Blob) != content {
		t.Fatalf("inline content missing: %+v", res.Content)
	}
}

func TestDownloadRejectsChecksumMismatchAndOversizeAndCleansUp(t *testing.T) {
	dir := t.TempDir()
	fb := &fakeBackend{items: map[string]Item{"1": {ID: "1", Title: "T", Format: "pdf"}}, content: "abc", sha256: digest("other")}
	cs := connect(t, []Source{{Name: "s", Backend: fb}}, Options{DownloadDir: dir, MaxDownloadBytes: 2})

	_, res := call[DownloadOutput](t, cs, "library_download", map[string]any{"id": "s:1"})
	if !strings.Contains(errorText(res), "limit") {
		t.Fatalf("oversize: %q", errorText(res))
	}
	cs = connect(t, []Source{{Name: "s", Backend: fb}}, Options{DownloadDir: dir})
	_, res = call[DownloadOutput](t, cs, "library_download", map[string]any{"id": "s:1"})
	if !strings.Contains(errorText(res), "checksum mismatch") {
		t.Fatalf("mismatch: %q", errorText(res))
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("partial files left: %v", entries)
	}
}

func TestDownloadDerivesNameFromMetadata(t *testing.T) {
	dir := t.TempDir()
	fb := &fakeBackend{items: map[string]Item{"1": {ID: "1", Title: "Title", Authors: []string{"Ann"}, Year: 1999, Format: "pdf"}}, content: "abc"}
	cs := connect(t, []Source{{Name: "s", Backend: fb}}, Options{DownloadDir: dir})
	out, res := call[DownloadOutput](t, cs, "library_download", map[string]any{"id": "s:1"})
	if res.IsError || out.Filename != "Title - Ann (1999).pdf" || out.MediaType != "application/pdf" || out.Verified {
		t.Fatalf("out = %+v err %q", out, errorText(res))
	}
}

func TestSanitizeFilenameBoundsLength(t *testing.T) {
	long := strings.Repeat("ä", 200) + ".epub"
	got := sanitizeFilename(long)
	if len(got) > maxFilenameBytes || !strings.HasSuffix(got, ".epub") || !strings.HasPrefix(got, "ä") {
		t.Fatalf("got %q (%d bytes)", got, len(got))
	}
	if sanitizeFilename("..") != "" || sanitizeFilename(" . ") != "" {
		t.Fatal("dot names not rejected")
	}
}

func TestNewServerValidatesSources(t *testing.T) {
	fb := &fakeBackend{}
	cases := [][]Source{nil, {{Name: "a:b", Backend: fb}}, {{Name: "a", Backend: fb}, {Name: "a", Backend: fb}}, {{Name: "a"}}}
	for _, sources := range cases {
		if _, err := NewServer(sources, Options{DownloadDir: "x"}); err == nil {
			t.Errorf("accepted %+v", sources)
		}
	}
	if _, err := NewServer([]Source{{Name: "a", Backend: fb}}, Options{}); err == nil {
		t.Error("accepted empty download dir")
	}
}
