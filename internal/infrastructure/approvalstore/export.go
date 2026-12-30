package approvalstore

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"lever/internal/infrastructure/sqlite"
	"lever/internal/policy/approval"
)

// ExportLegacyJSON is the read-only downgrade tool (M12
// migration doc §5.2): it writes every approval_cards row in
// the legacy approvals.json shape (a bare JSON array of
// approval.Request) so an old build can read the cards after a
// downgrade. It opens state.db read-only — no migration, no
// writes, no import — and it is one-way transport, not
// dual-write: decisions made in the DB after the export do not
// flow back, and re-importing the file into a current build
// merges by content hash without overwriting DB rows.
//
// dbPath is the state.db file; out is the approvals.json path
// to create. An existing out file is refused (never clobber a
// live legacy registry). Returns the number of cards exported.
func ExportLegacyJSON(dbPath, out string) (int, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return 0, fmt.Errorf("approvalstore: export: %w", err)
	}
	db, err := sqlite.Open(dbPath, sqlite.ReadOnlySource())
	if err != nil {
		return 0, fmt.Errorf("approvalstore: export open read-only: %w", err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT ` + cardCols + ` FROM approval_cards
		ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return 0, fmt.Errorf("approvalstore: export read cards (is this a migrated state.db?): %w", err)
	}
	defer rows.Close()
	cards := []*approval.Request{}
	for rows.Next() {
		r, err := scanCard(rows)
		if err != nil {
			return 0, fmt.Errorf("approvalstore: export scan card: %w", err)
		}
		cards = append(cards, r)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("approvalstore: export read cards: %w", err)
	}
	raw, err := json.MarshalIndent(cards, "", "  ")
	if err != nil {
		return 0, err
	}
	if dir := filepath.Dir(out); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return 0, err
		}
	}
	f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, fmt.Errorf("approvalstore: export create %s (refusing to overwrite): %w", out, err)
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		f.Close()
		_ = os.Remove(out)
		return 0, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(out)
		return 0, err
	}
	return len(cards), nil
}

// WriteLegacyJSON is ExportLegacyJSON's encoding half over an
// already-open store, for tests and callers holding the handle.
func (s *Store) WriteLegacyJSON(w io.Writer) (int, error) {
	cards, err := s.List("")
	if err != nil {
		return 0, err
	}
	if cards == nil {
		cards = []*approval.Request{}
	}
	raw, err := json.MarshalIndent(cards, "", "  ")
	if err != nil {
		return 0, err
	}
	if _, err := w.Write(append(raw, '\n')); err != nil {
		return 0, err
	}
	return len(cards), nil
}
