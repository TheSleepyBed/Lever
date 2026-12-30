// Package atomicfile is the single home for crash-safe file
// replacement (P2-3, ADR-0011). Before this package roughly fifteen
// call sites hand-rolled tmp+rename with drifting details: fixed
// ".tmp" names that collide across processes, missing fsync,
// missing permission forcing, and only some of them carrying the
// Windows rename-over-existing fallback. The posture here is the
// union of the strongest variants (knowledge R04-05, recipes /
// customnode, daemon dsh profile):
//
//   - unique temp file in the same directory (cross-process safe,
//     rename stays on one filesystem);
//   - permission forced on the temp file before it becomes visible
//     under the real name;
//   - write + fsync + close, then rename;
//   - if rename fails (Windows rename-over-existing), fall back to
//     a direct write + chmod so the save is not lost;
//   - best-effort directory fsync after a successful rename
//     (unsupported on some platforms, where rename durability is
//     the OS's business).
//
// The parent directory is NOT created: callers own directory
// creation and its permissions, as before.
package atomicfile

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// WriteFile atomically replaces path with data at perm. A
// concurrent reader sees the old file or the new one, never a
// truncated half-write; a crash mid-write leaves the old file.
func WriteFile(path string, data []byte, perm os.FileMode) error {
	return replace(path, perm, true, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	}, data)
}

// WriteFileStrict is WriteFile without the direct-write
// fallback: if rename fails, the error surfaces and the old
// file is untouched. Required where path may be a symlink the
// rename must replace rather than follow (user file tools:
// following it could truncate a target outside the workspace).
func WriteFileStrict(path string, data []byte, perm os.FileMode) error {
	return replace(path, perm, false, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	}, nil)
}

// CopyFileStrict streams src into path with WriteFileStrict
// semantics (no fallback, symlink replaced not followed).
func CopyFileStrict(path string, src io.Reader, perm os.FileMode) error {
	return replace(path, perm, false, func(w io.Writer) error {
		_, err := io.Copy(w, src)
		return err
	}, nil)
}

func replace(path string, perm os.FileMode, fallback bool, write func(io.Writer) error, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath) // no-op after a successful rename
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := write(tmp); err != nil {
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
	if err := os.Rename(tmpPath, path); err != nil {
		if !fallback {
			return err
		}
		// Windows rename-over-existing can fail; fall back to a
		// direct write (still perm) rather than losing the save.
		// This is the fallback auth/settings/recipes always had;
		// sites that lacked it gain it here.
		if werr := os.WriteFile(path, data, perm); werr != nil {
			return werr
		}
		_ = os.Chmod(path, perm)
		return nil
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// PreserveCorrupt renames a damaged store file aside so its bytes
// survive for manual recovery; it returns the kept path (the
// original path when the rename itself failed — file untouched).
// The kept name is <path>.corrupt-<unix>, with a numeric suffix if
// that name is taken, so a second corruption never overwrites the
// first preserved copy.
func PreserveCorrupt(path string) string {
	kept := fmt.Sprintf("%s.corrupt-%d", path, time.Now().Unix())
	for i := 1; ; i++ {
		if _, err := os.Stat(kept); os.IsNotExist(err) {
			break
		}
		kept = fmt.Sprintf("%s.corrupt-%d-%d", path, time.Now().Unix(), i)
	}
	if err := os.Rename(path, kept); err != nil {
		return path
	}
	return kept
}
