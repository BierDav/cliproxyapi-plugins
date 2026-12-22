package gws

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Helpers that reproduce Python formatting used in workspace-mcp's output.

// jobj is a JSON object whose values stay raw, so nested values can be
// re-encoded in their original key order.
type jobj map[string]json.RawMessage

func (o jobj) has(key string) bool { _, ok := o[key]; return ok }

// str returns the string at key and whether it is a JSON string.
func (o jobj) str(key string) (string, bool) {
	raw, ok := o[key]
	if !ok {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// s returns the string at key, or def when absent or not a string.
func (o jobj) s(key, def string) string {
	if v, ok := o.str(key); ok {
		return v
	}
	return def
}

func (o jobj) obj(key string) jobj {
	var out jobj
	if raw, ok := o[key]; ok && json.Unmarshal(raw, &out) == nil {
		return out
	}
	return nil
}

func (o jobj) objs(key string) []jobj {
	var out []jobj
	if raw, ok := o[key]; ok {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

func (o jobj) strs(key string) []string {
	var out []string
	if raw, ok := o[key]; ok {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

func (o jobj) boolean(key string) bool {
	var b bool
	if raw, ok := o[key]; ok {
		_ = json.Unmarshal(raw, &b)
	}
	return b
}

func (o jobj) integer(key string) int64 {
	var n json.Number
	if raw, ok := o[key]; ok && json.Unmarshal(raw, &n) == nil {
		if v, err := n.Int64(); err == nil {
			return v
		}
		if f, err := n.Float64(); err == nil {
			return int64(f)
		}
	}
	return 0
}

// pyValue renders a JSON value the way a Python f-string shows the decoded
// value (strings bare, null as None, true as True).
func pyValue(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return pyRepr(raw)
}

// orderedKeys returns the keys of a JSON object in document order.
func orderedKeys(raw json.RawMessage) []string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return keys
		}
		keys = append(keys, tok.(string))
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return keys
		}
	}
	return keys
}

// pyDumps re-encodes JSON like Python's json.dumps: ", " and ": "
// separators, original key order, and \u escapes for non-ASCII when
// ensureASCII is set.
func pyDumps(raw json.RawMessage, ensureASCII bool) string {
	var b strings.Builder
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := pyWrite(&b, dec, ensureASCII, pyJSON); err != nil {
		return string(raw)
	}
	return b.String()
}

// pyRepr renders JSON as Python's repr() of the decoded value.
func pyRepr(raw json.RawMessage) string {
	var b strings.Builder
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := pyWrite(&b, dec, false, pyReprStyle); err != nil {
		return string(raw)
	}
	return b.String()
}

type pyStyle int

const (
	pyJSON pyStyle = iota
	pyReprStyle
)

func pyWrite(b *strings.Builder, dec *json.Decoder, ascii bool, style pyStyle) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			b.WriteByte('{')
			first := true
			for dec.More() {
				if !first {
					b.WriteString(", ")
				}
				first = false
				key, err := dec.Token()
				if err != nil {
					return err
				}
				writePyString(b, key.(string), ascii, style)
				b.WriteString(": ")
				if err := pyWrite(b, dec, ascii, style); err != nil {
					return err
				}
			}
			if _, err := dec.Token(); err != nil {
				return err
			}
			b.WriteByte('}')
		case '[':
			b.WriteByte('[')
			first := true
			for dec.More() {
				if !first {
					b.WriteString(", ")
				}
				first = false
				if err := pyWrite(b, dec, ascii, style); err != nil {
					return err
				}
			}
			if _, err := dec.Token(); err != nil {
				return err
			}
			b.WriteByte(']')
		}
	case string:
		writePyString(b, v, ascii, style)
	case json.Number:
		b.WriteString(v.String())
	case bool:
		switch {
		case style == pyReprStyle && v:
			b.WriteString("True")
		case style == pyReprStyle:
			b.WriteString("False")
		default:
			b.WriteString(strconv.FormatBool(v))
		}
	case nil:
		if style == pyReprStyle {
			b.WriteString("None")
		} else {
			b.WriteString("null")
		}
	}
	return nil
}

func writePyString(b *strings.Builder, s string, ascii bool, style pyStyle) {
	if style == pyReprStyle {
		quote := byte('\'')
		if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
			quote = '"'
		}
		b.WriteByte(quote)
		for _, r := range s {
			switch {
			case r == '\\':
				b.WriteString(`\\`)
			case r == rune(quote):
				b.WriteByte('\\')
				b.WriteRune(r)
			case r == '\n':
				b.WriteString(`\n`)
			case r == '\r':
				b.WriteString(`\r`)
			case r == '\t':
				b.WriteString(`\t`)
			case r < 0x20 || r == 0x7f:
				fmt.Fprintf(b, `\x%02x`, r)
			default:
				b.WriteRune(r)
			}
		}
		b.WriteByte(quote)
		return
	}
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r < 0x20:
				fmt.Fprintf(b, `\u%04x`, r)
			case ascii && r > 0x7e:
				if r > 0xffff {
					r -= 0x10000
					fmt.Fprintf(b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
				} else {
					fmt.Fprintf(b, `\u%04x`, r)
				}
			default:
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// pyISO formats t like Python's datetime.isoformat() for an aware value.
func pyISO(t time.Time) string {
	s := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		s += fmt.Sprintf(".%06d", us)
	}
	return s + t.Format("-07:00")
}

// nowUTCISO is datetime.now(timezone.utc).isoformat() with Z.
var nowFunc = time.Now

func nowUTCISO() string {
	return strings.Replace(pyISO(nowFunc().UTC()), "+00:00", "Z", 1)
}

// pyFloatG formats like Python's "{:.15g}".
func pyFloatG(f float64) string {
	return strconv.FormatFloat(f, 'g', 15, 64)
}

// sortedKeys returns a map's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// runeLen counts code points.
func runeLen(s string) int { return utf8.RuneCountInString(s) }

// readAllLimit reads at most limit bytes and reports whether more followed.
func readAllLimit(r io.Reader, limit int64) ([]byte, bool, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > limit {
		return data[:limit], true, nil
	}
	return data, false, nil
}
