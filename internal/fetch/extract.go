package fetch

import (
	"net/url"
	"regexp"
	"strings"
)

// Readability-style extraction, written from scratch: strip
// boilerplate tags, score candidate containers by paragraph text,
// punctuation and class/id hints, penalise link density, then render
// the winner as clean paragraphs/headings/list items. It is a
// heuristic, not a full Readability port; when no candidate scores
// well it falls back to the whole body text.

var skipTags = map[string]bool{
	"script": true, "style": true, "noscript": true, "iframe": true,
	"svg": true, "canvas": true, "form": true, "button": true,
	"select": true, "textarea": true, "input": true, "nav": true,
	"header": true, "footer": true, "aside": true, "object": true,
	"embed": true, "video": true, "audio": true, "map": true,
}

var (
	positiveHint = regexp.MustCompile(`(?i)article|content|post|entry|main|text|body|story|detail|正文|内容`)
	negativeHint = regexp.MustCompile(`(?i)sidebar|nav|menu|footer|header|comment|ad-|ads|banner|promo|related|share|social|popup|modal|cookie|breadcrumb|pagination|toolbar|widget`)
)

type extracted struct {
	Title string
	Text  string
	Links []Link
}

// extractContent pulls title/text/links out of parsed HTML.
// base resolves relative links.
func extractContent(root *node, base *url.URL, maxLinks int) extracted {
	title := extractTitle(root)
	body := findFirst(root, "body")
	if body == nil {
		body = root
	}
	best := pickCandidate(body)
	text := renderText(best)
	if runeLen(text) < 100 {
		// Candidate too thin (JS shell, listing page...): fall back to
		// whole-body text so the model at least sees what is there.
		if whole := renderText(body); runeLen(whole) > runeLen(text) {
			text = whole
			best = body
		}
	}
	return extracted{Title: title, Text: text, Links: extractLinks(best, body, base, maxLinks)}
}

func extractTitle(root *node) string {
	// og:title usually beats a keyword-stuffed <title>.
	var og string
	walk(root, func(n *node) bool {
		if n.tag == "meta" && strings.EqualFold(n.attrs["property"], "og:title") {
			og = collapseSpace(n.attrs["content"])
			return false
		}
		return true
	})
	if og != "" {
		return truncateRunes(og, 300)
	}
	if t := findFirst(root, "title"); t != nil {
		if s := textOf(t); s != "" {
			return truncateRunes(s, 300)
		}
	}
	if h := findFirst(root, "h1"); h != nil {
		return truncateRunes(textOf(h), 300)
	}
	return ""
}

// pickCandidate scores article/main/section/div containers.
func pickCandidate(body *node) *node {
	type scored struct {
		n     *node
		score float64
	}
	var best scored
	walk(body, func(n *node) bool {
		switch n.tag {
		case "article", "main", "section", "div", "td":
		default:
			return true
		}
		if skipTags[n.tag] {
			return false
		}
		score := scoreCandidate(n)
		if score > best.score {
			best = scored{n, score}
		}
		return true
	})
	if best.n == nil || best.score <= 0 {
		return body
	}
	return best.n
}

func scoreCandidate(n *node) float64 {
	// Sum over descendant paragraphs/headings/pre/blockquote.
	paraText := 0
	paraCount := 0
	commas := 0
	walk(n, func(x *node) bool {
		if skipTags[x.tag] {
			return false
		}
		switch x.tag {
		case "p", "pre", "blockquote":
			t := textOf(x)
			if runeLen(t) >= 20 {
				paraText += runeLen(t)
				paraCount++
				commas += strings.Count(t, ",") + strings.Count(t, "，") +
					strings.Count(t, "。") + strings.Count(t, ".")
			}
			return false // don't double-count nested p
		}
		return true
	})
	if paraText == 0 {
		return 0
	}
	score := float64(paraText) + float64(paraCount)*50 + float64(commas)*10
	// Link density penalty: navigation blocks are mostly links.
	total := runeLen(textOf(n))
	if total > 0 {
		density := float64(linkTextLen(n)) / float64(total)
		score *= 1 - density
		if density > 0.5 {
			score *= 0.3
		}
	}
	hint := n.attrs["class"] + " " + n.attrs["id"] + " " + n.attrs["role"]
	if positiveHint.MatchString(hint) {
		score *= 1.5
	}
	if negativeHint.MatchString(hint) {
		score *= 0.3
	}
	switch n.tag {
	case "article", "main":
		score *= 1.4
	case "td":
		score *= 0.7
	}
	return score
}

var blockTags = map[string]bool{
	"p": true, "h1": true, "h2": true, "h3": true, "h4": true,
	"h5": true, "h6": true, "li": true, "pre": true, "blockquote": true,
	"td": true, "th": true, "dt": true, "dd": true, "figcaption": true,
	"summary": true, "caption": true,
}

// renderText renders a subtree as blank-line-separated blocks,
// deduplicating repeated boilerplate lines.
func renderText(n *node) string {
	var blocks []string
	seen := map[string]bool{}
	var rec func(*node)
	rec = func(x *node) {
		if skipTags[x.tag] {
			return
		}
		if blockTags[x.tag] {
			t := textOf(x)
			if t == "" {
				return
			}
			if x.tag == "li" {
				t = "- " + t
			}
			if strings.HasPrefix(x.tag, "h") && len(x.tag) == 2 {
				t = strings.Repeat("#", int(x.tag[1]-'0')) + " " + t
			}
			if !seen[t] {
				seen[t] = true
				blocks = append(blocks, t)
			}
			return // children already included via textOf
		}
		// Bare text directly under a container (no wrapping p).
		if x.tag == "div" || x.tag == "section" || x.tag == "article" || x.tag == "main" || x.tag == "body" || x.tag == "#root" {
			var direct strings.Builder
			for _, c := range x.children {
				if c.tag == "#text" {
					direct.WriteString(c.text)
					direct.WriteByte(' ')
				}
			}
			if t := collapseSpace(direct.String()); runeLen(t) >= 40 && !seen[t] {
				seen[t] = true
				blocks = append(blocks, t)
			}
		}
		for _, c := range x.children {
			rec(c)
		}
	}
	rec(n)
	return strings.Join(blocks, "\n\n")
}

func extractLinks(primary, fallback *node, base *url.URL, max int) []Link {
	if max <= 0 {
		max = 50
	}
	links := []Link{}
	seen := map[string]bool{}
	collect := func(root *node) {
		walk(root, func(n *node) bool {
			if len(links) >= max {
				return false
			}
			if skipTags[n.tag] {
				return false
			}
			if n.tag != "a" {
				return true
			}
			href := strings.TrimSpace(n.attrs["href"])
			if href == "" || strings.HasPrefix(href, "#") ||
				strings.HasPrefix(strings.ToLower(href), "javascript:") ||
				strings.HasPrefix(strings.ToLower(href), "mailto:") ||
				strings.HasPrefix(strings.ToLower(href), "tel:") {
				return false
			}
			u, err := base.Parse(href)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return false
			}
			u.Fragment = ""
			key := u.String()
			if seen[key] {
				return false
			}
			seen[key] = true
			links = append(links, Link{
				Text: truncateRunes(textOf(n), 120),
				URL:  key,
			})
			return false
		})
	}
	collect(primary)
	if len(links) < 5 && fallback != primary {
		collect(fallback)
	}
	return links
}

func truncateRunes(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}
