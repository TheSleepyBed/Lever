package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// CandidateStatus is the pipeline state of a memory candidate.
type CandidateStatus string

const (
	CandidatePending   CandidateStatus = "pending"   // awaiting confirm
	CandidateConflict  CandidateStatus = "conflict"  // clashes with existing; needs explicit resolution
	CandidateDuplicate CandidateStatus = "duplicate" // already known; dropped
	CandidateConfirmed CandidateStatus = "confirmed" // written to Markdown
	CandidateRejected  CandidateStatus = "rejected"
)

// Candidate is one extracted memory item awaiting confirmation.
// Nothing reaches permanent Markdown without Confirm, except that an
// explicit user "remember this" is flagged Priority so the UI/API can
// auto-confirm it (still through Confirm, still versioned).
type Candidate struct {
	ID        string          `json:"id"`
	Text      string          `json:"text"`
	Category  string          `json:"category"`
	Slug      string          `json:"slug,omitempty"`
	Source    string          `json:"source"`
	Status    CandidateStatus `json:"status"`
	Priority  bool            `json:"priority"`  // user explicitly said remember
	Temporary bool            `json:"temporary"` // today/this-time only: never auto-permanent
	Conflicts string          `json:"conflicts_with,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}

var (
	explicitMarkers  = []string{"记住", "记下来", "remember", "note that"}
	correctionMarks  = []string{"纠正", "更正", "不对", "不是", "correction", "actually"}
	preferenceMarks  = []string{"偏好", "喜欢", "不喜欢", "prefer", "preference", "习惯"}
	temporaryMarkers = []string{"临时", "这次", "今天", "明天", "暂时", "today", "temporary", "this time"}
)

// Extract turns free text (a chat turn, a task summary) into
// candidates: split into statements, classify, dedupe against both
// existing memory and the pending queue, and flag conflicts.
// Temporary statements are kept pending but marked Temporary so no
// caller auto-confirms them into permanent memory.
func (s *Store) Extract(text, source string) ([]Candidate, error) {
	if strings.TrimSpace(text) == "" || strings.TrimSpace(source) == "" {
		return nil, errors.New("memory: extract needs text and source")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	queue, err := s.loadCandidatesLocked()
	if err != nil {
		return nil, err
	}
	existing, err := s.allParagraphsLocked()
	if err != nil {
		return nil, err
	}
	texts := make([]string, len(existing))
	for i, p := range existing {
		texts[i] = p.text
	}
	var created []Candidate
	for _, stmt := range splitStatements(text) {
		c := classify(stmt, source, s.now().UTC())
		if isDuplicate(c.Text, texts) || candidateExists(queue, c.Text) {
			c.Status = CandidateDuplicate
			created = append(created, c)
			continue // duplicates are reported, not queued
		}
		if clash, clashPath := findConflict(c, existing); clash != "" {
			c.Status = CandidateConflict
			c.Conflicts = clash
			// A correction to an existing fact belongs in the same
			// file as the fact it conflicts with.
			if cat, err := ValidatePath(clashPath); err == nil &&
				c.Category != "corrections" {
				c.Category = cat
				c.Slug = ""
				if cat == "projects" || cat == "workflows" {
					c.Slug = strings.TrimSuffix(
						strings.TrimPrefix(clashPath, cat+"/"), ".md")
				}
			}
		}
		queue = append(queue, c)
		created = append(created, c)
	}
	if err := s.saveCandidatesLocked(queue); err != nil {
		return nil, err
	}
	return created, nil
}

// Candidates returns the pending/conflict queue.
func (s *Store) Candidates() ([]Candidate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadCandidatesLocked()
}

// Confirm writes a candidate into its Markdown file. A conflict
// candidate requires force=true (the human resolved it); without it
// Confirm fails with ErrConflict and nothing is overwritten. A
// correction-category candidate is appended to corrections.md with
// source+time. Confirmed/rejected candidates leave the queue.
func (s *Store) Confirm(id string, force bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	queue, err := s.loadCandidatesLocked()
	if err != nil {
		return err
	}
	idx := -1
	for i := range queue {
		if queue[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return ErrNotFound
	}
	c := queue[idx]
	if c.Status == CandidateConflict && !force {
		return fmt.Errorf("%w: %s", ErrConflict, c.Conflicts)
	}
	if c.Category == "corrections" {
		entry := fmt.Sprintf("- [%s] source=%s\n  - now: %s",
			s.now().UTC().Format(time.RFC3339), oneLine(c.Source), oneLine(c.Text))
		if c.Conflicts != "" {
			entry = fmt.Sprintf("- [%s] source=%s\n  - was: %s\n  - now: %s",
				s.now().UTC().Format(time.RFC3339), oneLine(c.Source),
				oneLine(c.Conflicts), oneLine(c.Text))
		}
		cur, _ := s.Read("corrections.md")
		if _, err := s.writeLocked("corrections.md",
			strings.TrimRight(cur, "\n")+"\n\n"+entry+"\n",
			"candidate:"+c.ID); err != nil {
			return err
		}
	} else {
		rel, err := PathFor(c.Category, c.Slug)
		if err != nil {
			return err
		}
		cur, err := s.Read(rel)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if cur == "" {
			cur = "# " + c.Category + "/" + c.Slug + "\n"
		}
		line := "- " + oneLine(c.Text) +
			fmt.Sprintf(" (source=%s, %s)", oneLine(c.Source),
				s.now().UTC().Format("2006-01-02"))
		if _, err := s.writeLocked(rel,
			strings.TrimRight(cur, "\n")+"\n\n"+line+"\n",
			"candidate:"+c.ID); err != nil {
			return err
		}
		if c.Conflicts != "" {
			// Audit the superseded fact; the old line stays in place
			// and the correction records was -> now with source.
			corr, _ := s.Read("corrections.md")
			entry := fmt.Sprintf("- [%s] source=%s\n  - was: %s\n  - now: %s",
				s.now().UTC().Format(time.RFC3339), oneLine(c.Source),
				oneLine(c.Conflicts), oneLine(c.Text))
			if _, err := s.writeLocked("corrections.md",
				strings.TrimRight(corr, "\n")+"\n\n"+entry+"\n",
				"candidate:"+c.ID); err != nil {
				return err
			}
		}
	}
	queue = append(queue[:idx], queue[idx+1:]...)
	return s.saveCandidatesLocked(queue)
}

// Reject drops a candidate without writing anything.
func (s *Store) Reject(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	queue, err := s.loadCandidatesLocked()
	if err != nil {
		return err
	}
	for i := range queue {
		if queue[i].ID == id {
			queue = append(queue[:i], queue[i+1:]...)
			return s.saveCandidatesLocked(queue)
		}
	}
	return ErrNotFound
}

func classify(stmt, source string, now time.Time) Candidate {
	lower := strings.ToLower(stmt)
	c := Candidate{
		Text: stmt, Category: "profile", Source: source,
		Status: CandidatePending, CreatedAt: now,
	}
	sum := sha256.Sum256([]byte(normalize(stmt) + "|" + source + "|" +
		now.Format(time.RFC3339Nano)))
	c.ID = "cand-" + hex.EncodeToString(sum[:6])
	for _, m := range explicitMarkers {
		if strings.Contains(lower, m) {
			c.Priority = true
			// Strip the marker so the stored fact is clean.
			c.Text = strings.TrimSpace(strings.Replace(stmt, m, "", 1))
			c.Text = strings.Trim(c.Text, "：:，,。 ")
			break
		}
	}
	for _, m := range temporaryMarkers {
		if strings.Contains(lower, m) {
			c.Temporary = true
			break
		}
	}
	switch {
	case containsAny(lower, correctionMarks):
		c.Category = "corrections"
	case containsAny(lower, preferenceMarks):
		c.Category = "preferences"
	case strings.Contains(lower, "项目") || strings.Contains(lower, "project"):
		c.Category = "projects"
		c.Slug = "inbox"
	case strings.Contains(lower, "工作流") || strings.Contains(lower, "workflow"):
		c.Category = "workflows"
		c.Slug = "inbox"
	}
	if c.Text == "" {
		c.Text = stmt
	}
	return c
}

func containsAny(s string, marks []string) bool {
	for _, m := range marks {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

func splitStatements(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(line, "-*•0123456789. "))
		if line == "" {
			continue
		}
		// Split CJK/ASCII sentence ends, keep short facts whole.
		parts := strings.FieldsFunc(line, func(r rune) bool {
			return r == '。' || r == '；' || r == ';'
		})
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if len([]rune(p)) >= 4 {
				out = append(out, p)
			}
		}
	}
	return out
}

func normalize(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isDuplicate(text string, paragraphs []string) bool {
	n := normalize(text)
	if n == "" {
		return true
	}
	for _, p := range paragraphs {
		if normalize(p) == n || strings.Contains(normalize(p), n) {
			return true
		}
	}
	return false
}

func candidateExists(queue []Candidate, text string) bool {
	n := normalize(text)
	for _, c := range queue {
		if normalize(c.Text) == n {
			return true
		}
	}
	return false
}

// factKey extracts the subject of "key: value" / "key是value" style
// facts so a changed value for the same key is a conflict, not a
// silent overwrite.
func factKey(text string) (key, value string, ok bool) {
	for _, sep := range []string{"：", ":", "=", "是", " is "} {
		if i := strings.Index(text, sep); i > 0 {
			key = normalize(text[:i])
			value = normalize(text[i+len(sep):])
			if len([]rune(key)) >= 2 && value != "" {
				return key, value, true
			}
		}
	}
	return "", "", false
}

type locatedParagraph struct {
	path string
	text string
}

func findConflict(c Candidate, paragraphs []locatedParagraph) (string, string) {
	key, value, ok := factKey(c.Text)
	if !ok {
		return "", ""
	}
	for _, p := range paragraphs {
		pk, pv, pok := factKey(strings.TrimLeft(p.text, "- "))
		if pok && pk == key && pv != value {
			return oneLine(p.text), p.path
		}
	}
	return "", ""
}

func (s *Store) allParagraphsLocked() ([]locatedParagraph, error) {
	entries, err := s.index.List()
	if err != nil {
		return nil, err
	}
	var out []locatedParagraph
	for _, e := range entries {
		raw, err := os.ReadFile(s.abs(e.Path))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				out = append(out, locatedParagraph{path: e.Path, text: line})
			}
		}
	}
	return out, nil
}

func (s *Store) candidatesPath() string {
	return filepath.Join(s.dir, ".candidates.json")
}

func (s *Store) loadCandidatesLocked() ([]Candidate, error) {
	raw, err := os.ReadFile(s.candidatesPath())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var queue []Candidate
	if err := json.Unmarshal(raw, &queue); err != nil {
		return nil, fmt.Errorf("memory: corrupt candidate queue: %w", err)
	}
	return queue, nil
}

func (s *Store) saveCandidatesLocked(queue []Candidate) error {
	raw, err := json.MarshalIndent(queue, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.candidatesPath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.candidatesPath()); err != nil {
		if werr := os.WriteFile(s.candidatesPath(), raw, 0o600); werr != nil {
			return werr
		}
		_ = os.Remove(tmp)
	}
	return nil
}
