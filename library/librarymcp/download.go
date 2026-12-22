package librarymcp

import (
	"context"
	"fmt"
	"mime"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/BierDav/cliproxyapi-plugins/framework/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxFilenameBytes = 180

// DownloadInput is the library_download request.
type DownloadInput struct {
	ID       string `json:"id" jsonschema:"item ID from library_search"`
	Filename string `json:"filename,omitempty" jsonschema:"file name to suggest, without directories; default derived from title and author"`
}

// DownloadOutput tells how to download a file.
type DownloadOutput struct {
	ID          string `json:"id"`
	DownloadURL string `json:"download_url" jsonschema:"streams the file; needs no API key, works for an hour and supports Range requests"`
	Command     string `json:"command" jsonschema:"shell command that saves the file in the current directory"`
	Filename    string `json:"filename"`
	MediaType   string `json:"media_type"`
	SizeBytes   int64  `json:"size_bytes,omitempty" jsonschema:"size listed by the source"`
	SHA256      string `json:"sha256,omitempty" jsonschema:"checksum listed by the source"`
	MD5         string `json:"md5,omitempty" jsonschema:"checksum listed by the source"`
}

func (s *server) downloadTool(ctx context.Context, _ *mcp.CallToolRequest, in DownloadInput) (*mcp.CallToolResult, DownloadOutput, error) {
	name, native, b, err := s.resolve(in.ID)
	if err != nil {
		return nil, DownloadOutput{}, err
	}
	filename := ""
	if strings.TrimSpace(in.Filename) != "" {
		if filename = sanitizeFilename(in.Filename); filename == "" {
			return nil, DownloadOutput{}, fmt.Errorf("invalid filename %q", in.Filename)
		}
	}
	f, err := b.Locate(ctx, native)
	if err != nil {
		return nil, DownloadOutput{}, fmt.Errorf("%s: %w", name, err)
	}
	if filename == "" {
		filename = sanitizeFilename(itemFilename(&f.Item))
	}
	if filename == "" {
		filename = sanitizeFilename(name + "-" + native)
	}
	if fileExt(filename) == "" && f.Item.Format != "" {
		filename += "." + f.Item.Format
	}

	out := DownloadOutput{
		ID:          name + ":" + native,
		DownloadURL: mcpserver.DownloadURL,
		Command:     "curl --fail -sS --globoff --output " + shellQuote(filename) + " '" + mcpserver.DownloadURL + "'",
		Filename:    filename,
		MediaType:   mediaType(filename, f.Item.Format),
		SizeBytes:   f.Item.SizeBytes,
		SHA256:      f.Item.Identifiers["sha256"],
		MD5:         f.Item.Identifiers["md5"],
	}
	result := &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.TextContent{Text: "Run this within an hour to save the file: " + out.Command},
	}}
	mcpserver.AttachDownload(result, mcpserver.Download{URL: f.URL, Headers: f.Headers, Filename: filename, MediaType: out.MediaType})
	return result, out, nil
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// mediaType returns the media type of format, or of filename's extension when
// the source lists no format.
func mediaType(filename, format string) string {
	ext := strings.ToLower(fileExt(filename))
	if format != "" {
		ext = "." + strings.ToLower(format)
	}
	if ext == ".epub" { // unknown to Go without a system MIME table
		return "application/epub+zip"
	}
	if t, _, err := mime.ParseMediaType(mime.TypeByExtension(ext)); err == nil {
		return t
	}
	return "application/octet-stream"
}

// sanitizeFilename turns name into a safe single path element: no directory
// separators, control or reserved characters, no leading dots, bounded length.
func sanitizeFilename(name string) string {
	name = strings.Map(func(r rune) rune {
		switch {
		case r < 0x20 || r == 0x7f:
			return -1
		case strings.ContainsRune(`/\:*?"<>|`, r):
			return '_'
		}
		return r
	}, name)
	name = strings.Join(strings.Fields(name), " ")
	name = strings.TrimLeft(name, ". ")
	name = strings.TrimRight(name, ". ")
	if len(name) <= maxFilenameBytes {
		return name
	}
	ext := fileExt(name)
	stem := strings.TrimSuffix(name, ext)
	limit := maxFilenameBytes - len(ext)
	for len(stem) > limit {
		_, size := utf8.DecodeLastRuneInString(stem)
		stem = stem[:len(stem)-size]
	}
	return strings.TrimRight(stem, ". ") + ext
}

// itemFilename derives "Title - Author (Year).ext" from item metadata.
func itemFilename(item *Item) string {
	if item == nil || strings.TrimSpace(item.Title) == "" {
		return ""
	}
	name := strings.TrimSpace(item.Title)
	if len(item.Authors) > 0 {
		name += " - " + item.Authors[0]
	}
	if item.Year > 0 {
		name += fmt.Sprintf(" (%d)", item.Year)
	}
	if item.Format != "" {
		name += "." + item.Format
	}
	return name
}

// fileExt returns the extension of name including the dot, but only when it
// looks like a file extension (1 to 5 ASCII letters or digits), so titles such
// as "Vol. 2" or "A.B._C" do not count as having one.
func fileExt(name string) string {
	ext := filepath.Ext(name)
	if len(ext) < 2 || len(ext) > 6 {
		return ""
	}
	for _, r := range ext[1:] {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return ""
		}
	}
	return ext
}
