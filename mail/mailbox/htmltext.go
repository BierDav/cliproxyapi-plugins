package mailbox

import (
	"regexp"
	"strconv"
	"strings"
)

// htmlToVisibleText converts an HTML mail body to the text a human sees in a
// mail client. Anything a client would not render (hidden elements,
// comments, scripts, styles, template/noscript) is dropped and counted, so
// the response can warn that hidden text was removed. Port of mailbox-mcp's
// src/security/html-text.ts.

var (
	voidElements    = setOf("br", "hr", "img", "input", "meta", "link", "area", "base", "col", "embed", "source", "track", "wbr")
	dropWithContent = setOf("script", "style", "head", "template", "noscript", "title", "svg", "iframe", "object")
	blockElements   = setOf("p", "div", "br", "tr", "li", "h1", "h2", "h3", "h4", "h5", "h6", "table", "blockquote", "hr", "ul", "ol", "pre", "section", "article", "header", "footer", "center", "dd", "dt", "address")
	cellElements    = setOf("td", "th")
)

func setOf(items ...string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, s := range items {
		m[s] = true
	}
	return m
}

type rgb [3]int

var namedColors = map[string]rgb{
	"white": {255, 255, 255}, "black": {0, 0, 0}, "red": {255, 0, 0}, "green": {0, 128, 0}, "blue": {0, 0, 255},
	"yellow": {255, 255, 0}, "gray": {128, 128, 128}, "grey": {128, 128, 128}, "silver": {192, 192, 192},
	"transparent": {-1, -1, -1}, "ivory": {255, 255, 240}, "snow": {255, 250, 250}, "whitesmoke": {245, 245, 245},
	"ghostwhite": {248, 248, 255}, "floralwhite": {255, 250, 240}, "aliceblue": {240, 248, 255},
}

type styleFacts struct {
	hidden     bool
	color      *rgb
	background *rgb
}

type openElement struct {
	tag        string
	hidden     bool
	background *rgb
}

var (
	importantSuffix = regexp.MustCompile(`\s*!important\s*$`)
	hexColor        = regexp.MustCompile(`^#([0-9a-f]{3,8})$`)
	rgbColor        = regexp.MustCompile(`^rgba?\(\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)`)
	leadingNumber   = regexp.MustCompile(`^(-?\d*\.?\d+)`)
	numberPrefix    = regexp.MustCompile(`^[-\d.\s]+`)
	cssComment      = regexp.MustCompile(`(?s)/\*.*?\*/`)
	cssRule         = regexp.MustCompile(`([^{}]+)\{([^{}]*)\}`)
	classSelector   = regexp.MustCompile(`(?i)^([a-z0-9-]*)\.([\w-]+)$`)
	idSelector      = regexp.MustCompile(`(?i)^([a-z0-9-]*)#([\w-]+)$`)
	tagSelector     = regexp.MustCompile(`(?i)^([a-z][a-z0-9]*)$`)
	attributeRe     = regexp.MustCompile(`([^\s=/]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+)))?`)
	entityRe        = regexp.MustCompile(`(?i)&(#x[0-9a-f]+|#\d+|[a-z][a-z0-9]*);`)
	spaceRun        = regexp.MustCompile(`\s+`)
	styleBlock      = regexp.MustCompile(`(?is)<style\b[^>]*>(.*?)</style\s*>`)
	tagRe           = regexp.MustCompile(`^<(/?)([a-zA-Z][a-zA-Z0-9:-]*)([^>]*)>`)
	anyTag          = regexp.MustCompile(`<[^>]*>`)
	closeA          = regexp.MustCompile(`(?i)</a\s*>`)
	httpOrMailto    = regexp.MustCompile(`(?i)^(https?:|mailto:)`)
	blankRun        = regexp.MustCompile(`[ \t]+`)
	manyNewlines    = regexp.MustCompile(`\n{3,}`)
	trailingSlash   = regexp.MustCompile(`/\s*$`)
)

func parseColor(raw string) *rgb {
	if raw == "" {
		return nil
	}
	v := importantSuffix.ReplaceAllString(strings.ToLower(strings.TrimSpace(raw)), "")
	if c, ok := namedColors[v]; ok {
		return &c
	}
	if m := hexColor.FindStringSubmatch(v); m != nil {
		h := m[1]
		hexByte := func(s string) int { n, _ := strconv.ParseUint(s, 16, 8); return int(n) }
		switch len(h) {
		case 3, 4:
			return &rgb{hexByte(h[0:1] + h[0:1]), hexByte(h[1:2] + h[1:2]), hexByte(h[2:3] + h[2:3])}
		case 6, 8:
			return &rgb{hexByte(h[0:2]), hexByte(h[2:4]), hexByte(h[4:6])}
		}
		return nil
	}
	if m := rgbColor.FindStringSubmatch(v); m != nil {
		r, _ := strconv.Atoi(m[1])
		g, _ := strconv.Atoi(m[2])
		b, _ := strconv.Atoi(m[3])
		return &rgb{r, g, b}
	}
	return nil
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func sameColor(a, b rgb) bool {
	if a[0] < 0 || b[0] < 0 {
		return false
	}
	return abs(a[0]-b[0]) <= 24 && abs(a[1]-b[1]) <= 24 && abs(a[2]-b[2]) <= 24
}

func parseDeclarations(style string) map[string]string {
	out := map[string]string{}
	for _, decl := range strings.Split(style, ";") {
		idx := strings.IndexByte(decl, ':')
		if idx < 0 {
			continue
		}
		out[strings.ToLower(strings.TrimSpace(decl[:idx]))] = strings.TrimSpace(decl[idx+1:])
	}
	return out
}

func numberOf(value string) (float64, bool) {
	m := leadingNumber.FindStringSubmatch(strings.TrimSpace(value))
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	return n, err == nil
}

func factsFromDeclarations(decls map[string]string) styleFacts {
	var facts styleFacts
	if strings.HasPrefix(strings.ToLower(decls["display"]), "none") ||
		strings.HasPrefix(strings.ToLower(decls["visibility"]), "hidden") ||
		strings.HasPrefix(strings.ToLower(decls["mso-hide"]), "all") {
		facts.hidden = true
	}
	if n, ok := numberOf(decls["opacity"]); ok && n <= 0.05 {
		facts.hidden = true
	}
	if fontSize := decls["font-size"]; fontSize != "" {
		if n, ok := numberOf(fontSize); ok {
			unit := strings.ToLower(numberPrefix.ReplaceAllString(fontSize, ""))
			switch {
			case n == 0:
				facts.hidden = true
			case (unit == "px" || unit == "pt") && n <= 1:
				facts.hidden = true
			case (unit == "em" || unit == "rem") && n <= 0.1:
				facts.hidden = true
			case unit == "%" && n <= 5:
				facts.hidden = true
			}
		}
	}
	if strings.ToLower(decls["overflow"]) == "hidden" {
		for _, prop := range []string{"max-height", "height", "width", "max-width"} {
			if n, ok := numberOf(decls[prop]); ok && n <= 0 {
				facts.hidden = true
			}
		}
	}
	if n, ok := numberOf(decls["text-indent"]); ok && n <= -999 {
		facts.hidden = true
	}
	if strings.ToLower(decls["position"]) == "absolute" {
		for _, prop := range []string{"left", "top"} {
			if n, ok := numberOf(decls[prop]); ok && n <= -999 {
				facts.hidden = true
			}
		}
	}
	facts.color = parseColor(decls["color"])
	facts.background = parseColor(decls["background-color"])
	if facts.background == nil {
		if fields := strings.Fields(decls["background"]); len(fields) > 0 {
			facts.background = parseColor(fields[0])
		}
	}
	return facts
}

type styleRule struct {
	kind, key, tag string
	facts          styleFacts
}

func parseStylesheet(css string, into []styleRule) []styleRule {
	body := cssComment.ReplaceAllString(css, "")
	for _, m := range cssRule.FindAllStringSubmatch(body, -1) {
		facts := factsFromDeclarations(parseDeclarations(m[2]))
		if !facts.hidden && facts.color == nil && facts.background == nil {
			continue
		}
		for _, selector := range strings.Split(m[1], ",") {
			fields := strings.Fields(selector)
			simple := ""
			if len(fields) > 0 {
				simple = fields[len(fields)-1]
			}
			if c := classSelector.FindStringSubmatch(simple); c != nil {
				into = append(into, styleRule{kind: "class", key: c[2], tag: strings.ToLower(c[1]), facts: facts})
			} else if c := idSelector.FindStringSubmatch(simple); c != nil {
				into = append(into, styleRule{kind: "id", key: c[2], tag: strings.ToLower(c[1]), facts: facts})
			} else if c := tagSelector.FindStringSubmatch(simple); c != nil {
				into = append(into, styleRule{kind: "tag", key: strings.ToLower(c[1]), facts: facts})
			}
		}
	}
	return into
}

func parseAttributes(raw string) map[string]string {
	attrs := map[string]string{}
	for _, m := range attributeRe.FindAllStringSubmatch(raw, -1) {
		attrs[strings.ToLower(m[1])] = m[2] + m[3] + m[4]
	}
	return attrs
}

func mergeFacts(target *styleFacts, extra styleFacts) {
	if extra.hidden {
		target.hidden = true
	}
	if extra.color != nil {
		target.color = extra.color
	}
	if extra.background != nil {
		target.background = extra.background
	}
}

func elementFacts(tag string, attrs map[string]string, rules []styleRule) styleFacts {
	var facts styleFacts
	classes := map[string]bool{}
	for _, c := range strings.Fields(attrs["class"]) {
		classes[c] = true
	}
	id, hasID := attrs["id"]
	for _, rule := range rules {
		if rule.tag != "" && rule.tag != tag {
			continue
		}
		switch {
		case rule.kind == "tag" && rule.key == tag,
			rule.kind == "class" && classes[rule.key],
			rule.kind == "id" && hasID && id == rule.key:
			mergeFacts(&facts, rule.facts)
		}
	}
	if _, ok := attrs["hidden"]; ok {
		facts.hidden = true
	}
	if strings.ToLower(attrs["aria-hidden"]) == "true" {
		facts.hidden = true
	}
	if bg := parseColor(attrs["bgcolor"]); bg != nil {
		facts.background = bg
	}
	if c := parseColor(attrs["color"]); c != nil {
		facts.color = c
	}
	if style := attrs["style"]; style != "" {
		mergeFacts(&facts, factsFromDeclarations(parseDeclarations(style)))
	}
	return facts
}

var entities = map[string]string{
	"amp": "&", "lt": "<", "gt": ">", "quot": `"`, "apos": "'", "nbsp": " ", "copy": "©", "reg": "®",
	"hellip": "…", "mdash": "—", "ndash": "–", "lsquo": "‘", "rsquo": "’", "ldquo": "“", "rdquo": "”",
	"euro": "€", "pound": "£", "yen": "¥", "trade": "™", "bull": "•", "middot": "·", "zwnj": "", "zwj": "", "shy": "",
}

func decodeEntities(text string) string {
	return entityRe.ReplaceAllStringFunc(text, func(whole string) string {
		ref := whole[1 : len(whole)-1]
		if ref[0] == '#' {
			var code int64
			var err error
			if len(ref) > 1 && (ref[1] == 'x' || ref[1] == 'X') {
				code, err = strconv.ParseInt(ref[2:], 16, 32)
			} else {
				code, err = strconv.ParseInt(ref[1:], 10, 32)
			}
			if err != nil || code < 0 || code > 0x10ffff {
				return whole
			}
			return string(rune(code))
		}
		if named, ok := entities[strings.ToLower(ref)]; ok {
			return named
		}
		return whole
	})
}

func collapse(text string) string {
	return spaceRun.ReplaceAllString(decodeEntities(text), " ")
}

func visibleLength(text string) int {
	return len([]rune(strings.TrimSpace(collapse(text))))
}

func htmlToVisibleText(html string) (string, int) {
	var rules []styleRule
	for _, m := range styleBlock.FindAllStringSubmatch(html, -1) {
		rules = parseStylesheet(m[1], rules)
	}

	var stack []openElement
	var out []byte
	hiddenChars := 0
	pos := 0

	endsWithNewline := func() bool { return len(out) > 0 && out[len(out)-1] == '\n' }
	currentlyHidden := func() bool { return len(stack) > 0 && stack[len(stack)-1].hidden }
	push := func(text string) {
		if text == "" {
			return
		}
		if strings.TrimSpace(text) == "" && (len(out) == 0 || endsWithNewline()) {
			return
		}
		out = append(out, text...)
	}
	newline := func() {
		if len(out) > 0 && !endsWithNewline() {
			out = append(out, '\n')
		}
	}
	currentBackground := func() rgb {
		for i := len(stack) - 1; i >= 0; i-- {
			if bg := stack[i].background; bg != nil {
				return *bg
			}
		}
		return rgb{255, 255, 255}
	}
	emitText := func(raw string) {
		if raw == "" {
			return
		}
		if currentlyHidden() {
			hiddenChars += visibleLength(raw)
			return
		}
		push(collapse(raw))
	}

	for pos < len(html) {
		lt := strings.IndexByte(html[pos:], '<')
		if lt < 0 {
			emitText(html[pos:])
			break
		}
		lt += pos
		emitText(html[pos:lt])
		rest := html[lt:]

		switch {
		case strings.HasPrefix(rest, "<!--"):
			end := strings.Index(html[lt+4:], "-->")
			if end < 0 {
				hiddenChars += visibleLength(html[lt+4:])
				pos = len(html)
			} else {
				hiddenChars += visibleLength(html[lt+4 : lt+4+end])
				pos = lt + 4 + end + 3
			}
			continue
		case strings.HasPrefix(rest, "<![CDATA["):
			end := strings.Index(rest, "]]>")
			if end < 0 {
				pos = len(html)
			} else {
				pos = lt + end + 3
			}
			continue
		case strings.HasPrefix(rest, "<!"), strings.HasPrefix(rest, "<?"):
			end := strings.IndexByte(rest, '>')
			if end < 0 {
				pos = len(html)
			} else {
				pos = lt + end + 1
			}
			continue
		}

		m := tagRe.FindStringSubmatch(rest)
		if m == nil {
			emitText("<")
			pos = lt + 1
			continue
		}
		whole, slash, rawAttrs := m[0], m[1], m[3]
		tag := strings.ToLower(m[2])
		pos = lt + len(whole)

		if slash != "" {
			wasHidden := currentlyHidden()
			for i := len(stack) - 1; i >= 0; i-- {
				if stack[i].tag == tag {
					wasHidden = stack[i].hidden
					stack = stack[:i]
					break
				}
			}
			if wasHidden {
				continue
			}
			if blockElements[tag] {
				newline()
			} else if cellElements[tag] {
				push("\t")
			}
			continue
		}

		if dropWithContent[tag] {
			closeRe := regexp.MustCompile(`(?i)</` + regexp.QuoteMeta(tag) + `\s*>`)
			after := html[pos:]
			loc := closeRe.FindStringIndex(after)
			inner := after
			if loc != nil {
				inner = after[:loc[0]]
			}
			if tag == "template" || tag == "noscript" {
				hiddenChars += visibleLength(anyTag.ReplaceAllString(inner, " "))
			}
			if loc != nil {
				pos += loc[1]
			} else {
				pos = len(html)
			}
			continue
		}

		attrs := parseAttributes(trailingSlash.ReplaceAllString(rawAttrs, ""))
		facts := elementFacts(tag, attrs, rules)
		hidden := currentlyHidden() || facts.hidden
		background := currentBackground()
		if facts.background != nil {
			background = *facts.background
		}
		if !hidden && facts.color != nil && sameColor(*facts.color, background) {
			hidden = true
		}

		if tag == "br" {
			if !hidden {
				out = append(out, '\n')
			}
			continue
		}
		if blockElements[tag] && !hidden {
			newline()
		}
		if tag == "img" && !hidden {
			if alt := attrs["alt"]; alt != "" {
				push("[image: " + collapse(alt) + "]")
			}
		}
		if tag == "a" && !hidden {
			href := strings.TrimSpace(attrs["href"])
			if httpOrMailto.MatchString(href) {
				after := html[pos:]
				loc := closeA.FindStringIndex(after)
				innerHTML := after
				if loc != nil {
					innerHTML = after[:loc[0]]
				}
				innerText := strings.TrimSpace(collapse(anyTag.ReplaceAllString(innerHTML, " ")))
				if innerText != "" && !strings.Contains(innerText, href) {
					push(innerText + " (" + href + ")")
					if loc != nil {
						pos += loc[1]
					} else {
						pos = len(html)
					}
					continue
				}
			}
		}
		if voidElements[tag] || strings.HasSuffix(strings.TrimSpace(rawAttrs), "/") {
			continue
		}
		stack = append(stack, openElement{tag: tag, hidden: hidden, background: facts.background})
	}

	lines := strings.Split(string(out), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(blankRun.ReplaceAllStringFunc(line, func(m string) string {
			if strings.Contains(m, "\t") {
				return "  "
			}
			return " "
		}))
	}
	text := strings.TrimSpace(manyNewlines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
	return text, hiddenChars
}
