// Package wiki is the Knowledge Wiki side of Memory & Knowledge
// (ADR-0009): human/model curated pages with category/tags; model
// writes land as candidates and only become entries after human
// confirmation. It shares the knowledge directory with
// internal/knowledge/retrieval but owns its own files and
// interface: <dir>/wiki/<id>.json, <dir>/candidates.json. Entries
// become searchable only through the Indexer seam (retrieval);
// wiki never touches the retrieval index/storage directly.
// Callers depend on the Service interface, not on Store internals.
package wiki

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/atomicfile"
	"lever/internal/infrastructure/jsonstore"
)

// Indexer is the seam into retrieval: wiki asks for an entry to be
// (re)indexed or dropped, without knowing chunks/BM25/storage.
type Indexer interface {
	IndexWiki(id, title, category string, tags []string, content string, updatedAt time.Time) error
	RemoveWiki(id string)
}

// Service is the caller-facing Wiki contract (api/compose).
type Service interface {
	List(query, category string) []*Entry
	Get(id string) (*Entry, bool)
	Put(e *Entry) (*Entry, error)
	Delete(id string) bool
	Propose(c *Candidate) (*Candidate, error)
	Candidates() []*Candidate
	DecideCandidate(id string, confirm bool) (*Entry, error)
}

var _ Service = (*Store)(nil)

// Entry is one curated Wiki page.
type Entry struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Category  string    `json:"category"`
	Tags      []string  `json:"tags"`
	Content   string    `json:"content"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Candidate struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Category  string    `json:"category"`
	Tags      []string  `json:"tags"`
	Content   string    `json:"content"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
}

type Store struct {
	dir     string
	indexer Indexer
	mu      sync.Mutex
	entries map[string]*Entry
	cands   []*Candidate
	seq     int
}

// Open loads wiki entries + the candidate queue from the shared
// knowledge dir. A corrupt candidates.json fails Open and is
// preserved as .corrupt-<ts>, never silently emptied (R04-05).
func Open(dir string, indexer Indexer) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "wiki"), 0o700); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, indexer: indexer, entries: map[string]*Entry{}}
	entries, _ := os.ReadDir(filepath.Join(dir, "wiki"))
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, "wiki", e.Name()))
		if err != nil {
			continue
		}
		var w Entry
		if json.Unmarshal(raw, &w) == nil && w.ID != "" {
			s.entries[w.ID] = &w
		}
	}
	if err := jsonstore.Read(filepath.Join(dir, "candidates.json"), &s.cands); err != nil && !os.IsNotExist(err) {
		var de *jsonstore.DecodeError
		if errors.As(err, &de) {
			kept := atomicfile.PreserveCorrupt(filepath.Join(dir, "candidates.json"))
			return nil, fmt.Errorf("knowledge: candidates.json is corrupted (%v); kept as %s, not cleared — fix or delete that file and retry", de.Err, kept)
		}
		return nil, fmt.Errorf("knowledge: read candidates.json: %w", err)
	}
	return s, nil
}

func (s *Store) saveCandidatesLocked() error {
	return jsonstore.Write(filepath.Join(s.dir, "candidates.json"), s.cands, jsonstore.Compact)
}

func (s *Store) newID(prefix, seed string) string {
	s.seq++
	h := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d", seed, time.Now().UnixNano(), s.seq)))
	return prefix + "-" + hex.EncodeToString(h[:])[:10]
}

func (s *Store) List(query, category string) []*Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []*Entry{}
	for _, w := range s.entries {
		if category != "" && w.Category != category {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(w.Title+w.Content+strings.Join(w.Tags, " ")),
			strings.ToLower(query)) {
			continue
		}
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out
}

func (s *Store) Get(id string) (*Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.entries[id]
	return w, ok
}

// Put creates/updates an entry and re-indexes it via Indexer.
func (s *Store) Put(w *Entry) (*Entry, error) {
	if strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Content) == "" {
		return nil, fmt.Errorf("knowledge: wiki title/content required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if w.ID == "" {
		w.ID = s.newID("wiki", w.Title)
	}
	w.UpdatedAt = time.Now()
	if err := jsonstore.Write(filepath.Join(s.dir, "wiki", w.ID+".json"), w, jsonstore.Compact); err != nil {
		return nil, err
	}
	s.entries[w.ID] = w
	if s.indexer != nil {
		if err := s.indexer.IndexWiki(w.ID, w.Title, w.Category, w.Tags, w.Content, w.UpdatedAt); err != nil {
			return w, err
		}
	}
	return w, nil
}

func (s *Store) Delete(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries[id] == nil {
		return false
	}
	delete(s.entries, id)
	if s.indexer != nil {
		s.indexer.RemoveWiki(id)
	}
	_ = os.Remove(filepath.Join(s.dir, "wiki", id+".json"))
	return true
}

func (s *Store) Propose(c *Candidate) (*Candidate, error) {
	if strings.TrimSpace(c.Title) == "" || strings.TrimSpace(c.Content) == "" {
		return nil, fmt.Errorf("knowledge: candidate title/content required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c.ID = s.newID("cand", c.Title)
	c.CreatedAt = time.Now()
	s.cands = append(s.cands, c)
	return c, s.saveCandidatesLocked()
}

func (s *Store) Candidates() []*Candidate {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cands == nil {
		return []*Candidate{}
	}
	return append([]*Candidate{}, s.cands...)
}

func (s *Store) DecideCandidate(id string, confirm bool) (*Entry, error) {
	s.mu.Lock()
	var found *Candidate
	kept := s.cands[:0]
	for _, c := range s.cands {
		if c.ID == id {
			found = c
		} else {
			kept = append(kept, c)
		}
	}
	s.cands = kept
	_ = s.saveCandidatesLocked()
	s.mu.Unlock()
	if found == nil {
		return nil, fmt.Errorf("knowledge: candidate %s not found", id)
	}
	if !confirm {
		return nil, nil
	}
	return s.Put(&Entry{Title: found.Title, Category: found.Category,
		Tags: found.Tags, Content: found.Content})
}
