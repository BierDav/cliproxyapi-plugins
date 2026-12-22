package librarymcp

import (
	"context"
	"errors"
	"strings"
	"testing"

	"encoding/json"

	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type fakeBackend struct {
	items   map[string]Item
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

func (f *fakeBackend) Locate(_ context.Context, id string) (*File, error) {
	it, ok := f.items[id]
	if !ok {
		return nil, ErrNotFound
	}
	return &File{URL: "https://source.example/" + id, Headers: map[string]string{"Cookie": "session"}, Item: it}, nil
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

func TestSearchPrefixesIDsNormalizesFiltersAndReportsPerSourceErrors(t *testing.T) {
	good := &fakeBackend{items: map[string]Item{"1": {ID: "1", Title: "T"}}}
	bad := &fakeBackend{failErr: errors.New("down")}
	cs := connect(t, []Source{{Name: "a", Backend: good}, {Name: "b", Backend: bad}}, Options{})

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
	cs := connect(t, []Source{{Name: "src", Backend: fb}}, Options{})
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

func TestDownloadReturnsLinkInsteadOfFile(t *testing.T) {
	fb := &fakeBackend{items: map[string]Item{
		"1": {ID: "1", Title: "Bob's Book: Two", Authors: []string{"Ann"}, Year: 1999, Format: "epub", SizeBytes: 200 << 20, Identifiers: map[string]string{"sha256": "aa", "md5": "bb"}},
		"2": {ID: "2"},
	}}
	cs := connect(t, []Source{{Name: "s", Backend: fb}}, Options{})

	out, res := call[DownloadOutput](t, cs, "library_download", map[string]any{"id": "s:1"})
	want := DownloadOutput{
		ID: "s:1", DownloadURL: mcpserver.DownloadURL, Filename: "Bob's Book_ Two - Ann (1999).epub", MediaType: "application/epub+zip",
		Command:   `curl --fail -sS --globoff --output 'Bob'\''s Book_ Two - Ann (1999).epub' '` + mcpserver.DownloadURL + `'`,
		SizeBytes: 200 << 20, SHA256: "aa", MD5: "bb",
	}
	if res.IsError || out != want {
		t.Fatalf("out = %+v err %q", out, errorText(res))
	}
	if text := res.Content[0].(*mcp.TextContent).Text; len(res.Content) != 1 || !strings.HasSuffix(text, want.Command) {
		t.Fatalf("content = %q", text)
	}
	meta, _ := json.Marshal(res.Meta["cliproxy/download"])
	if string(meta) != `{"filename":"Bob's Book_ Two - Ann (1999).epub","headers":{"Cookie":"session"},"media_type":"application/epub+zip","url":"https://source.example/1"}` {
		t.Fatalf("meta = %s", meta)
	}

	for args, wantName := range map[string]string{"../../x": "_.._x.epub", "a.pdf": "a.pdf"} {
		if out, _ = call[DownloadOutput](t, cs, "library_download", map[string]any{"id": "s:1", "filename": args}); out.Filename != wantName || out.MediaType != "application/epub+zip" {
			t.Errorf("filename %q became %q", args, out.Filename)
		}
	}
	if out, _ = call[DownloadOutput](t, cs, "library_download", map[string]any{"id": "s:2"}); out.Filename != "s-2" || out.MediaType != "application/octet-stream" {
		t.Errorf("untitled item = %+v", out)
	}
	if _, res = call[DownloadOutput](t, cs, "library_download", map[string]any{"id": "s:3"}); !strings.Contains(errorText(res), ErrNotFound.Error()) {
		t.Errorf("unknown item: %q", errorText(res))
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
		if _, err := NewServer(sources, Options{}); err == nil {
			t.Errorf("accepted %+v", sources)
		}
	}
}
