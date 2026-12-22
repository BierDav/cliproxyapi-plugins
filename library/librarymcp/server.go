package librarymcp

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultPageSize = 20
	maxPageSize     = 50

	// DefaultMaxDownloadBytes caps one download when Options leaves it unset.
	DefaultMaxDownloadBytes int64 = 512 << 20
	// DefaultMaxInlineBytes caps a download returned inline in the tool result.
	DefaultMaxInlineBytes int64 = 8 << 20
)

// Source is a named backend.
type Source struct {
	Name    string
	Backend Backend
}

// Options configures the server.
type Options struct {
	// DownloadDir receives downloaded files. It is created when missing.
	DownloadDir string
	// MaxDownloadBytes caps one download. Zero uses DefaultMaxDownloadBytes.
	MaxDownloadBytes int64
	// MaxInlineBytes caps a download returned inline. Zero uses
	// DefaultMaxInlineBytes; a negative value disables inline results.
	MaxInlineBytes int64
	// Version is reported to clients. Empty uses "dev".
	Version string
}

type server struct {
	sources  []Source
	byName   map[string]Backend
	dir      string
	maxBytes int64
	maxInl   int64
}

// NewServer returns an MCP server exposing the library tools for sources.
func NewServer(sources []Source, opts Options) (*mcp.Server, error) {
	if len(sources) == 0 {
		return nil, errors.New("librarymcp: no sources configured")
	}
	if strings.TrimSpace(opts.DownloadDir) == "" {
		return nil, errors.New("librarymcp: download directory is required")
	}
	s := &server{
		sources:  sources,
		byName:   make(map[string]Backend, len(sources)),
		dir:      opts.DownloadDir,
		maxBytes: opts.MaxDownloadBytes,
		maxInl:   opts.MaxInlineBytes,
	}
	for _, src := range sources {
		if src.Name == "" || strings.Contains(src.Name, ":") {
			return nil, fmt.Errorf("librarymcp: invalid source name %q", src.Name)
		}
		if src.Backend == nil {
			return nil, fmt.Errorf("librarymcp: source %q has no backend", src.Name)
		}
		if _, dup := s.byName[src.Name]; dup {
			return nil, fmt.Errorf("librarymcp: duplicate source name %q", src.Name)
		}
		s.byName[src.Name] = src.Backend
	}
	if s.maxBytes <= 0 {
		s.maxBytes = DefaultMaxDownloadBytes
	}
	if s.maxInl == 0 {
		s.maxInl = DefaultMaxInlineBytes
	}
	version := opts.Version
	if version == "" {
		version = "dev"
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "library", Title: "Library search and download", Version: version}, &mcp.ServerOptions{
		Instructions: "Find documents with library_search, inspect one with library_get, and save its file with library_download. " +
			"Item IDs are opaque; always pass them back unchanged. library_sources lists the configured sources and their limits.",
	})
	s.register(srv)
	return srv, nil
}

func boolPtr(v bool) *bool { return &v }

func schemaFor[T any]() *jsonschema.Schema {
	schema, err := jsonschema.For[T](nil)
	if err != nil {
		return nil
	}
	return schema
}

func (s *server) register(srv *mcp.Server) {
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(true)}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "library_sources",
		Description: "List the configured library sources, the search filters and formats each supports, and account state such as remaining daily downloads.",
		InputSchema: schemaFor[SourcesInput](),
		Annotations: readOnly,
	}, s.sourcesTool)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "library_search",
		Description: "Search library sources for documents (books, articles, papers) by free text such as title, author, ISBN or keywords. " +
			"Optional filters narrow by file format, language and publication year. Searches every source unless sources is given. " +
			"Results are paged; ask for the next page while has_more is true.",
		InputSchema: schemaFor[SearchInput](),
		Annotations: readOnly,
	}, s.searchTool)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "library_get",
		Description: "Get the full metadata of one item, including its description, identifiers and file format and size.",
		InputSchema: schemaFor[GetInput](),
		Annotations: readOnly,
	}, s.getTool)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "library_download",
		Description: "Download the file of one item into the server's download directory and return its local path, size and SHA-256. " +
			"Checksums published by the source are verified. Existing files are never overwritten. " +
			"Set inline to also return the file content in the result, for clients that cannot read the server's disk. " +
			"Downloads may count against a daily limit of the source.",
		InputSchema: schemaFor[DownloadInput](),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), IdempotentHint: false, OpenWorldHint: boolPtr(true)},
	}, s.downloadTool)
}

// SourcesInput takes no arguments.
type SourcesInput struct{}

// SourcesOutput lists the configured sources.
type SourcesOutput struct {
	Sources []SourceInfo `json:"sources"`
}

func (s *server) sourcesTool(ctx context.Context, _ *mcp.CallToolRequest, _ SourcesInput) (*mcp.CallToolResult, SourcesOutput, error) {
	out := SourcesOutput{Sources: make([]SourceInfo, len(s.sources))}
	var wg sync.WaitGroup
	for i, src := range s.sources {
		wg.Add(1)
		go func(i int, src Source) {
			defer wg.Done()
			info := src.Backend.Describe(ctx)
			info.Name = src.Name
			out.Sources[i] = info
		}(i, src)
	}
	wg.Wait()
	return nil, out, nil
}

// SearchInput is the library_search request.
type SearchInput struct {
	Query      string   `json:"query" jsonschema:"free-text query: title, author, ISBN or keywords"`
	Sources    []string `json:"sources,omitempty" jsonschema:"limit the search to these source names (see library_sources); default all"`
	Formats    []string `json:"formats,omitempty" jsonschema:"only these file formats, e.g. pdf, epub"`
	Languages  []string `json:"languages,omitempty" jsonschema:"only these languages, as English names (german) or ISO 639-1 codes (de)"`
	YearFrom   int      `json:"year_from,omitempty" jsonschema:"earliest publication year"`
	YearTo     int      `json:"year_to,omitempty" jsonschema:"latest publication year"`
	ExactMatch bool     `json:"exact_match,omitempty" jsonschema:"require an exact phrase match"`
	Page       int      `json:"page,omitempty" jsonschema:"1-based page number, default 1"`
	PageSize   int      `json:"page_size,omitempty" jsonschema:"results per source and page, default 20, max 50"`
}

// SearchOutput is the library_search result.
type SearchOutput struct {
	Items   []Item               `json:"items"`
	Sources []SourceSearchResult `json:"sources"`
}

// SourceSearchResult is the paging state of one searched source.
type SourceSearchResult struct {
	Source         string   `json:"source"`
	Page           int      `json:"page"`
	Returned       int      `json:"returned"`
	TotalItems     int      `json:"total_items,omitempty"`
	TotalPages     int      `json:"total_pages,omitempty"`
	HasMore        bool     `json:"has_more"`
	IgnoredFilters []string `json:"ignored_filters,omitempty"`
	Error          string   `json:"error,omitempty"`
}

func (s *server) searchTool(ctx context.Context, _ *mcp.CallToolRequest, in SearchInput) (*mcp.CallToolResult, SearchOutput, error) {
	q := Query{
		Text:       strings.TrimSpace(in.Query),
		Formats:    normalizeFormats(in.Formats),
		Languages:  normalizeLanguages(in.Languages),
		YearFrom:   in.YearFrom,
		YearTo:     in.YearTo,
		ExactMatch: in.ExactMatch,
		Page:       in.Page,
		PageSize:   in.PageSize,
	}
	if q.Text == "" {
		return nil, SearchOutput{}, errors.New("query is required")
	}
	if q.Page < 1 {
		q.Page = 1
	}
	if q.PageSize <= 0 {
		q.PageSize = defaultPageSize
	}
	if q.PageSize > maxPageSize {
		q.PageSize = maxPageSize
	}
	targets := s.sources
	if len(in.Sources) > 0 {
		targets = nil
		for _, name := range in.Sources {
			b, ok := s.byName[name]
			if !ok {
				return nil, SearchOutput{}, fmt.Errorf("unknown source %q; known: %s", name, strings.Join(s.sourceNames(), ", "))
			}
			targets = append(targets, Source{Name: name, Backend: b})
		}
	}

	results := make([]SourceSearchResult, len(targets))
	pages := make([][]Item, len(targets))
	var wg sync.WaitGroup
	for i, src := range targets {
		wg.Add(1)
		go func(i int, src Source) {
			defer wg.Done()
			res := SourceSearchResult{Source: src.Name, Page: q.Page}
			page, err := src.Backend.Search(ctx, q)
			if err != nil {
				res.Error = err.Error()
				results[i] = res
				return
			}
			items := make([]Item, 0, len(page.Items))
			for _, it := range page.Items {
				it.ID = src.Name + ":" + it.ID
				it.Source = src.Name
				it.Description = ""
				items = append(items, it)
			}
			res.Returned = len(items)
			res.TotalItems = page.TotalItems
			res.TotalPages = page.TotalPages
			res.HasMore = page.HasMore
			res.IgnoredFilters = page.IgnoredFilters
			results[i] = res
			pages[i] = items
		}(i, src)
	}
	wg.Wait()

	out := SearchOutput{Items: []Item{}, Sources: results}
	failed := 0
	for i := range targets {
		out.Items = append(out.Items, pages[i]...)
		if results[i].Error != "" {
			failed++
		}
	}
	if failed == len(targets) {
		msgs := make([]string, 0, failed)
		for _, r := range results {
			msgs = append(msgs, r.Source+": "+r.Error)
		}
		return nil, SearchOutput{}, fmt.Errorf("search failed: %s", strings.Join(msgs, "; "))
	}
	return nil, out, nil
}

// GetInput is the library_get request.
type GetInput struct {
	ID string `json:"id" jsonschema:"item ID from library_search"`
}

func (s *server) getTool(ctx context.Context, _ *mcp.CallToolRequest, in GetInput) (*mcp.CallToolResult, Item, error) {
	name, native, b, err := s.resolve(in.ID)
	if err != nil {
		return nil, Item{}, err
	}
	item, err := b.Get(ctx, native)
	if err != nil {
		return nil, Item{}, fmt.Errorf("%s: %w", name, err)
	}
	item.ID = name + ":" + native
	item.Source = name
	return nil, *item, nil
}

// resolve splits a public ID into its source and native ID.
func (s *server) resolve(id string) (string, string, Backend, error) {
	id = strings.TrimSpace(id)
	name, native, ok := strings.Cut(id, ":")
	if !ok || native == "" {
		return "", "", nil, fmt.Errorf("invalid item ID %q; use an id returned by library_search", id)
	}
	b, found := s.byName[name]
	if !found {
		return "", "", nil, fmt.Errorf("unknown source %q in item ID; known: %s", name, strings.Join(s.sourceNames(), ", "))
	}
	return name, native, b, nil
}

func (s *server) sourceNames() []string {
	names := make([]string, 0, len(s.sources))
	for _, src := range s.sources {
		names = append(names, src.Name)
	}
	sort.Strings(names)
	return names
}

func normalizeFormats(in []string) []string {
	var out []string
	for _, f := range in {
		f = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(f), "."))
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

// isoLanguages maps common ISO 639-1 codes to the English language names the
// backends expect.
var isoLanguages = map[string]string{
	"ar": "arabic", "bg": "bulgarian", "cs": "czech", "da": "danish", "de": "german",
	"el": "greek", "en": "english", "es": "spanish", "fa": "persian", "fi": "finnish",
	"fr": "french", "he": "hebrew", "hi": "hindi", "hr": "croatian", "hu": "hungarian",
	"id": "indonesian", "it": "italian", "ja": "japanese", "ko": "korean", "la": "latin",
	"nl": "dutch", "no": "norwegian", "pl": "polish", "pt": "portuguese", "ro": "romanian",
	"ru": "russian", "sk": "slovak", "sr": "serbian", "sv": "swedish", "th": "thai",
	"tr": "turkish", "uk": "ukrainian", "vi": "vietnamese", "zh": "chinese",
}

func normalizeLanguages(in []string) []string {
	var out []string
	for _, l := range in {
		l = strings.ToLower(strings.TrimSpace(l))
		if name, ok := isoLanguages[l]; ok {
			l = name
		}
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}
