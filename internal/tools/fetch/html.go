package fetch

import (
	"html"
	"strings"
)

// Minimal HTML tree parser (no external deps). It is deliberately
// forgiving: real-world pages are malformed, and extraction only
// needs a usable tree, not spec-perfect parsing. It handles void
// elements, raw-text elements (script/style/textarea/title), comments,
// doctypes, quoted/unquoted attributes and common entity references.

type node struct {
	tag      string // lowercased; "#text" for text, "#root" for the root
	text     string // for #text
	attrs    map[string]string
	children []*node
	parent   *node
}

var voidTags = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true,
	"hr": true, "img": true, "input": true, "link": true, "meta": true,
	"param": true, "source": true, "track": true, "wbr": true,
}

// Tags whose start implicitly closes an open sibling of the same kind.
var autoClose = map[string][]string{
	"p":      {"p"},
	"li":     {"li"},
	"tr":     {"tr", "td", "th"},
	"td":     {"td", "th"},
	"th":     {"td", "th"},
	"option": {"option"},
	"dt":     {"dt", "dd"},
	"dd":     {"dt", "dd"},
}

func parseHTML(s string) *node {
	root := &node{tag: "#root"}
	cur := root
	i := 0
	for i < len(s) {
		if s[i] != '<' {
			j := strings.IndexByte(s[i:], '<')
			var text string
			if j < 0 {
				text, i = s[i:], len(s)
			} else {
				text, i = s[i:i+j], i+j
			}
			appendText(cur, text)
			continue
		}
		rest := s[i:]
		switch {
		case strings.HasPrefix(rest, "<!--"):
			end := strings.Index(rest[4:], "-->")
			if end < 0 {
				i = len(s)
			} else {
				i += 4 + end + 3
			}
		case strings.HasPrefix(rest, "<!"), strings.HasPrefix(rest, "<?"):
			end := strings.IndexByte(rest, '>')
			if end < 0 {
				i = len(s)
			} else {
				i += end + 1
			}
		case strings.HasPrefix(rest, "</"):
			end := strings.IndexByte(rest, '>')
			if end < 0 {
				i = len(s)
				continue
			}
			name := strings.ToLower(strings.TrimSpace(rest[2:end]))
			if sp := strings.IndexAny(name, " \t"); sp >= 0 {
				name = name[:sp]
			}
			// Pop up to and including the matching open tag.
			for n := cur; n != root; n = n.parent {
				if n.tag == name {
					cur = n.parent
					break
				}
			}
			i += end + 1
		default:
			name, attrs, selfClosing, consumed, ok := parseOpenTag(rest)
			if !ok {
				appendText(cur, "<")
				i++
				continue
			}
			i += consumed
			if closes, has := autoClose[name]; has {
				for _, c := range closes {
					if cur.tag == c {
						cur = cur.parent
					}
				}
			}
			el := &node{tag: name, attrs: attrs, parent: cur}
			cur.children = append(cur.children, el)
			if voidTags[name] || selfClosing {
				continue
			}
			if name == "script" || name == "style" || name == "textarea" || name == "title" {
				// Raw text until the matching close tag.
				close := "</" + name
				idx := strings.Index(strings.ToLower(s[i:]), close)
				if idx < 0 {
					appendText(el, s[i:])
					i = len(s)
				} else {
					appendText(el, s[i:i+idx])
					gt := strings.IndexByte(s[i+idx:], '>')
					if gt < 0 {
						i = len(s)
					} else {
						i += idx + gt + 1
					}
				}
				continue
			}
			cur = el
		}
	}
	return root
}

func appendText(parent *node, text string) {
	if text == "" {
		return
	}
	parent.children = append(parent.children, &node{
		tag: "#text", text: html.UnescapeString(text), parent: parent,
	})
}

func parseOpenTag(s string) (name string, attrs map[string]string, selfClosing bool, consumed int, ok bool) {
	// s starts with '<'
	i := 1
	start := i
	for i < len(s) && (isAlnum(s[i]) || s[i] == '-' || s[i] == ':') {
		i++
	}
	if i == start {
		return "", nil, false, 0, false
	}
	name = strings.ToLower(s[start:i])
	attrs = map[string]string{}
	for i < len(s) {
		for i < len(s) && isSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			return name, attrs, false, len(s), true
		}
		switch s[i] {
		case '>':
			return name, attrs, selfClosing, i + 1, true
		case '/':
			if i+1 < len(s) && s[i+1] == '>' {
				return name, attrs, true, i + 2, true
			}
			i++
		default:
			// attribute name
			aStart := i
			for i < len(s) && !isSpace(s[i]) && s[i] != '=' && s[i] != '>' && s[i] != '/' {
				i++
			}
			attrName := strings.ToLower(s[aStart:i])
			for i < len(s) && isSpace(s[i]) {
				i++
			}
			attrVal := ""
			if i < len(s) && s[i] == '=' {
				i++
				for i < len(s) && isSpace(s[i]) {
					i++
				}
				if i < len(s) && (s[i] == '"' || s[i] == '\'') {
					quote := s[i]
					i++
					vStart := i
					for i < len(s) && s[i] != quote {
						i++
					}
					attrVal = s[vStart:i]
					if i < len(s) {
						i++
					}
				} else {
					vStart := i
					for i < len(s) && !isSpace(s[i]) && s[i] != '>' {
						i++
					}
					attrVal = s[vStart:i]
				}
			}
			if attrName != "" {
				attrs[attrName] = html.UnescapeString(attrVal)
			}
		}
	}
	return name, attrs, selfClosing, len(s), true
}

func isAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}
func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }

// walk visits n and descendants in document order; returning false
// from fn prunes the subtree.
func walk(n *node, fn func(*node) bool) {
	if !fn(n) {
		return
	}
	for _, c := range n.children {
		walk(c, fn)
	}
}

func findFirst(n *node, tag string) *node {
	var found *node
	walk(n, func(x *node) bool {
		if found != nil {
			return false
		}
		if x.tag == tag {
			found = x
			return false
		}
		return true
	})
	return found
}

// textOf returns the collapsed visible text of a subtree, skipping
// script/style and other non-content tags.
func textOf(n *node) string {
	var b strings.Builder
	var rec func(*node)
	rec = func(x *node) {
		if skipTags[x.tag] {
			return
		}
		if x.tag == "#text" {
			b.WriteString(x.text)
			b.WriteByte(' ')
			return
		}
		for _, c := range x.children {
			rec(c)
		}
	}
	rec(n)
	return collapseSpace(b.String())
}

func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// linkTextLen estimates how much of a subtree's text is inside links
// (readability's link-density signal).
func linkTextLen(n *node) int {
	total := 0
	var rec func(*node, bool)
	rec = func(x *node, inLink bool) {
		if skipTags[x.tag] {
			return
		}
		if x.tag == "a" {
			inLink = true
		}
		if x.tag == "#text" && inLink {
			total += len([]rune(collapseSpace(x.text)))
			return
		}
		for _, c := range x.children {
			rec(c, inLink)
		}
	}
	rec(n, false)
	return total
}

// parseCharsetHint extracts charset= from a Content-Type header.
func parseCharsetHint(contentType string) string {
	for _, part := range strings.Split(contentType, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(strings.ToLower(part), "charset=") {
			return strings.ToLower(strings.Trim(strings.TrimPrefix(part, part[:8]), `"`))
		}
	}
	return ""
}

// decodeBody converts common non-UTF8 encodings best-effort. GBK /
// GB18030 pages are common on the Chinese web; without x/text we do a
// small GBK subset decode via the generated table in gbk.go when the
// charset says so. Unknown encodings pass through as-is (replacement
// runes), which is still more useful than failing.
func decodeBody(body []byte, contentType string) string {
	cs := parseCharsetHint(contentType)
	if cs == "" {
		// Sniff <meta charset=...> in the first 2KB.
		head := strings.ToLower(string(body[:min(len(body), 2048)]))
		if idx := strings.Index(head, "charset"); idx >= 0 {
			rest := head[idx+len("charset"):]
			rest = strings.TrimLeft(rest, " =\"'")
			end := strings.IndexAny(rest, "\"' >;/")
			if end > 0 {
				cs = rest[:end]
			}
		}
	}
	switch cs {
	case "gbk", "gb2312", "gb18030", "gb_2312-80", "x-gbk":
		return decodeGBK(body)
	case "iso-8859-1", "latin1", "windows-1252":
		var b strings.Builder
		for _, c := range body {
			b.WriteRune(rune(c))
		}
		return b.String()
	default:
		return strings.ToValidUTF8(string(body), "�")
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// runeLen is a small helper kept here to avoid importing utf8 widely.
func runeLen(s string) int { return len([]rune(s)) }
