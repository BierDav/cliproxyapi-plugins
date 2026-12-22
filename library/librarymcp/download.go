package librarymcp

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxFilenameBytes = 180

// DownloadInput is the library_download request.
type DownloadInput struct {
	ID       string `json:"id" jsonschema:"item ID from library_search"`
	Filename string `json:"filename,omitempty" jsonschema:"file name to save as, without directories; default derived from title and author"`
	Inline   bool   `json:"inline,omitempty" jsonschema:"also return the file content in the result (small files only)"`
}

// DownloadOutput describes a saved file.
type DownloadOutput struct {
	ID        string `json:"id"`
	Path      string `json:"path" jsonschema:"absolute path of the saved file on the server"`
	Filename  string `json:"filename"`
	MediaType string `json:"media_type,omitempty"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
	Verified  bool   `json:"verified" jsonschema:"true when a checksum published by the source matched"`
	Inline    bool   `json:"inline" jsonschema:"true when the content is embedded in this result"`
}

func (s *server) downloadTool(ctx context.Context, _ *mcp.CallToolRequest, in DownloadInput) (*mcp.CallToolResult, DownloadOutput, error) {
	name, native, b, err := s.resolve(in.ID)
	if err != nil {
		return nil, DownloadOutput{}, err
	}
	requested := ""
	if strings.TrimSpace(in.Filename) != "" {
		requested = sanitizeFilename(in.Filename)
		if requested == "" {
			return nil, DownloadOutput{}, fmt.Errorf("invalid filename %q", in.Filename)
		}
	}

	f, err := b.Open(ctx, native)
	if err != nil {
		return nil, DownloadOutput{}, fmt.Errorf("%s: %w", name, err)
	}
	defer func() { _ = f.Body.Close() }()
	if f.Size > s.maxBytes {
		return nil, DownloadOutput{}, fmt.Errorf("file is %d bytes, over the %d byte download limit", f.Size, s.maxBytes)
	}

	filename := requested
	if filename == "" {
		filename = sanitizeFilename(f.Name)
	}
	if filename == "" {
		if item, errGet := b.Get(ctx, native); errGet == nil {
			filename = sanitizeFilename(itemFilename(item))
		}
	}
	if filename == "" {
		filename = sanitizeFilename(name + "-" + native)
	}
	if fileExt(filename) == "" {
		filename += fileExt(sanitizeFilename(f.Name))
	}
	filename = withExtension(filename, f.MediaType)

	out, err := s.save(f, filename)
	if err != nil {
		return nil, DownloadOutput{}, err
	}
	out.ID = name + ":" + native

	size := out.SizeBytes
	content := []mcp.Content{
		&mcp.TextContent{Text: fmt.Sprintf("Saved %s (%d bytes, sha256 %s) to %s", out.Filename, out.SizeBytes, out.SHA256, out.Path)},
		&mcp.ResourceLink{URI: fileURI(out.Path), Name: out.Filename, MIMEType: out.MediaType, Size: &size},
	}
	if in.Inline {
		if s.maxInl < 0 || out.SizeBytes > s.maxInl {
			content = append(content, &mcp.TextContent{Text: fmt.Sprintf("Not returned inline: the file is larger than the %d byte inline limit.", max(s.maxInl, 0))})
		} else if data, errRead := os.ReadFile(out.Path); errRead != nil {
			return nil, DownloadOutput{}, fmt.Errorf("read saved file: %w", errRead)
		} else {
			content = append(content, &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: fileURI(out.Path), MIMEType: out.MediaType, Blob: data}})
			out.Inline = true
		}
	}
	return &mcp.CallToolResult{Content: content}, out, nil
}

// save streams f into a new file in the download directory. It never
// overwrites an existing file and removes partial files on failure.
func (s *server) save(f *File, filename string) (DownloadOutput, error) {
	dir, err := filepath.Abs(s.dir)
	if err != nil {
		return DownloadOutput{}, fmt.Errorf("resolve download directory: %w", err)
	}
	if err = os.MkdirAll(dir, 0o755); err != nil {
		return DownloadOutput{}, fmt.Errorf("create download directory: %w", err)
	}
	dst, path, err := createUnique(dir, filename)
	if err != nil {
		return DownloadOutput{}, err
	}
	keep := false
	defer func() {
		if !keep {
			// A partial file that cannot be removed stays behind; the
			// download is reported as failed either way.
			_ = os.Remove(path)
		}
	}()

	sha := sha256.New()
	sum5 := md5.New()
	n, errCopy := io.Copy(io.MultiWriter(dst, sha, sum5), io.LimitReader(f.Body, s.maxBytes+1))
	errClose := dst.Close()
	if errCopy != nil {
		return DownloadOutput{}, fmt.Errorf("download interrupted after %d bytes: %w", n, errCopy)
	}
	if errClose != nil {
		return DownloadOutput{}, fmt.Errorf("write %s: %w", path, errClose)
	}
	if n > s.maxBytes {
		return DownloadOutput{}, fmt.Errorf("file exceeds the %d byte download limit", s.maxBytes)
	}
	if n == 0 {
		return DownloadOutput{}, errors.New("source returned an empty file")
	}
	if f.Size > 0 && n != f.Size {
		return DownloadOutput{}, fmt.Errorf("incomplete download: got %d of %d bytes", n, f.Size)
	}
	gotSHA := hex.EncodeToString(sha.Sum(nil))
	gotMD5 := hex.EncodeToString(sum5.Sum(nil))
	verified := false
	if want := strings.ToLower(strings.TrimSpace(f.SHA256)); want != "" {
		if want != gotSHA {
			return DownloadOutput{}, fmt.Errorf("checksum mismatch: source lists sha256 %s, got %s", want, gotSHA)
		}
		verified = true
	}
	if want := strings.ToLower(strings.TrimSpace(f.MD5)); want != "" {
		if want != gotMD5 {
			return DownloadOutput{}, fmt.Errorf("checksum mismatch: source lists md5 %s, got %s", want, gotMD5)
		}
		verified = true
	}
	keep = true
	mediaType := f.MediaType
	if mediaType == "" || mediaType == "application/octet-stream" {
		if byExt := mime.TypeByExtension(filepath.Ext(path)); byExt != "" {
			mediaType = byExt
		}
	}
	return DownloadOutput{
		Path:      path,
		Filename:  filepath.Base(path),
		MediaType: mediaType,
		SizeBytes: n,
		SHA256:    gotSHA,
		Verified:  verified,
	}, nil
}

// createUnique creates filename in dir, adding " (2)", " (3)", ... before the
// extension when the name is taken.
func createUnique(dir, filename string) (*os.File, string, error) {
	ext := fileExt(filename)
	stem := strings.TrimSuffix(filename, ext)
	for i := 1; i <= 1000; i++ {
		name := filename
		if i > 1 {
			name = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return f, path, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", fmt.Errorf("create %s: %w", path, err)
		}
	}
	return nil, "", fmt.Errorf("too many files named like %q in %s", filename, dir)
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

// withExtension appends an extension for mediaType when filename has none.
func withExtension(filename, mediaType string) string {
	if fileExt(filename) != "" || mediaType == "" {
		return filename
	}
	if exts, err := mime.ExtensionsByType(mediaType); err == nil && len(exts) > 0 {
		return filename + exts[0]
	}
	return filename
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

func fileURI(path string) string {
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
}
