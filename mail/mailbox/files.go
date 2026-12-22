package mailbox

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// maxAttachmentBytes caps one attachment and all attachments of a
	// message (most SMTP servers cap messages around 25 MB).
	maxAttachmentBytes = 25 << 20
)

// canonical resolves symlinks of the deepest existing ancestor of path, so a
// path that does not exist yet still resolves through /tmp -> /private/tmp.
func canonical(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	probe, rest := abs, ""
	for {
		if _, err := os.Lstat(probe); err == nil {
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return abs, nil
		}
		rest = filepath.Join(filepath.Base(probe), rest)
		probe = parent
	}
	real, err := filepath.EvalSymlinks(probe)
	if err != nil {
		return "", err
	}
	return filepath.Join(real, rest), nil
}

// inside reports whether path is dir or below it. Both are canonical.
func inside(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// safeFilename reduces an untrusted file name to a plain base name.
func safeFilename(name string) string {
	name = strings.ReplaceAll(stripCRLF(name), `\`, "/")
	name = strings.TrimSpace(filepath.Base("/" + name))
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." || name == "/" {
		return ""
	}
	return name
}

// saveFile writes data under the download directory: into saveTo when it
// is inside it, else into the download directory itself. It never writes
// into the state directory and replaces an existing file atomically, so a
// symlink planted under the name is replaced, not followed.
func (s *server) saveFile(saveTo, filename string, data []byte) (string, error) {
	base, err := canonical(s.opts.DownloadDir)
	if err != nil {
		return "", err
	}
	dir := base
	if saveTo = strings.TrimSpace(saveTo); saveTo != "" {
		if !filepath.IsAbs(saveTo) {
			saveTo = filepath.Join(base, saveTo)
		}
		if dir, err = canonical(saveTo); err != nil {
			return "", err
		}
		if !inside(dir, base) {
			return "", refusalf("Save directory %q is not allowed. Permitted location: %s (the plugin's download_dir).", saveTo, base)
		}
	}
	if state, errState := canonical(s.opts.StateDir); errState == nil && s.opts.StateDir != "" && inside(dir, state) {
		return "", refusalf("Save directory %q is inside the mail plugin's state directory. Refusing to write there.", saveTo)
	}
	name := safeFilename(filename)
	if name == "" {
		return "", fmt.Errorf("Refusing to save a file named %q", filename)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// The directory may have been swapped for a symlink meanwhile.
	if real, errReal := canonical(dir); errReal != nil || !inside(real, base) {
		return "", refusalf("Save directory %q moved while saving.", saveTo)
	}
	path := filepath.Join(dir, name)
	return path, writeFile(path, data)
}

// AttachmentFile is an attachment passed inline: its content as base64 (a
// gateway__upload_file ref is expanded to base64 by the gateway).
type AttachmentFile struct {
	Name          string `json:"name"`
	ContentBase64 string `json:"content_base64"`
	MimeType      string `json:"mime_type,omitempty"`
}

// loadAttachments reads the attachments of an outgoing message: host paths
// inside the allowed directories and inline files.
func (s *server) loadAttachments(paths []string, files []AttachmentFile) ([]attachment, error) {
	var out []attachment
	total := 0
	add := func(a attachment) error {
		if len(a.Data) > maxAttachmentBytes {
			return fmt.Errorf("Attachment %q is %d bytes, exceeds per-file limit of %d bytes", a.Filename, len(a.Data), maxAttachmentBytes)
		}
		total += len(a.Data)
		if total > maxAttachmentBytes {
			return fmt.Errorf("Total attachment size %d bytes exceeds per-message limit of %d bytes", total, maxAttachmentBytes)
		}
		out = append(out, a)
		return nil
	}
	for _, p := range paths {
		a, err := s.loadAttachmentPath(p)
		if err != nil {
			return nil, err
		}
		if err := add(a); err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		name := safeFilename(f.Name)
		if name == "" {
			return nil, errors.New("Every attachment file needs a name")
		}
		data, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(f.ContentBase64), ""))
		if err != nil {
			return nil, fmt.Errorf("Attachment %q: content_base64 is not base64 (pass the file's base64 or a gateway__upload_file ref)", name)
		}
		mimeType := strings.TrimSpace(stripCRLF(f.MimeType))
		if mimeType == "" || !strings.Contains(mimeType, "/") {
			mimeType = guessMimeType(name)
		}
		if err := add(attachment{Filename: name, MimeType: mimeType, Data: data}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *server) loadAttachmentPath(path string) (attachment, error) {
	if path == "" || strings.ContainsRune(path, 0) {
		return attachment{}, errors.New("Attachment path must be a non-empty string")
	}
	if !filepath.IsAbs(path) {
		return attachment{}, fmt.Errorf("Attachment path %q must be absolute", path)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return attachment{}, fmt.Errorf("Attachment not found: %s", path)
	}
	if state, errState := canonical(s.opts.StateDir); errState == nil && s.opts.StateDir != "" && inside(real, state) {
		return attachment{}, refusalf("Attachment %q is inside the mail plugin's state directory. Refusing to attach it.", path)
	}
	allowed := false
	var dirs []string
	for _, dir := range append([]string{s.opts.DownloadDir}, s.opts.AttachmentDirs...) {
		if dir == "" {
			continue
		}
		if c, errDir := canonical(dir); errDir == nil {
			dirs = append(dirs, c)
			allowed = allowed || inside(real, c)
		}
	}
	if !allowed {
		return attachment{}, refusalf("Attachment %q is outside the directories attachments may come from (%s). Pass the file inline as attachment_files instead (content_base64, or a gateway__upload_file ref).",
			path, strings.Join(dirs, ", "))
	}
	info, err := os.Stat(real)
	if err != nil || !info.Mode().IsRegular() {
		return attachment{}, fmt.Errorf("Attachment is not a regular file: %s", path)
	}
	if info.Size() > maxAttachmentBytes {
		return attachment{}, fmt.Errorf("Attachment %q is %d bytes, exceeds per-file limit of %d bytes", path, info.Size(), maxAttachmentBytes)
	}
	data, err := os.ReadFile(real)
	if err != nil {
		return attachment{}, err
	}
	name := safeFilename(filepath.Base(real))
	return attachment{Filename: name, MimeType: guessMimeType(name), Data: data}, nil
}
