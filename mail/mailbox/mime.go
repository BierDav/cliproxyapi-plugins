package mailbox

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"io"
	"mime"
	"mime/quotedprintable"
	"regexp"
	"strings"
	"time"

	"github.com/emersion/go-message/charset"
)

// attachment is an outgoing attachment.
type attachment struct {
	Filename string
	MimeType string
	Data     []byte
}

// outgoing is a message to send or to store as a draft.
type outgoing struct {
	From        string
	To, Cc, Bcc []string
	Subject     string
	Body        string
	HTML        bool
	InReplyTo   string
	References  string
	Attachments []attachment
}

// wordDecoder decodes RFC 2047 encoded words in any charset go-message knows.
var wordDecoder = &mime.WordDecoder{CharsetReader: charset.Reader}

func decodeHeader(s string) string {
	if !strings.Contains(s, "=?") {
		return s
	}
	if decoded, err := wordDecoder.DecodeHeader(s); err == nil {
		return decoded
	}
	return s
}

func isPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// encodeHeaderValue encodes an unstructured header value as an RFC 2047
// encoded word when it is not plain ASCII.
func encodeHeaderValue(value string) string {
	if isPrintableASCII(value) {
		return value
	}
	return "=?utf-8?B?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
}

// encodeHeaderParameter encodes a parameter value such as a file name as a
// quoted string, holding an encoded word when it is not plain ASCII (what
// common mail clients send and read).
func encodeHeaderParameter(value string) string {
	if isPrintableASCII(value) && !strings.ContainsAny(value, `=?"\`) {
		return `"` + value + `"`
	}
	return `"=?utf-8?B?` + base64.StdEncoding.EncodeToString([]byte(value)) + `?="`
}

var (
	namedAddress = regexp.MustCompile(`^(.*?)\s*<([^>]*)>$`)
	encodedWord  = regexp.MustCompile(`^=\?[^?]+\?[BbQq]\?.*\?=$`)
	quotedName   = regexp.MustCompile(`^"(.*)"$`)
)

// encodeAddressList encodes the display names of an address list, leaving
// the addresses literal.
func encodeAddressList(list string) string {
	var out []string
	for _, part := range strings.Split(list, ",") {
		addr := strings.TrimSpace(part)
		if addr == "" {
			continue
		}
		m := namedAddress.FindStringSubmatch(addr)
		if m == nil {
			out = append(out, addr)
			continue
		}
		name := quotedName.ReplaceAllString(strings.TrimSpace(m[1]), "$1")
		mailbox := strings.TrimSpace(m[2])
		switch {
		case name == "":
			out = append(out, "<"+mailbox+">")
		case encodedWord.MatchString(name):
			out = append(out, name+" <"+mailbox+">")
		case isPrintableASCII(name) && !strings.ContainsAny(name, `,;:<>@"`):
			out = append(out, name+" <"+mailbox+">")
		default:
			out = append(out, encodeHeaderValue(name)+" <"+mailbox+">")
		}
	}
	return strings.Join(out, ", ")
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// newMessageID returns a Message-ID in the domain of from.
func newMessageID(from string) string {
	domain := domainOf(extractAddress(from))
	if domain == "" {
		domain = "localhost"
	}
	return "<" + randomHex(16) + "@" + domain + ">"
}

func base64Wrap(data []byte) string {
	b64 := base64.StdEncoding.EncodeToString(data)
	var lines []string
	for i := 0; i < len(b64); i += 76 {
		lines = append(lines, b64[i:min(i+76, len(b64))])
	}
	return strings.Join(lines, "\r\n")
}

// buildMessage builds a raw RFC 5322 message. withBcc keeps the Bcc header
// (drafts); sent messages leave it out. now stamps the Date header.
func buildMessage(m outgoing, messageID string, withBcc bool, now time.Time) []byte {
	contentType := "text/plain; charset=utf-8"
	if m.HTML {
		contentType = "text/html; charset=utf-8"
	}
	headers := []string{"Date: " + now.Format(time.RFC1123Z)}
	if m.From != "" {
		headers = append(headers, "From: "+encodeAddressList(stripCRLF(m.From)))
	}
	headers = append(headers, "To: "+encodeAddressList(stripCRLF(strings.Join(m.To, ", "))))
	if len(m.Cc) > 0 {
		headers = append(headers, "Cc: "+encodeAddressList(stripCRLF(strings.Join(m.Cc, ", "))))
	}
	if withBcc && len(m.Bcc) > 0 {
		headers = append(headers, "Bcc: "+encodeAddressList(stripCRLF(strings.Join(m.Bcc, ", "))))
	}
	headers = append(headers, "Subject: "+encodeHeaderValue(stripCRLF(m.Subject)), "Message-ID: "+messageID)
	if m.InReplyTo != "" {
		headers = append(headers, "In-Reply-To: "+stripCRLF(m.InReplyTo))
	}
	if m.References != "" {
		headers = append(headers, "References: "+stripCRLF(m.References))
	}
	headers = append(headers, "MIME-Version: 1.0")
	body := strings.ReplaceAll(strings.ReplaceAll(m.Body, "\r\n", "\n"), "\n", "\r\n")

	if len(m.Attachments) == 0 {
		headers = append(headers, "Content-Type: "+contentType, "Content-Transfer-Encoding: 8bit")
		return []byte(strings.Join(headers, "\r\n") + "\r\n\r\n" + body)
	}
	boundary := "----=_Part_" + randomHex(12)
	headers = append(headers, `Content-Type: multipart/mixed; boundary="`+boundary+`"`)
	parts := []string{"--" + boundary, "Content-Type: " + contentType, "Content-Transfer-Encoding: 8bit", "", body}
	for _, a := range m.Attachments {
		name := encodeHeaderParameter(stripCRLF(a.Filename))
		parts = append(parts, "--"+boundary, "Content-Type: "+stripCRLF(a.MimeType)+"; name="+name,
			"Content-Transfer-Encoding: base64", "Content-Disposition: attachment; filename="+name, "", base64Wrap(a.Data))
	}
	parts = append(parts, "--"+boundary+"--", "")
	return []byte(strings.Join(headers, "\r\n") + "\r\n\r\n" + strings.Join(parts, "\r\n"))
}

// decodePart undoes a transfer encoding and, for text, converts the charset
// to UTF-8.
func decodePart(raw []byte, encoding, charsetName string, text bool) []byte {
	var data []byte
	switch strings.ToLower(encoding) {
	case "base64":
		decoded, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, bytes.NewReader(bytes.Map(func(r rune) rune {
			if r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, raw))))
		if err != nil && len(decoded) == 0 {
			return raw
		}
		data = decoded
	case "quoted-printable":
		decoded, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(raw)))
		if err != nil && len(decoded) == 0 {
			return raw
		}
		data = decoded
	default:
		data = raw
	}
	if text && charsetName != "" && !strings.EqualFold(charsetName, "utf-8") && !strings.EqualFold(charsetName, "us-ascii") {
		if r, err := charset.Reader(charsetName, bytes.NewReader(data)); err == nil {
			if converted, errRead := io.ReadAll(r); errRead == nil {
				data = converted
			}
		}
	}
	return data
}

// guessMimeType returns the media type for a file name.
func guessMimeType(filename string) string {
	dot := strings.LastIndexByte(filename, '.')
	if dot < 0 {
		return "application/octet-stream"
	}
	if t, ok := mimeByExt[strings.ToLower(filename[dot+1:])]; ok {
		return t
	}
	return "application/octet-stream"
}

var mimeByExt = map[string]string{
	"pdf": "application/pdf", "txt": "text/plain", "md": "text/markdown", "html": "text/html", "htm": "text/html",
	"json": "application/json", "xml": "application/xml", "csv": "text/csv", "zip": "application/zip",
	"gz": "application/gzip", "tar": "application/x-tar", "png": "image/png", "jpg": "image/jpeg",
	"jpeg": "image/jpeg", "gif": "image/gif", "webp": "image/webp", "svg": "image/svg+xml", "heic": "image/heic",
	"heif": "image/heif", "mp4": "video/mp4", "mov": "video/quicktime", "webm": "video/webm", "mp3": "audio/mpeg",
	"wav": "audio/wav", "m4a": "audio/mp4", "doc": "application/msword",
	"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"xls":  "application/vnd.ms-excel", "xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"ppt": "application/vnd.ms-powerpoint", "pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"ics": "text/calendar", "eml": "message/rfc822",
}

// isoTime formats t like JavaScript's Date.toISOString.
func isoTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}
