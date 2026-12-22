package gws

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// Text helpers ported from workspace-mcp (gmail_tools.py, gmail_helpers.py and
// gmail_web_mime.py). Lengths count code points, as Python's len() does.

const truncatedMarker = "\n\n[Content truncated...]"

// truncateRunes cuts s to limit code points and marks the cut.
func truncateRunes(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit]) + truncatedMarker
}

// htmlToText flattens HTML to one line of readable text (_html_to_text).
func htmlToText(src string) string {
	var out strings.Builder
	z := html.NewTokenizer(strings.NewReader(src))
	skip := false
	for {
		switch z.Next() {
		case html.ErrorToken:
			return strings.Join(strings.Fields(out.String()), " ")
		case html.StartTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case "script", "style":
				skip = true
			case "br":
				if !skip {
					out.WriteByte(' ')
				}
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			if n := string(name); n == "script" || n == "style" {
				skip = false
			}
		case html.TextToken:
			if !skip {
				out.Write(z.Text())
			}
		}
	}
}

var blockTextTags = map[string]bool{
	"address": true, "article": true, "aside": true, "blockquote": true, "dd": true, "div": true, "dl": true,
	"dt": true, "fieldset": true, "figcaption": true, "figure": true, "footer": true, "form": true, "h1": true,
	"h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "header": true, "hr": true, "li": true,
	"main": true, "nav": true, "ol": true, "p": true, "pre": true, "section": true, "table": true, "tbody": true,
	"tfoot": true, "thead": true, "tr": true, "ul": true,
}

var whitespaceRun = regexp.MustCompile(`\s+`)
var blankLines = regexp.MustCompile(`\n{3,}`)

// htmlToTextPreservingBreaks converts HTML to text that keeps block
// boundaries as line breaks (html_to_text_preserving_breaks).
func htmlToTextPreservingBreaks(src string) string {
	var parts []string
	last := func() string {
		if len(parts) == 0 {
			return ""
		}
		return parts[len(parts)-1]
	}
	lineBreak := func(force bool) {
		if len(parts) == 0 {
			return
		}
		if force || last() != "\n" {
			parts = append(parts, "\n")
		}
	}
	skip := false
	z := html.NewTokenizer(strings.NewReader(src))
loop:
	for {
		switch z.Next() {
		case html.ErrorToken:
			break loop
		case html.StartTagToken, html.SelfClosingTagToken:
			nameRaw, hasAttr := z.TagName()
			name := string(nameRaw)
			if name == "script" || name == "style" {
				skip = true
				continue
			}
			if skip {
				continue
			}
			switch {
			case name == "br":
				lineBreak(true)
			case blockTextTags[name]:
				lineBreak(false)
				for hasAttr {
					var key, val []byte
					key, val, hasAttr = z.TagAttr()
					if string(key) == "data-smartmail" && string(val) == "gmail_signature" {
						lineBreak(true)
					}
				}
			case name == "td" || name == "th":
				if l := last(); l != "" && !strings.HasSuffix(l, " ") && !strings.HasSuffix(l, "\n") {
					parts = append(parts, " ")
				}
			}
		case html.EndTagToken:
			nameRaw, _ := z.TagName()
			name := string(nameRaw)
			if name == "script" || name == "style" {
				skip = false
			} else if blockTextTags[name] && !skip {
				lineBreak(false)
			}
		case html.TextToken:
			if skip {
				continue
			}
			normalized := whitespaceRun.ReplaceAllString(string(z.Text()), " ")
			if normalized == " " && (len(parts) == 0 || last() == "\n") {
				continue
			}
			if normalized != "" {
				parts = append(parts, normalized)
			}
		}
	}
	lines := strings.Split(strings.Join(parts, ""), "\n")
	for i, line := range lines {
		lines[i] = strings.Join(strings.Fields(line), " ")
	}
	text := blankLines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n")
	return strings.TrimSpace(text)
}

var textURL = regexp.MustCompile(`(?i)https?://[^\s<>"]+`)

// formatHTMLLinks lists the http(s) anchors of htmlBody missing from
// knownText, at most limit characters (negative: no limit).
func formatHTMLLinks(htmlBody, knownText string, limit int) string {
	if htmlBody == "" {
		return ""
	}
	var order []string
	links := map[string]string{}
	href := ""
	active := false
	var text strings.Builder
	flush := func() {
		if active {
			if links[href] == "" {
				if _, seen := links[href]; !seen {
					order = append(order, href)
				}
				links[href] = strings.Join(strings.Fields(text.String()), " ")
			}
		}
		active = false
		href = ""
		text.Reset()
	}
	z := html.NewTokenizer(strings.NewReader(htmlBody))
loop:
	for {
		switch z.Next() {
		case html.ErrorToken:
			break loop
		case html.StartTagToken, html.SelfClosingTagToken:
			nameRaw, hasAttr := z.TagName()
			name := string(nameRaw)
			if name == "br" && active {
				text.WriteByte(' ')
			}
			if name != "a" {
				continue
			}
			flush()
			for hasAttr {
				var key, val []byte
				key, val, hasAttr = z.TagAttr()
				if string(key) == "href" {
					h := strings.TrimSpace(strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(string(val)))
					lower := strings.ToLower(h)
					if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
						href, active = h, true
					}
				}
			}
		case html.EndTagToken:
			if nameRaw, _ := z.TagName(); string(nameRaw) == "a" {
				flush()
			}
		case html.TextToken:
			if active {
				text.Write(z.Text())
			}
		}
	}
	flush()
	shown := map[string]bool{}
	for _, token := range textURL.FindAllString(knownText, -1) {
		shown[token] = true
		shown[strings.TrimRight(token, ".,;:!?)]")] = true
	}
	var lines []string
	for _, u := range order {
		if shown[u] {
			continue
		}
		if t := links[u]; t != "" && t != u {
			lines = append(lines, "- "+t+": "+u)
		} else {
			lines = append(lines, "- "+u)
		}
	}
	if limit >= 0 {
		kept, size := 0, 0
		for _, line := range lines {
			size += utf8.RuneCountInString(line) + 1
			if size <= limit {
				kept++
			}
		}
		if kept < len(lines) {
			lines = append(lines[:kept:kept], "["+strconv.Itoa(len(lines)-kept)+" more links omitted]")
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n\n--- LINKS ---\n" + strings.Join(lines, "\n")
}

var lowValuePlaceholders = []string{"your client does not support html", "view this email in your browser", "open this email in your browser"}
var lowValueFooterMarkers = []string{"mailing list", "mailman/listinfo", "unsubscribe", "list-unsubscribe", "manage preferences"}

const lowValueHTMLDiffMin = 80

// formatBodyContent picks and formats a message body (_format_body_content).
// limit < 0 keeps the whole body.
func formatBodyContent(textBody, htmlBody, bodyFormat string, includeLinks bool, limit int) string {
	if bodyFormat == "html" {
		h := strings.TrimSpace(htmlBody)
		if h != "" {
			if limit >= 0 {
				return truncateRunes(h, limit)
			}
			return h
		}
		if t := strings.TrimSpace(textBody); t != "" {
			return t
		}
		return "[No readable content found]"
	}
	textStripped := strings.TrimSpace(textBody)
	htmlStripped := strings.TrimSpace(htmlBody)
	htmlText := ""
	if htmlStripped != "" {
		htmlText = strings.TrimSpace(htmlToText(htmlStripped))
	}
	plainLower := strings.ToLower(strings.Join(strings.Fields(textStripped), " "))
	htmlLower := strings.ToLower(strings.Join(strings.Fields(htmlText), " "))
	plainLen, htmlLen := utf8.RuneCountInString(plainLower), utf8.RuneCountInString(htmlLower)
	lowValue := false
	if plainLower != "" {
		for _, m := range lowValuePlaceholders {
			lowValue = lowValue || strings.Contains(plainLower, m)
		}
		if !lowValue && htmlLen >= plainLen+lowValueHTMLDiffMin {
			for _, m := range lowValueFooterMarkers {
				lowValue = lowValue || strings.Contains(plainLower, m)
			}
			lowValue = lowValue || strings.HasSuffix(htmlLower, plainLower)
		}
	}
	useHTML := htmlText != "" && (textStripped == "" || strings.Contains(textStripped, "<!--") || lowValue)
	var content string
	switch {
	case useHTML:
		content = htmlText
		if limit >= 0 {
			content = truncateRunes(htmlText, limit)
		}
	case textStripped != "":
		content = textBody
	default:
		content = "[No readable content found]"
	}
	if includeLinks {
		content += formatHTMLLinks(htmlStripped, content, limit)
	}
	return content
}

// escapeBody escapes text for HTML the way Gmail does (&#39; for ').
func escapeBody(text string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;").Replace(text)
}

var edgeSpaces = regexp.MustCompile(`^ +| +$| {2,}`)

// expandTabs replaces tabs with spaces to the next multiple of eight columns.
func expandTabs(line string) string {
	if !strings.Contains(line, "\t") {
		return line
	}
	var b strings.Builder
	col := 0
	for _, r := range line {
		if r == '\t' {
			n := 8 - col%8
			b.WriteString(strings.Repeat(" ", n))
			col += n
			continue
		}
		b.WriteRune(r)
		col++
	}
	return b.String()
}

// plainBodyToHTML renders plain text as Gmail's per-line <div> HTML.
func plainBodyToHTML(text string) string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	var b strings.Builder
	for _, line := range strings.Split(text, "\n") {
		line = expandTabs(line)
		if line == "" {
			b.WriteString("<div><br></div>")
			continue
		}
		escaped := edgeSpaces.ReplaceAllStringFunc(escapeBody(line), func(m string) string {
			return strings.Repeat("&nbsp;", len(m))
		})
		b.WriteString("<div>" + escaped + "</div>")
	}
	return b.String()
}

// rtlRune reports whether r belongs to a right-to-left script (bidi class R
// or AL).
func rtlRune(r rune) bool {
	switch {
	case r >= 0x0590 && r <= 0x08FF, r >= 0xFB1D && r <= 0xFDFF, r >= 0xFE70 && r <= 0xFEFF,
		r >= 0x10800 && r <= 0x10FFF, r >= 0x1E800 && r <= 0x1EFFF:
		return unicode.IsLetter(r)
	}
	return false
}

// baseTextDirection is "rtl" when the first strong character is
// right-to-left, else "ltr".
func baseTextDirection(text string) string {
	for _, r := range text {
		if rtlRune(r) {
			return "rtl"
		}
		if unicode.IsLetter(r) {
			return "ltr"
		}
	}
	return "ltr"
}

func newMessageHTML(body, direction string) string {
	return `<div dir="` + direction + `">` + body + `</div>`
}

var htmlBlockTags = map[string]bool{
	"address": true, "aside": true, "fieldset": true, "figure": true, "footer": true, "header": true,
	"main": true, "nav": true, "p": true, "div": true, "br": true, "hr": true, "ul": true, "ol": true,
	"li": true, "dl": true, "dt": true, "dd": true, "table": true, "thead": true, "tbody": true,
	"tfoot": true, "tr": true, "td": true, "th": true, "blockquote": true, "pre": true, "h1": true,
	"h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "html": true, "head": true, "title": true,
	"meta": true, "link": true, "body": true, "center": true, "section": true, "article": true,
}
var htmlVoidTags = map[string]bool{"area": true, "br": true, "col": true, "embed": true, "hr": true, "img": true,
	"input": true, "link": true, "meta": true, "wbr": true}

var htmlTag = regexp.MustCompile(`<\s*(/?)\s*([a-zA-Z][a-zA-Z0-9]*)(?:"[^"]*"|'[^']*'|[^'">])*>`)
var htmlRawText = regexp.MustCompile(`(?i)<\s*(?:pre|style|script|textarea)\b`)

// splitNewlineRuns splits s into alternating text and newline-run pieces;
// odd indexes are newline runs, as Python's re.split with one group.
func splitNewlineRuns(s string) []string {
	var pieces []string
	start := 0
	for i := 0; i < len(s); {
		if s[i] == '\n' || (s[i] == '\r' && i+1 < len(s) && s[i+1] == '\n') {
			j := i
			for j < len(s) {
				if s[j] == '\n' {
					j++
				} else if s[j] == '\r' && j+1 < len(s) && s[j+1] == '\n' {
					j += 2
				} else {
					break
				}
			}
			pieces = append(pieces, s[start:i], s[i:j])
			start, i = j, j
			continue
		}
		i++
	}
	return append(pieces, s[start:])
}

// htmlNewlinesToBr turns newlines between content into <br> tags while
// leaving formatting whitespace alone (html_newlines_to_br).
func htmlNewlinesToBr(body string) string {
	if body == "" || !strings.Contains(body, "\n") || htmlRawText.MatchString(body) {
		return body
	}
	type token struct {
		tag             bool
		raw             string
		edgeAfter, edge bool
	}
	var tokens []token
	pos := 0
	for _, m := range htmlTag.FindAllStringSubmatchIndex(body, -1) {
		if m[0] > pos {
			tokens = append(tokens, token{raw: body[pos:m[0]]})
		}
		closing := m[3] > m[2]
		name := strings.ToLower(body[m[4]:m[5]])
		block := htmlBlockTags[name]
		opensInline := !closing && !htmlVoidTags[name]
		tokens = append(tokens, token{tag: true, raw: body[m[0]:m[1]], edgeAfter: block || opensInline, edge: block || closing})
		pos = m[1]
	}
	if pos < len(body) {
		tokens = append(tokens, token{raw: body[pos:]})
	}
	var out strings.Builder
	for i, t := range tokens {
		if t.tag {
			out.WriteString(t.raw)
			continue
		}
		prevEdge := i == 0 || tokens[i-1].edgeAfter
		nextEdge := i+1 == len(tokens) || tokens[i+1].edge
		pieces := splitNewlineRuns(t.raw)
		first, last := len(pieces), -1
		for k, p := range pieces {
			if strings.TrimSpace(p) != "" {
				if first == len(pieces) {
					first = k
				}
				last = k
			}
		}
		for k, p := range pieces {
			if k%2 == 0 {
				out.WriteString(p)
				continue
			}
			indented := pieces[k+1] != ""
			if (k < first && prevEdge) || (k > last && (nextEdge || indented)) {
				out.WriteString(p)
				continue
			}
			out.WriteString(strings.Repeat("<br>", min(strings.Count(p, "\n"), 2)) + "\n")
		}
	}
	return out.String()
}

var escapedHTMLOpeningTag = regexp.MustCompile(`(?i)^\s*&(?:lt|#0*60|#x0*3c);\s*[A-Za-z][A-Za-z0-9-]*(?:\s+[^<>\s][^<>]*|\s*(?:/\s*)?)(?:>|&(?:gt|#0*62|#x0*3e);)`)
var rawHTMLTag = regexp.MustCompile(`<\s*/?\s*[A-Za-z][A-Za-z0-9-]*(?:\s|/|>)`)

// rejectEscapedHTMLBody refuses an html body whose markup is entity-escaped.
func rejectEscapedHTMLBody(body, bodyFormat string) error {
	if body == "" || bodyFormat != "html" || !escapedHTMLOpeningTag.MatchString(body) || rawHTMLTag.MatchString(body) {
		return nil
	}
	return userErrorf("body_format='html' but the body's markup is HTML-entity-escaped " +
		"(e.g. '&lt;div&gt;'), so the recipient would see the tags as literal " +
		"text. Resend with real markup such as '<div>'. To show escaped text " +
		"on purpose, wrap the body in a real tag such as '<p>...</p>'.")
}

// leadingDirDiv finds the dir attribute value of a body that opens with a
// <div ... dir=...> container and returns its byte range.
func leadingDirDiv(body string) (start, end int, ok bool) {
	i := 0
	for i < len(body) && isSpace(body[i]) {
		i++
	}
	if !strings.HasPrefix(strings.ToLower(body[i:]), "<div") {
		return 0, 0, false
	}
	i += 4
	for {
		j := i
		for j < len(body) && isSpace(body[j]) {
			j++
		}
		if j == i || j >= len(body) {
			return 0, 0, false
		}
		i = j
		nameStart := i
		for i < len(body) && !isSpace(body[i]) && !strings.ContainsRune("\"'>/=", rune(body[i])) {
			i++
		}
		if i == nameStart {
			return 0, 0, false
		}
		name := strings.ToLower(body[nameStart:i])
		k := i
		for k < len(body) && isSpace(body[k]) {
			k++
		}
		if k < len(body) && body[k] == '=' {
			k++
			for k < len(body) && isSpace(body[k]) {
				k++
			}
			vStart := k
			vEnd := attrValueEnd(body, k)
			if vEnd < 0 {
				return 0, 0, false
			}
			if name == "dir" {
				return vStart, vEnd, true
			}
			i = vEnd
			continue
		}
		if name == "dir" {
			return 0, 0, false
		}
	}
}

func attrValueEnd(s string, k int) int {
	if k >= len(s) {
		return -1
	}
	switch s[k] {
	case '"', '\'':
		if e := strings.IndexByte(s[k+1:], s[k]); e >= 0 {
			return k + 1 + e + 1
		}
		return -1
	}
	e := k
	for e < len(s) && !isSpace(s[e]) && !strings.ContainsRune("\"'=<>`", rune(s[e])) {
		e++
	}
	if e == k {
		return -1
	}
	return e
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

// forceLeadingDir points a body's own leading <div dir=...> at direction.
func forceLeadingDir(body, direction string) string {
	start, end, ok := leadingDirDiv(body)
	if !ok {
		return body
	}
	return body[:start] + `"` + direction + `"` + body[end:]
}

func resolveDirection(direction, text string) string {
	if direction == "auto" || direction == "" {
		return baseTextDirection(text)
	}
	return direction
}

// deriveWebBodies returns the text/plain and text/html parts of a Gmail-web
// compose (_derive_web_bodies).
func deriveWebBodies(body, bodyFormat, direction string) (string, string) {
	if bodyFormat != "html" {
		return body, newMessageHTML(plainBodyToHTML(body), resolveDirection(direction, body))
	}
	plain := htmlToTextPreservingBreaks(body)
	if _, _, ok := leadingDirDiv(body); !ok {
		return plain, newMessageHTML(body, resolveDirection(direction, plain))
	}
	if direction == "auto" || direction == "" {
		return plain, body
	}
	return plain, forceLeadingDir(body, direction)
}

var marginBlockTags = map[string]bool{"blockquote": true, "dl": true, "figure": true, "h1": true, "h2": true, "h3": true,
	"h4": true, "h5": true, "h6": true, "ol": true, "p": true, "pre": true, "ul": true}
var trailingBreak = regexp.MustCompile(`(?i)<[bh]r\b[^<>]*>\s*$`)
var restyledMargin = regexp.MustCompile(`(?i)<style\b[^<>]*>[^<]*margin|<(?:blockquote|dl|figure|h1|h2|h3|h4|h5|h6|ol|p|pre|ul)\b[^<>]*margin`)
var endTag = regexp.MustCompile(`^</([a-zA-Z][a-zA-Z0-9]*)\s*>\s*$`)

// htmlSignatureSeparator leaves one blank line between an HTML body and its
// signature.
func htmlSignatureSeparator(body string) string {
	body = strings.TrimRightFunc(body, unicode.IsSpace)
	for strings.HasSuffix(body, "-->") {
		start := strings.LastIndex(body, "<!--")
		if start < 0 {
			break
		}
		body = strings.TrimRightFunc(body[:start], unicode.IsSpace)
	}
	if body == "" {
		return ""
	}
	if trailingBreak.MatchString(body) {
		return "<br>"
	}
	closed := map[string]bool{}
	end := len(body)
	for {
		start := strings.LastIndex(body[:end], "</")
		if start < 0 {
			break
		}
		m := endTag.FindStringSubmatch(body[start:end])
		if m == nil {
			break
		}
		closed[strings.ToLower(m[1])] = true
		end = start
	}
	for tag := range closed {
		if marginBlockTags[tag] && !restyledMargin.MatchString(body) {
			return ""
		}
	}
	for tag := range closed {
		if blockTextTags[tag] {
			return "<br>"
		}
	}
	return "<br><br>"
}

// appendSignature adds the Gmail signature to a body in its format.
func appendSignature(body, bodyFormat, signatureHTML string) string {
	if strings.TrimSpace(signatureHTML) == "" {
		return body
	}
	if bodyFormat == "html" {
		return body + htmlSignatureSeparator(body) + `<div data-smartmail="gmail_signature"><div dir="ltr">` + signatureHTML + `</div></div>`
	}
	sig := strings.TrimSpace(htmlToTextPreservingBreaks(signatureHTML))
	if sig == "" {
		return body
	}
	if strings.TrimSpace(body) != "" {
		return body + "\n\n" + sig
	}
	return body + sig
}
