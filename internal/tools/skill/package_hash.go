package skill

// Managed zip-package integrity (R04-03). Approval used to lock
// only the zip's raw-bytes hash recorded in the registry; nothing
// re-checked the extracted files on disk, so replacing a script
// in the managed dir after approval still ran as "approved".
// The raw zip hash cannot be recomputed from extracted files, so
// approval now also captures a canonical hash of the package
// contents (the .lever-package.json marker plus every file it
// lists), and sync/start re-compute and compare before anything
// executes. A mismatch (or a missing baseline from before this
// check existed) refuses and marks the capability needs_review:
// re-approving captures a fresh baseline. Files not listed in
// the marker (runtime logs/caches a server writes into its cwd)
// are not hashed; tampering with any approved package file is.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type packageMarker struct {
	PackageHash string   `json:"package_hash"`
	Entry       string   `json:"entry"`
	Files       []string `json:"files"`
}

// hashManagedPackage computes the canonical content hash of the
// managed package dir. It also returns the marker so callers can
// cross-check the recorded zip package_hash.
func hashManagedPackage(dir string) (string, *packageMarker, error) {
	markerRaw, err := os.ReadFile(filepath.Join(dir, ".lever-package.json"))
	if err != nil {
		return "", nil, fmt.Errorf("read package marker: %w", err)
	}
	var marker packageMarker
	if err := json.Unmarshal(markerRaw, &marker); err != nil {
		return "", nil, fmt.Errorf("parse package marker: %w", err)
	}
	if len(marker.Files) == 0 {
		return "", nil, fmt.Errorf("package marker lists no files")
	}
	// Extraction stripped the entry's wrapping folder; apply the
	// same rule to map zip paths to on-disk relative paths.
	root := ""
	if i := strings.LastIndex(marker.Entry, "/"); i >= 0 {
		root = marker.Entry[:i+1]
	}
	rels := make([]string, 0, len(marker.Files))
	seen := map[string]bool{}
	for _, f := range marker.Files {
		rel := strings.TrimPrefix(f, root)
		if rel == "" || rel == ".lever-package.json" {
			continue
		}
		clean := filepath.Clean(filepath.FromSlash(rel))
		if filepath.IsAbs(clean) || clean == ".." ||
			strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return "", nil, fmt.Errorf("package file %q escapes the managed dir", f)
		}
		if seen[clean] {
			return "", nil, fmt.Errorf("package marker lists %q twice", f)
		}
		seen[clean] = true
		rels = append(rels, clean)
	}
	sort.Strings(rels)
	h := sha256.New()
	h.Write(markerRaw)
	h.Write([]byte{0})
	for _, rel := range rels {
		path := filepath.Join(dir, rel)
		st, err := os.Lstat(path)
		if err != nil {
			return "", nil, fmt.Errorf("package file %s: %w", rel, err)
		}
		if !st.Mode().IsRegular() {
			// Symlinks/devices in a managed package are tampering:
			// extraction only ever wrote regular files.
			return "", nil, fmt.Errorf("package file %s is not a regular file", rel)
		}
		fmt.Fprintf(h, "%s\x00%d\x00", filepath.ToSlash(rel), st.Size())
		fh, err := os.Open(path)
		if err != nil {
			return "", nil, err
		}
		_, copyErr := io.Copy(h, fh)
		closeErr := fh.Close()
		if copyErr != nil {
			return "", nil, copyErr
		}
		if closeErr != nil {
			return "", nil, closeErr
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), &marker, nil
}
