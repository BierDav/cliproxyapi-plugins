// Package librarymcp implements a generic MCP server that lets agents find and
// download documents (books, articles, papers) from one or more library
// sources. The tool surface is source-agnostic: each source is a Backend, and
// items are addressed by opaque IDs of the form "<source>:<native id>".
package librarymcp

import (
	"context"
	"errors"
	"io"
)

// ErrNotFound reports that a source has no item with the requested ID.
var ErrNotFound = errors.New("item not found")

// ErrAuthRequired reports that an operation needs credentials the source was
// not configured with, or that the source rejected.
var ErrAuthRequired = errors.New("source requires valid credentials for this operation")

// Backend is one library source. Implementations must be safe for concurrent
// use. IDs passed to and returned from a Backend are native IDs, without the
// "<source>:" prefix the server adds.
type Backend interface {
	// Describe reports what the source supports and, when cheap to learn, the
	// state of its account. It should not fail; problems go into SourceInfo.
	Describe(ctx context.Context) SourceInfo
	// Search returns one page of items matching q.
	Search(ctx context.Context, q Query) (*SearchPage, error)
	// Get returns the full metadata of one item.
	Get(ctx context.Context, id string) (*Item, error)
	// Open starts downloading the file of one item. The caller closes Body.
	Open(ctx context.Context, id string) (*File, error)
}

// Query is a source-agnostic search request. Backends ignore filters they do
// not support and list them in SearchPage.IgnoredFilters.
type Query struct {
	Text       string
	Formats    []string // lowercase file extensions, e.g. "pdf", "epub"
	Languages  []string // lowercase English language names, e.g. "english"
	YearFrom   int
	YearTo     int
	ExactMatch bool
	Page       int // 1-based
	PageSize   int
}

// SearchPage is one page of search results.
type SearchPage struct {
	Items          []Item
	Page           int
	TotalItems     int // 0 when unknown
	TotalPages     int // 0 when unknown
	HasMore        bool
	IgnoredFilters []string
}

// Item is the metadata of one downloadable document.
type Item struct {
	ID          string            `json:"id" jsonschema:"opaque item ID, pass it to library_get or library_download"`
	Source      string            `json:"source"`
	Title       string            `json:"title"`
	Authors     []string          `json:"authors,omitempty"`
	Year        int               `json:"year,omitempty"`
	Language    string            `json:"language,omitempty"`
	Publisher   string            `json:"publisher,omitempty"`
	Series      string            `json:"series,omitempty"`
	Edition     string            `json:"edition,omitempty"`
	Pages       int               `json:"pages,omitempty"`
	Format      string            `json:"format,omitempty" jsonschema:"file format (extension) of the downloadable file"`
	SizeBytes   int64             `json:"size_bytes,omitempty"`
	Identifiers map[string]string `json:"identifiers,omitempty" jsonschema:"external identifiers such as isbn, md5 or sha256"`
	URL         string            `json:"url,omitempty" jsonschema:"web page of the item at the source"`
	CoverURL    string            `json:"cover_url,omitempty"`
	Description string            `json:"description,omitempty" jsonschema:"plain-text description, only returned by library_get"`
}

// File is an open download stream.
type File struct {
	Body io.ReadCloser
	// Name is a suggested file name including extension. Empty lets the
	// server derive one from the item metadata.
	Name      string
	MediaType string
	// Size is the expected size in bytes, or -1 when unknown.
	Size int64
	// SHA256 and MD5 are expected lowercase hex digests when the source
	// publishes them. The server verifies them after the download.
	SHA256 string
	MD5    string
}

// SourceInfo describes a configured source.
type SourceInfo struct {
	Name        string       `json:"name"`
	Kind        string       `json:"kind" jsonschema:"backend implementation"`
	Description string       `json:"description,omitempty"`
	Formats     []string     `json:"formats,omitempty" jsonschema:"format filter values the source understands"`
	Filters     []string     `json:"filters,omitempty" jsonschema:"search filters the source supports"`
	CanDownload bool         `json:"can_download" jsonschema:"false when downloads need credentials that are missing or rejected"`
	Account     *AccountInfo `json:"account,omitempty"`
	Problem     string       `json:"problem,omitempty" jsonschema:"why the source is degraded, if it is"`
}

// AccountInfo is the account state of a source, when it has accounts.
type AccountInfo struct {
	SignedIn       bool `json:"signed_in"`
	DownloadsToday int  `json:"downloads_today,omitempty"`
	DownloadsLimit int  `json:"downloads_limit,omitempty" jsonschema:"daily download limit, 0 when unknown"`
}
