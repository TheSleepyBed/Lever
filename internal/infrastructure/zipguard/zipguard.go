// Package zipguard holds the shared zip-package safety rules for
// in-memory package imports (workflow recipes, custom nodes):
// size/entry/total caps and zip-slip path rejection. Nothing here
// extracts to disk; callers validate entries against these rules
// before reading them.
package zipguard

import (
	"path"
	"strings"
)

const (
	// MaxBytes is the decoded .zip size cap.
	MaxBytes = 20 << 20
	// MaxEntries is the entry-count cap.
	MaxEntries = 500
	// MaxTotalBytes is the declared uncompressed total cap.
	MaxTotalBytes = 50 << 20
	// MaxBodyBytes caps base64/multipart request bodies carrying
	// a zip package.
	MaxBodyBytes = 32 << 20
)

// UnsafePath reports zip-slip shapes: absolute, drive-letter,
// backslash traversal, or any .. segment after cleaning.
func UnsafePath(name string) bool {
	if name == "" || strings.ContainsRune(name, 0) {
		return true
	}
	slash := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(slash, "/") {
		return true
	}
	if len(slash) >= 2 && slash[1] == ':' { // C:/... or C:...
		return true
	}
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return true
		}
	}
	clean := path.Clean(slash)
	return clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/")
}
