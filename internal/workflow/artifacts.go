package workflow

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// Artifact is one indexed file product (P1-12): path + hash + metadata.
// File contents never enter model context through the index; consumers
// reference artifacts by id/path and read bounded excerpts.
type Artifact struct {
	ID         string         `json:"id"`
	WorkflowID string         `json:"workflow_id,omitempty"`
	NodeID     string         `json:"node_id,omitempty"`
	Path       string         `json:"path"` // workspace-relative, slash-separated
	SHA256     string         `json:"sha256"`
	Size       int64          `json:"size"`
	MediaType  string         `json:"media_type,omitempty"`
	Meta       map[string]any `json:"meta,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
}

// ArtifactIndex is the persistence interface for artifacts (SQLite
// artifacts table implements it later; memory is the default).
type ArtifactIndex interface {
	Register(a *Artifact) error
	Get(id string) (*Artifact, bool, error)
	List(workflowID string) ([]*Artifact, error)
}

// MemoryArtifactIndex is the in-memory default.
type MemoryArtifactIndex struct {
	mu    sync.Mutex
	items map[string]*Artifact
	seq   int
}

func NewMemoryArtifactIndex() *MemoryArtifactIndex {
	return &MemoryArtifactIndex{items: map[string]*Artifact{}}
}

func (ix *MemoryArtifactIndex) Register(a *Artifact) error {
	if a == nil || strings.TrimSpace(a.Path) == "" {
		return fmt.Errorf("workflow: artifact path is required")
	}
	if strings.ContainsRune(a.Path, '\x00') {
		return fmt.Errorf("workflow: artifact path contains NUL")
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if a.ID == "" {
		ix.seq++
		a.ID = fmt.Sprintf("art-%d", ix.seq)
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now()
	}
	cp := *a
	ix.items[a.ID] = &cp
	return nil
}

func (ix *MemoryArtifactIndex) Get(id string) (*Artifact, bool, error) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	a, ok := ix.items[id]
	if !ok {
		return nil, false, nil
	}
	cp := *a
	return &cp, true, nil
}

func (ix *MemoryArtifactIndex) List(workflowID string) ([]*Artifact, error) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	var out []*Artifact
	for _, a := range ix.items {
		if workflowID == "" || a.WorkflowID == workflowID {
			cp := *a
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// HashFile streams a file's SHA-256 without loading it into memory.
func HashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

// IndexFile hashes absPath and registers it under relPath.
func IndexFile(ix ArtifactIndex, workflowID, nodeID, relPath, absPath string, meta map[string]any) (*Artifact, error) {
	hash, size, err := HashFile(absPath)
	if err != nil {
		return nil, err
	}
	a := &Artifact{
		WorkflowID: workflowID, NodeID: nodeID, Path: relPath,
		SHA256: hash, Size: size, Meta: meta,
	}
	if err := ix.Register(a); err != nil {
		return nil, err
	}
	return a, nil
}
