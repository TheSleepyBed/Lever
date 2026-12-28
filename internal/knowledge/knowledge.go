// Package knowledge is the local Agent knowledge base + Agent Wiki.
// Documents (txt/md/pdf) are chunked and indexed with BM25 (CJK bigram
// + word tokens); an optional OpenAI-compatible embedding endpoint
// adds cosine recall fused with BM25. Wiki entries are human/model
// curated pages with category/tags; model writes land as candidates
// and only become entries after human confirmation.
// Layout: <dir>/docs/<id>.txt, <dir>/wiki/<id>.json,
// <dir>/index.json (chunks+vectors), <dir>/candidates.json.
package knowledge

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

type EmbedConfig struct {
	BaseURL string // "" = BM25 only
	Model   string
	APIKey  string
}

type Doc struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Source    string    `json:"source"`
	Kind      string    `json:"kind"` // txt|md|pdf|wiki
	Category  string    `json:"category,omitempty"`
	Tags      []string  `json:"tags,omitempty"`
	Chunks    int       `json:"chunks"`
	Chars     int       `json:"chars"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Chunk struct {
	DocID  string    `json:"doc_id"`
	Title  string    `json:"title"`
	Source string    `json:"source"`
	Index  int       `json:"index"`
	Text   string    `json:"text"`
	Vec    []float64 `json:"vec,omitempty"`
}

type Hit struct {
	DocID  string  `json:"doc_id"`
	Title  string  `json:"title"`
	Source string  `json:"source"`
	Chunk  int     `json:"chunk"`
	Text   string  `json:"text"`
	Score  float64 `json:"score"`
}

type WikiEntry struct {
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

type storeFile struct {
	Docs   []*Doc   `json:"docs"`
	Chunks []*Chunk `json:"chunks"`
}

type Store struct {
	dir    string
	embed  EmbedConfig
	mu     sync.Mutex
	docs   map[string]*Doc
	order  []string
	chunks []*Chunk
	wiki   map[string]*WikiEntry
	cands  []*Candidate
	seq    int
}

func Open(dir string, embed EmbedConfig) (*Store, error) {
	for _, sub := range []string{"docs", "wiki"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return nil, err
		}
	}
	s := &Store{dir: dir, embed: embed, docs: map[string]*Doc{}, wiki: map[string]*WikiEntry{}}
	// A corrupt index must never be silently treated as an empty
	// library: the next save would overwrite the only copy. Preserve
	// the damaged file as .corrupt-<ts> and fail Open instead
	// (R04-05; same posture as customnode).
	if raw, err := os.ReadFile(filepath.Join(dir, "index.json")); err == nil {
		var f storeFile
		if uerr := json.Unmarshal(raw, &f); uerr != nil {
			kept := preserveCorrupt(filepath.Join(dir, "index.json"))
			return nil, fmt.Errorf("knowledge: index.json 损坏（%v），已保留为 %s，未清空；修复或删除该文件后重试", uerr, kept)
		}
		for _, d := range f.Docs {
			if d == nil {
				continue
			}
			s.docs[d.ID] = d
			s.order = append(s.order, d.ID)
		}
		s.chunks = f.Chunks
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("knowledge: read index.json: %w", err)
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "wiki"))
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, "wiki", e.Name()))
		if err != nil {
			continue
		}
		var w WikiEntry
		if json.Unmarshal(raw, &w) == nil && w.ID != "" {
			s.wiki[w.ID] = &w
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "candidates.json")); err == nil {
		if uerr := json.Unmarshal(raw, &s.cands); uerr != nil {
			kept := preserveCorrupt(filepath.Join(dir, "candidates.json"))
			return nil, fmt.Errorf("knowledge: candidates.json 损坏（%v），已保留为 %s，未清空；修复或删除该文件后重试", uerr, kept)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("knowledge: read candidates.json: %w", err)
	}
	return s, nil
}

// preserveCorrupt renames a damaged store file aside so its bytes
// survive for manual recovery; returns the kept path (the original
// path when the rename itself failed — the file is still untouched).
func preserveCorrupt(path string) string {
	kept := fmt.Sprintf("%s.corrupt-%d", path, time.Now().Unix())
	if err := os.Rename(path, kept); err != nil {
		return path
	}
	return kept
}

// writeFileAtomic writes via tmp+fsync+rename in the same directory
// so a crash mid-save can never leave a half-written store file
// (R04-05). The directory is fsynced best-effort (unsupported on
// some platforms, where rename durability is the OS's business).
func writeFileAtomic(path string, raw []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func (s *Store) saveLocked() error {
	f := storeFile{Chunks: s.chunks}
	for _, id := range s.order {
		if d := s.docs[id]; d != nil {
			f.Docs = append(f.Docs, d)
		}
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(s.dir, "index.json"), raw); err != nil {
		return err
	}
	raw, err = json.Marshal(s.cands)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(s.dir, "candidates.json"), raw)
}

func (s *Store) newID(prefix, seed string) string {
	s.seq++
	h := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d", seed, time.Now().UnixNano(), s.seq)))
	return prefix + "-" + hex.EncodeToString(h[:])[:10]
}

// ExtractText converts txt/md/pdf bytes to plain text.
func ExtractText(name string, data []byte) (string, string, error) {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".txt", ".md", ".markdown", "":
		return string(data), strings.TrimPrefix(ext, "."), nil
	case ".pdf":
		text, err := extractPDF(data)
		return text, "pdf", err
	default:
		return "", "", fmt.Errorf("knowledge: unsupported file type %q (txt/md/pdf only)", ext)
	}
}

// extractPDF is a bounded, dependency-free text extractor: it inflates
// FlateDecode streams and pulls Tj/TJ string operands. Scanned-image
// PDFs yield no text (reported, not faked).
func extractPDF(data []byte) (string, error) {
	if !bytes.HasPrefix(data, []byte("%PDF")) {
		return "", fmt.Errorf("knowledge: not a PDF file")
	}
	var out strings.Builder
	rest := data
	for {
		i := bytes.Index(rest, []byte("stream"))
		if i < 0 {
			break
		}
		rest = rest[i+6:]
		rest = bytes.TrimPrefix(rest, []byte("\r\n"))
		rest = bytes.TrimPrefix(rest, []byte("\n"))
		j := bytes.Index(rest, []byte("endstream"))
		if j < 0 {
			break
		}
		raw := bytes.TrimRight(rest[:j], "\r\n")
		rest = rest[j+9:]
		content := raw
		if zr, err := zlib.NewReader(bytes.NewReader(raw)); err == nil {
			if inflated, err := io.ReadAll(io.LimitReader(zr, 16<<20)); err == nil {
				content = inflated
			}
			zr.Close()
		}
		out.WriteString(pdfTextOps(content))
		out.WriteString("\n")
		if out.Len() > 4<<20 {
			break
		}
	}
	text := strings.TrimSpace(out.String())
	if text == "" {
		return "", fmt.Errorf("knowledge: PDF has no extractable text (scanned image?)")
	}
	return text, nil
}

func pdfTextOps(content []byte) string {
	var out strings.Builder
	s := string(content)
	for i := 0; i < len(s); i++ {
		if s[i] != '(' {
			continue
		}
		var sb strings.Builder
		depth := 1
		i++
		for i < len(s) && depth > 0 {
			c := s[i]
			if c == '\\' && i+1 < len(s) {
				i++
				switch s[i] {
				case 'n':
					sb.WriteByte('\n')
				case 'r', 't':
					sb.WriteByte(' ')
				default:
					sb.WriteByte(s[i])
				}
			} else if c == '(' {
				depth++
				sb.WriteByte(c)
			} else if c == ')' {
				depth--
				if depth > 0 {
					sb.WriteByte(c)
				}
			} else {
				sb.WriteByte(c)
			}
			i++
		}
		i--
		// Only keep strings that are shown (followed by Tj/TJ/'/").
		tail := s[i+1:]
		if len(tail) > 24 {
			tail = tail[:24]
		}
		if strings.Contains(tail, "Tj") || strings.Contains(tail, "TJ") ||
			strings.Contains(tail, "'") || strings.Contains(tail, "\"") {
			out.WriteString(sb.String())
			out.WriteString(" ")
		}
	}
	return out.String()
}

// ChunkText splits on paragraph boundaries into ~800-rune chunks with
// a small overlap so boundary facts stay retrievable.
func ChunkText(text string) []string {
	const size, overlap = 800, 120
	runes := []rune(strings.TrimSpace(text))
	if len(runes) == 0 {
		return nil
	}
	var chunks []string
	for start := 0; start < len(runes); {
		end := start + size
		if end >= len(runes) {
			chunks = append(chunks, strings.TrimSpace(string(runes[start:])))
			break
		}
		cut := end
		for cut > start+size/2 && runes[cut-1] != '\n' && runes[cut-1] != '。' {
			cut--
		}
		if cut <= start+size/2 {
			cut = end
		}
		chunks = append(chunks, strings.TrimSpace(string(runes[start:cut])))
		start = cut - overlap
		if start < 0 {
			start = cut
		}
	}
	return chunks
}

func tokenize(text string) []string {
	var tokens []string
	var word []rune
	var cjk []rune
	flushWord := func() {
		if len(word) > 0 {
			tokens = append(tokens, strings.ToLower(string(word)))
			word = nil
		}
	}
	flushCJK := func() {
		for i := 0; i+1 < len(cjk); i++ {
			tokens = append(tokens, string(cjk[i:i+2]))
		}
		if len(cjk) == 1 {
			tokens = append(tokens, string(cjk))
		}
		cjk = nil
	}
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			flushWord()
			cjk = append(cjk, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushCJK()
			word = append(word, r)
		default:
			flushWord()
			flushCJK()
		}
	}
	flushWord()
	flushCJK()
	return tokens
}

// Import adds one document (txt/md/pdf bytes) to the index.
func (s *Store) Import(title, source, category string, tags []string, data []byte) (*Doc, error) {
	text, kind, err := ExtractText(source, data)
	if err != nil {
		return nil, err
	}
	if kind == "" {
		kind = "txt"
	}
	if title == "" {
		title = filepath.Base(source)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc := &Doc{ID: s.newID("doc", title+source), Title: title, Source: source,
		Kind: kind, Category: category, Tags: tags, Chars: len([]rune(text)),
		CreatedAt: time.Now(), UpdatedAt: time.Now()}
	parts := ChunkText(text)
	doc.Chunks = len(parts)
	var vecs [][]float64
	if s.embed.BaseURL != "" && s.embed.Model != "" {
		vecs, _ = s.embedTexts(parts) // failure = BM25-only, not fatal
	}
	for i, p := range parts {
		ch := &Chunk{DocID: doc.ID, Title: title, Source: source, Index: i, Text: p}
		if i < len(vecs) {
			ch.Vec = vecs[i]
		}
		s.chunks = append(s.chunks, ch)
	}
	s.docs[doc.ID] = doc
	s.order = append(s.order, doc.ID)
	_ = os.WriteFile(filepath.Join(s.dir, "docs", doc.ID+".txt"), []byte(text), 0o600)
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return doc, nil
}

func (s *Store) Docs() []*Doc {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []*Doc{}
	for _, id := range s.order {
		if d := s.docs[id]; d != nil {
			out = append(out, d)
		}
	}
	return out
}

func (s *Store) DeleteDoc(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.docs[id] == nil {
		return false
	}
	delete(s.docs, id)
	kept := s.chunks[:0]
	for _, c := range s.chunks {
		if c.DocID != id {
			kept = append(kept, c)
		}
	}
	s.chunks = kept
	_ = os.Remove(filepath.Join(s.dir, "docs", id+".txt"))
	_ = s.saveLocked()
	return true
}

// Search runs BM25 (+ embedding cosine when configured) and returns
// TopK chunks with provenance. Wiki entries are indexed as documents
// too (kind=wiki) so one search covers both.
func (s *Store) Search(query string, topK int) []Hit {
	if topK <= 0 {
		topK = 5
	}
	if topK > 20 {
		topK = 20
	}
	s.mu.Lock()
	chunks := append([]*Chunk{}, s.chunks...)
	s.mu.Unlock()
	if len(chunks) == 0 || strings.TrimSpace(query) == "" {
		return []Hit{}
	}
	qTokens := tokenize(query)
	df := map[string]int{}
	tfs := make([]map[string]int, len(chunks))
	totalLen := 0
	for i, c := range chunks {
		toks := tokenize(c.Title + " " + c.Text)
		tfs[i] = map[string]int{}
		for _, t := range toks {
			tfs[i][t]++
		}
		for t := range tfs[i] {
			df[t]++
		}
		totalLen += len(toks)
	}
	avgLen := float64(totalLen) / float64(len(chunks))
	const k1, b = 1.5, 0.75
	scores := make([]float64, len(chunks))
	for i := range chunks {
		dl := 0
		for _, n := range tfs[i] {
			dl += n
		}
		for _, qt := range qTokens {
			tf := float64(tfs[i][qt])
			if tf == 0 {
				continue
			}
			idf := math.Log(1 + (float64(len(chunks))-float64(df[qt])+0.5)/(float64(df[qt])+0.5))
			scores[i] += idf * tf * (k1 + 1) / (tf + k1*(1-b+b*float64(dl)/avgLen))
		}
	}
	// Optional embedding fusion (normalized, weight 2).
	if s.embed.BaseURL != "" && s.embed.Model != "" {
		if qv, err := s.embedTexts([]string{query}); err == nil && len(qv) == 1 {
			for i, c := range chunks {
				if len(c.Vec) > 0 {
					scores[i] += 2 * cosine(qv[0], c.Vec)
				}
			}
		}
	}
	idx := make([]int, len(chunks))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, c int) bool { return scores[idx[a]] > scores[idx[c]] })
	hits := []Hit{}
	for _, i := range idx {
		if scores[i] <= 0 || len(hits) >= topK {
			break
		}
		c := chunks[i]
		hits = append(hits, Hit{DocID: c.DocID, Title: c.Title, Source: c.Source,
			Chunk: c.Index, Text: c.Text, Score: math.Round(scores[i]*1000) / 1000})
	}
	return hits
}

func cosine(a, b []float64) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func (s *Store) embedTexts(texts []string) ([][]float64, error) {
	body, _ := json.Marshal(map[string]any{"model": s.embed.Model, "input": texts})
	req, err := http.NewRequest(http.MethodPost,
		strings.TrimRight(s.embed.BaseURL, "/")+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.embed.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.embed.APIKey)
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Data []struct {
			Embedding []float64 `json:"embedding"`
			Index     int       `json:"index"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&out); err != nil {
		return nil, err
	}
	vecs := make([][]float64, len(texts))
	for _, d := range out.Data {
		if d.Index >= 0 && d.Index < len(vecs) {
			vecs[d.Index] = d.Embedding
		}
	}
	return vecs, nil
}

// ---- Wiki ----

func (s *Store) WikiList(query, category string) []*WikiEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []*WikiEntry{}
	for _, w := range s.wiki {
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

func (s *Store) WikiGet(id string) (*WikiEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.wiki[id]
	return w, ok
}

// WikiPut creates/updates an entry and re-indexes it as a document.
func (s *Store) WikiPut(w *WikiEntry) (*WikiEntry, error) {
	if strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Content) == "" {
		return nil, fmt.Errorf("knowledge: wiki title/content required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if w.ID == "" {
		w.ID = s.newID("wiki", w.Title)
	}
	w.UpdatedAt = time.Now()
	raw, _ := json.Marshal(w)
	if err := writeFileAtomic(filepath.Join(s.dir, "wiki", w.ID+".json"), raw); err != nil {
		return nil, err
	}
	s.wiki[w.ID] = w
	// Re-index: drop old chunks for this entry, add fresh ones.
	kept := s.chunks[:0]
	for _, c := range s.chunks {
		if c.DocID != w.ID {
			kept = append(kept, c)
		}
	}
	s.chunks = kept
	parts := ChunkText(w.Content)
	for i, p := range parts {
		s.chunks = append(s.chunks, &Chunk{DocID: w.ID, Title: w.Title,
			Source: "wiki:" + w.ID, Index: i, Text: p})
	}
	if s.docs[w.ID] == nil {
		s.order = append(s.order, w.ID)
	}
	s.docs[w.ID] = &Doc{ID: w.ID, Title: w.Title, Source: "wiki:" + w.ID, Kind: "wiki",
		Category: w.Category, Tags: w.Tags, Chunks: len(parts),
		Chars: len([]rune(w.Content)), CreatedAt: w.UpdatedAt, UpdatedAt: w.UpdatedAt}
	return w, s.saveLocked()
}

func (s *Store) WikiDelete(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wiki[id] == nil {
		return false
	}
	delete(s.wiki, id)
	delete(s.docs, id)
	kept := s.chunks[:0]
	for _, c := range s.chunks {
		if c.DocID != id {
			kept = append(kept, c)
		}
	}
	s.chunks = kept
	_ = os.Remove(filepath.Join(s.dir, "wiki", id+".json"))
	_ = s.saveLocked()
	return true
}

// ---- Candidates (model writes; human confirms) ----

func (s *Store) Propose(c *Candidate) (*Candidate, error) {
	if strings.TrimSpace(c.Title) == "" || strings.TrimSpace(c.Content) == "" {
		return nil, fmt.Errorf("knowledge: candidate title/content required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c.ID = s.newID("cand", c.Title)
	c.CreatedAt = time.Now()
	s.cands = append(s.cands, c)
	return c, s.saveLocked()
}

func (s *Store) Candidates() []*Candidate {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cands == nil {
		return []*Candidate{}
	}
	return append([]*Candidate{}, s.cands...)
}

func (s *Store) DecideCandidate(id string, confirm bool) (*WikiEntry, error) {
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
	_ = s.saveLocked()
	s.mu.Unlock()
	if found == nil {
		return nil, fmt.Errorf("knowledge: candidate %s not found", id)
	}
	if !confirm {
		return nil, nil
	}
	return s.WikiPut(&WikiEntry{Title: found.Title, Category: found.Category,
		Tags: found.Tags, Content: found.Content})
}

var _ = strconv.Itoa
var _ = regexp.MustCompile
