// Package tomledit is a leaf technical capability: comment-
// preserving, line-level editing of the flat TOML subset Lever
// uses ([section] headers, key = string|integer|float|boolean,
// # comments). It knows nothing about which keys exist or what
// values mean — schema/validation stays with the caller
// (infrastructure/config), which validates the candidate text
// before UpdateFile writes anything (fail-closed: an invalid
// candidate never touches the file).
//
// Why not a TOML library round-trip: re-serialising would drop
// every comment and reorder the operator's file. Line editing
// preserves comments, ordering and formatting of untouched
// lines exactly; only the value token of an edited line changes
// (its trailing comment is kept), and new keys are inserted at
// the end of their section (new sections appended at EOF).
package tomledit

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"lever/internal/infrastructure/atomicfile"
)

// RenderValue renders one supported scalar as TOML text.
func RenderValue(v any) (string, error) {
	switch t := v.(type) {
	case string:
		if strings.ContainsAny(t, "\n\r\x00") {
			return "", fmt.Errorf("tomledit: string value contains control characters")
		}
		return strconv.Quote(t), nil
	case bool:
		if t {
			return "true", nil
		}
		return "false", nil
	case int:
		return strconv.Itoa(t), nil
	case int64:
		return strconv.FormatInt(t, 10), nil
	case float64:
		// TOML floats need a '.' or exponent; strconv 'g' may
		// emit "1" for 1.0, which would re-parse as integer.
		s := strconv.FormatFloat(t, 'g', -1, 64)
		if !strings.ContainsAny(s, ".eE") {
			s += ".0"
		}
		return s, nil
	default:
		return "", fmt.Errorf("tomledit: unsupported value type %T", v)
	}
}

// splitKey splits "section.key" (or ".key" / "key" for top level).
func splitKey(full string) (section, key string, err error) {
	section, key, found := strings.Cut(full, ".")
	if !found {
		section, key = "", full
	}
	if key == "" || strings.ContainsAny(key, " \t.[]\"'=") ||
		strings.ContainsAny(section, " \t.[]\"'=") {
		return "", "", fmt.Errorf("tomledit: malformed key %q", full)
	}
	return section, key, nil
}

// commentStart returns the index of a trailing # comment in line,
// respecting quoted strings, or -1.
func commentStart(line string) int {
	inDouble, inSingle := false, false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			if inDouble {
				i++
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '#':
			if !inDouble && !inSingle {
				return i
			}
		}
	}
	return -1
}

// Apply returns text with updates applied. Existing keys keep
// their line position, indentation and trailing comment; missing
// keys are inserted at the end of their section (top-level keys
// before the first section header); missing sections are
// appended. Duplicate keys in the input are left untouched —
// the caller's validator rejects them before any write.
func Apply(text string, updates map[string]any) (string, error) {
	type upd struct{ section, key, rendered string }
	var list []upd
	for full, v := range updates {
		section, key, err := splitKey(full)
		if err != nil {
			return "", err
		}
		rendered, err := RenderValue(v)
		if err != nil {
			return "", fmt.Errorf("tomledit: %s: %w", full, err)
		}
		list = append(list, upd{section, key, rendered})
	}
	// Deterministic insertion order: top level first, then by
	// section/key, so a fresh file reads in a stable order.
	sort.Slice(list, func(i, j int) bool {
		if list[i].section != list[j].section {
			return list[i].section < list[j].section
		}
		return list[i].key < list[j].key
	})

	lines := strings.Split(text, "\n")
	// A trailing newline yields a final "" element; drop it and
	// re-add exactly one at the end.
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}

	sectionAt := func() (starts map[string]int, order []string) {
		starts = map[string]int{"": -1}
		section := ""
		for i, raw := range lines {
			line := strings.TrimSpace(raw)
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") && len(line) >= 3 {
				section = strings.TrimSpace(line[1 : len(line)-1])
				if _, ok := starts[section]; !ok {
					starts[section] = i
					order = append(order, section)
				}
			}
		}
		return starts, order
	}
	// sectionRange returns [start,end) line indexes of a section's
	// body (start = header line, -1 for top level).
	sectionRange := func(section string) (int, int, bool) {
		starts, _ := sectionAt()
		start, ok := starts[section]
		if !ok {
			return 0, 0, false
		}
		end := len(lines)
		for i := start + 1; i < len(lines); i++ {
			line := strings.TrimSpace(lines[i])
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") && len(line) >= 3 {
				end = i
				break
			}
		}
		return start, end, true
	}

	for _, u := range list {
		start, end, exists := sectionRange(u.section)
		if exists {
			done := false
			for i := start + 1; i < end; i++ {
				raw := lines[i]
				body := raw
				comment := ""
				if ci := commentStart(raw); ci >= 0 {
					body, comment = raw[:ci], strings.TrimRight(raw[ci:], " \t\r")
				}
				eq := strings.IndexByte(body, '=')
				if eq < 0 || strings.TrimSpace(body[:eq]) != u.key {
					continue
				}
				indent := body[:len(body)-len(strings.TrimLeft(body, " \t"))]
				newLine := indent + u.key + " = " + u.rendered
				if comment != "" {
					newLine += " " + comment
				}
				lines[i] = newLine
				done = true
				break
			}
			if done {
				continue
			}
			// Insert after the section's last non-blank line.
			insert := end
			for insert > start+1 && strings.TrimSpace(lines[insert-1]) == "" {
				insert--
			}
			lines = insertLine(lines, insert, u.key+" = "+u.rendered)
			continue
		}
		// New section appended at EOF.
		if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) != "" {
			lines = append(lines, "")
		}
		lines = append(lines, "["+u.section+"]", u.key+" = "+u.rendered)
	}
	if len(lines) == 0 {
		return "", nil
	}
	return strings.Join(lines, "\n") + "\n", nil
}

func insertLine(lines []string, at int, line string) []string {
	lines = append(lines, "")
	copy(lines[at+1:], lines[at:])
	lines[at] = line
	return lines
}

var mu sync.Mutex

// UpdateFile applies updates to the TOML file at path (created if
// missing), validating the full candidate text first: if
// validate returns an error the file is left byte-identical.
// The write is atomic (atomicfile: tmp+fsync+rename) and keeps
// the existing file's permissions (0600 for a new file).
func UpdateFile(path string, updates map[string]any, validate func(candidate string) error) error {
	mu.Lock()
	defer mu.Unlock()
	raw, err := os.ReadFile(path)
	perm := os.FileMode(0o600)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("tomledit: read %s: %w", path, err)
		}
		raw = nil
	} else if fi, serr := os.Stat(path); serr == nil {
		perm = fi.Mode().Perm()
	}
	candidate, err := Apply(string(raw), updates)
	if err != nil {
		return err
	}
	if validate != nil {
		if err := validate(candidate); err != nil {
			return err
		}
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	return atomicfile.WriteFile(path, []byte(candidate), perm)
}
