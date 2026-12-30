package database

// M12 step 5: one-time import of the legacy approvals.json
// NodeApproval cards into approval_cards.
//
// Rules (docs/architecture/M12_MIGRATION_AND_ROLLBACK.md §3):
//   - Runs on every Open/Migrate after schema migration, but
//     each distinct file content imports exactly once: the
//     content hash is recorded in migration_state inside the
//     import transaction, so a crash mid-import rolls back
//     (marker included) and the next open re-runs cleanly,
//     while a re-open with the same file is a no-op.
//   - Merge, never overwrite: an ID already in approval_cards
//     with identical content is skipped; with different
//     content the DB row wins (a terminal card is never
//     overwritten or resurrected) and the JSON card is
//     isolated to approvals-import-conflicts-<ts>.json.
//   - Duplicate IDs inside the file keep the newest
//     created_at; the rest are isolated the same way.
//   - Pending uniqueness (one pending card per workflow/node,
//     the partial unique index): the newest created_at stays
//     pending, the others become cancelled with reason
//     superseded-by-import — including a pre-existing DB
//     pending card superseded by a newer JSON card.
//   - A card with an unknown status, an unparseable time, a
//     wrong-typed field or no id is isolated whole; the rest
//     import. Unknown statuses are never guessed.
//   - A corrupt file (not a JSON array) is preserved as
//     approvals.json.corrupt-<ts> and the open proceeds empty,
//     matching the legacy registrystore behaviour; if the
//     preserve rename fails the open fails instead of
//     empty-starting over the only copy.
//   - After a successful import the file is renamed to
//     approvals.json.migrated-<ts> (kept, not deleted) so the
//     DB is the only live fact source; the registrystore JSON
//     read path itself is retained for now (cleanup step 7).
//
// The card shape is mirrored locally instead of importing
// policy/approval: database is the schema owner and must not
// depend on a domain package. Field names are the historical
// approvals.json keys; approvalstore tests pin the round-trip
// against approval.Request.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"lever/internal/infrastructure/atomicfile"
)

const approvalsImportMarker = "approvals_json_import_sha256"

// importFailHook is a test-only fault-injection point: when
// set, it runs inside the import transaction after the card
// writes, simulating a crash before commit.
var importFailHook func() error

type importCard struct {
	ID          string   `json:"id"`
	WorkflowID  string   `json:"workflow_id"`
	NodeID      string   `json:"node_id"`
	Title       string   `json:"title"`
	Detail      string   `json:"detail"`
	Risk        string   `json:"risk"`
	Scope       string   `json:"scope"`
	Files       []string `json:"files"`
	Commands    []string `json:"commands"`
	Hash        string   `json:"hash"`
	ContentHash string   `json:"content_hash"`
	Role        string   `json:"role"`
	Action      string   `json:"action"`
	Path        string   `json:"path"`
	Budget      string   `json:"budget"`
	Reversible  bool     `json:"reversible"`
	Status      string   `json:"status"`
	CreatedAt   string   `json:"created_at"`
	ExpiresAt   string   `json:"expires_at"`
	DecidedAt   string   `json:"decided_at"`
	DecidedBy   string   `json:"decided_by"`
	Reason      string   `json:"reason"`

	created time.Time
	expires *time.Time
	decided *time.Time
	raw     json.RawMessage
	index   int
}

var importStatuses = map[string]bool{
	"pending": true, "approved": true, "rejected": true,
	"expired": true, "cancelled": true,
}

type isolatedCard struct {
	Reason string          `json:"reason"`
	Card   json.RawMessage `json:"card"`
}

func (d *DB) importApprovalsJSON() error {
	dir := filepath.Dir(d.path)
	src := filepath.Join(dir, "approvals.json")
	raw, err := os.ReadFile(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("database: read approvals.json for import: %w", err)
	}
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])

	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		// Corrupt legacy file: preserve the bytes and start
		// empty, exactly as the JSON store did — but never
		// proceed if the only copy could not be preserved.
		if kept := atomicfile.PreserveCorrupt(src); kept == src {
			return fmt.Errorf("database: approvals.json is corrupt (%v) and could not be preserved aside; refusing to open over it", err)
		}
		return nil
	}

	// Parse + validate per card; bad cards isolate, good
	// cards import. Duplicate IDs keep the newest created_at
	// (later file position wins ties).
	var isolated []isolatedCard
	byID := map[string]*importCard{}
	var order []string
	for i, item := range items {
		card, reason := parseImportCard(item, i)
		if reason != "" {
			isolated = append(isolated, isolatedCard{Reason: reason, Card: item})
			continue
		}
		if prev, dup := byID[card.ID]; dup {
			if card.created.Before(prev.created) {
				isolated = append(isolated, isolatedCard{
					Reason: "duplicate id in approvals.json; newer card kept", Card: item})
				continue
			}
			isolated = append(isolated, isolatedCard{
				Reason: "duplicate id in approvals.json; newer card kept", Card: prev.raw})
			byID[card.ID] = card
			continue
		}
		byID[card.ID] = card
		order = append(order, card.ID)
	}
	cards := make([]*importCard, 0, len(order))
	for _, id := range order {
		cards = append(cards, byID[id])
	}

	err = d.InTx(func(q Querier) error {
		ctx := context.Background()
		var marker string
		err := q.QueryRowContext(ctx,
			`SELECT value FROM migration_state WHERE key = ?`,
			approvalsImportMarker).Scan(&marker)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("database: read approvals import marker: %w", err)
		}
		if marker == hash {
			return nil // this exact content already imported
		}
		extra, err := mergeImportCards(ctx, q, cards)
		if err != nil {
			return err
		}
		isolated = append(isolated, extra...)
		if len(isolated) > 0 {
			// Written before commit while the write lock is
			// held: a crash after commit must not lose the
			// isolation record, and the original file is
			// renamed to .migrated-* only after commit, so
			// the cards survive either way. A rolled-back
			// import may leave an orphan conflicts file;
			// the re-run writes a fresh one.
			if err := writeImportConflicts(dir, isolated); err != nil {
				return err
			}
		}
		if importFailHook != nil {
			if err := importFailHook(); err != nil {
				return err
			}
		}
		if _, err := q.ExecContext(ctx,
			`INSERT INTO migration_state (key, value, updated_at) VALUES (?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value,
				updated_at = excluded.updated_at`,
			approvalsImportMarker, hash, fmtTimeUTC(time.Now())); err != nil {
			return fmt.Errorf("database: record approvals import marker: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Retire the legacy file (kept as rollback material). If
	// its content changed since we read it, a legacy writer
	// is still active: leave it for the next open to merge.
	if now, rerr := os.ReadFile(src); rerr == nil {
		nowSum := sha256.Sum256(now)
		if hex.EncodeToString(nowSum[:]) != hash {
			return nil
		}
	} else if errors.Is(rerr, os.ErrNotExist) {
		return nil // a concurrent opener retired it
	} else {
		return fmt.Errorf("database: re-read approvals.json after import: %w", rerr)
	}
	dst := filepath.Join(dir, "approvals.json.migrated-"+
		time.Now().UTC().Format("20060102T150405.000000000")+"Z")
	if err := os.Rename(src, dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("database: retire approvals.json after import: %w", err)
	}
	return nil
}

func parseImportCard(item json.RawMessage, index int) (*importCard, string) {
	var card importCard
	if err := json.Unmarshal(item, &card); err != nil {
		return nil, "unparseable card: " + err.Error()
	}
	card.raw = item
	card.index = index
	if card.ID == "" {
		return nil, "card has no id"
	}
	if !importStatuses[card.Status] {
		return nil, fmt.Sprintf("unknown status %q", card.Status)
	}
	var err error
	if card.CreatedAt != "" {
		if card.created, err = time.Parse(time.RFC3339Nano, card.CreatedAt); err != nil {
			return nil, "unparseable created_at: " + err.Error()
		}
	}
	if card.ExpiresAt != "" {
		t, err := time.Parse(time.RFC3339Nano, card.ExpiresAt)
		if err != nil {
			return nil, "unparseable expires_at: " + err.Error()
		}
		card.expires = &t
	}
	if card.DecidedAt != "" {
		t, err := time.Parse(time.RFC3339Nano, card.DecidedAt)
		if err != nil {
			return nil, "unparseable decided_at: " + err.Error()
		}
		card.decided = &t
	}
	return &card, ""
}

// storedCard is one existing approval_cards row, in import
// comparison shape.
type storedCard struct {
	card    importCard
	created time.Time
}

func mergeImportCards(ctx context.Context, q Querier, cards []*importCard) ([]isolatedCard, error) {
	existing, err := loadStoredCards(ctx, q)
	if err != nil {
		return nil, err
	}
	var isolated []isolatedCard
	var inserts []*importCard
	for _, card := range cards {
		if prev, ok := existing[card.ID]; ok {
			if sameImportCard(prev, card) {
				continue // identical re-import: skip
			}
			isolated = append(isolated, isolatedCard{
				Reason: "id already in approval_cards with different content; DB row kept, JSON card not applied",
				Card:   card.raw})
			continue
		}
		inserts = append(inserts, card)
	}

	// Pending uniqueness across existing DB rows and inserts:
	// newest created_at per (workflow,node) stays pending.
	type pendingRef struct {
		id      string
		created time.Time
		fromDB  bool
		card    *importCard // nil for DB rows
	}
	groups := map[string][]pendingRef{}
	key := func(wf, node string) string { return wf + "\x00" + node }
	for id, prev := range existing {
		if prev.card.Status == "pending" {
			k := key(prev.card.WorkflowID, prev.card.NodeID)
			groups[k] = append(groups[k], pendingRef{id: id, created: prev.created, fromDB: true})
		}
	}
	for _, card := range inserts {
		if card.Status == "pending" {
			k := key(card.WorkflowID, card.NodeID)
			groups[k] = append(groups[k], pendingRef{id: card.ID, created: card.created, card: card})
		}
	}
	now := time.Now()
	for _, refs := range groups {
		if len(refs) < 2 {
			continue
		}
		sort.Slice(refs, func(i, j int) bool {
			if !refs[i].created.Equal(refs[j].created) {
				return refs[i].created.After(refs[j].created) // newest first
			}
			return refs[i].fromDB && !refs[j].fromDB // DB row wins ties
		})
		for _, loser := range refs[1:] {
			if loser.fromDB {
				if _, err := q.ExecContext(ctx,
					`UPDATE approval_cards SET status = 'cancelled',
						decided_by = 'import', decided_at = ?,
						reason = 'superseded-by-import'
					 WHERE id = ? AND status = 'pending'`,
					fmtTimeUTC(now), loser.id); err != nil {
					return nil, fmt.Errorf("database: supersede pending card %s: %w", loser.id, err)
				}
			} else {
				loser.card.Status = "cancelled"
				loser.card.DecidedBy = "import"
				loser.card.Reason = "superseded-by-import"
				t := now
				loser.card.decided = &t
			}
		}
	}

	// Cancelled/terminal inserts first so a superseded DB row
	// is already cancelled before the winning pending insert
	// hits the partial unique index.
	sort.SliceStable(inserts, func(i, j int) bool {
		return inserts[i].Status != "pending" && inserts[j].Status == "pending"
	})
	for _, card := range inserts {
		if err := insertImportCard(ctx, q, card); err != nil {
			return nil, err
		}
	}
	return isolated, nil
}

func loadStoredCards(ctx context.Context, q Querier) (map[string]*storedCard, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, workflow_id, node_id, title,
		detail, risk, scope, files_json, commands_json, hash, content_hash,
		role, action, path, budget, reversible, status, created_at,
		expires_at, decided_at, decided_by, reason FROM approval_cards`)
	if err != nil {
		return nil, fmt.Errorf("database: load approval_cards for import: %w", err)
	}
	defer rows.Close()
	out := map[string]*storedCard{}
	for rows.Next() {
		var c importCard
		var filesJSON, commandsJSON, created string
		var expires, decided *string
		var reversible int
		if err := rows.Scan(&c.ID, &c.WorkflowID, &c.NodeID, &c.Title,
			&c.Detail, &c.Risk, &c.Scope, &filesJSON, &commandsJSON, &c.Hash,
			&c.ContentHash, &c.Role, &c.Action, &c.Path, &c.Budget,
			&reversible, &c.Status, &created, &expires, &decided,
			&c.DecidedBy, &c.Reason); err != nil {
			return nil, err
		}
		c.Reversible = reversible != 0
		_ = json.Unmarshal([]byte(filesJSON), &c.Files)
		_ = json.Unmarshal([]byte(commandsJSON), &c.Commands)
		sc := &storedCard{card: c}
		sc.created, _ = time.Parse(time.RFC3339Nano, created)
		sc.card.created = sc.created
		if expires != nil {
			if t, err := time.Parse(time.RFC3339Nano, *expires); err == nil {
				sc.card.expires = &t
			}
		}
		if decided != nil {
			if t, err := time.Parse(time.RFC3339Nano, *decided); err == nil {
				sc.card.decided = &t
			}
		}
		out[c.ID] = sc
	}
	return out, rows.Err()
}

func sameImportCard(prev *storedCard, card *importCard) bool {
	a := &prev.card
	if a.WorkflowID != card.WorkflowID || a.NodeID != card.NodeID ||
		a.Title != card.Title || a.Detail != card.Detail ||
		a.Risk != card.Risk || a.Scope != card.Scope ||
		a.Hash != card.Hash || a.ContentHash != card.ContentHash ||
		a.Role != card.Role || a.Action != card.Action ||
		a.Path != card.Path || a.Budget != card.Budget ||
		a.Reversible != card.Reversible || a.Status != card.Status ||
		a.DecidedBy != card.DecidedBy || a.Reason != card.Reason {
		return false
	}
	if !equalStrings(a.Files, card.Files) || !equalStrings(a.Commands, card.Commands) {
		return false
	}
	return a.created.Equal(card.created) &&
		equalTimePtr(a.expires, card.expires) &&
		equalTimePtr(a.decided, card.decided)
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func insertImportCard(ctx context.Context, q Querier, card *importCard) error {
	filesJSON, _ := json.Marshal(orEmpty(card.Files))
	commandsJSON, _ := json.Marshal(orEmpty(card.Commands))
	var expires, decided any
	if card.expires != nil {
		expires = fmtTimeUTC(*card.expires)
	}
	if card.decided != nil {
		decided = fmtTimeUTC(*card.decided)
	}
	reversible := 0
	if card.Reversible {
		reversible = 1
	}
	if _, err := q.ExecContext(ctx, `INSERT INTO approval_cards
		(id, workflow_id, node_id, title, detail, risk, scope, files_json,
		 commands_json, hash, content_hash, role, action, path, budget,
		 reversible, status, created_at, expires_at, decided_at,
		 decided_by, reason)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		card.ID, card.WorkflowID, card.NodeID, card.Title, card.Detail,
		card.Risk, card.Scope, string(filesJSON), string(commandsJSON),
		card.Hash, card.ContentHash, card.Role, card.Action, card.Path,
		card.Budget, reversible, card.Status, fmtTimeUTC(card.created),
		expires, decided, card.DecidedBy, card.Reason); err != nil {
		return fmt.Errorf("database: import approval card %s: %w", card.ID, err)
	}
	return nil
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// fmtTimeUTC is the approval_cards timestamp format: UTC
// RFC3339Nano, matching the other state.db tables (instants
// preserved; the legacy JSON offset spelling is not).
func fmtTimeUTC(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func writeImportConflicts(dir string, isolated []isolatedCard) error {
	raw, err := json.MarshalIndent(isolated, "", "  ")
	if err != nil {
		return err
	}
	name := filepath.Join(dir, "approvals-import-conflicts-"+
		time.Now().UTC().Format("20060102T150405.000000000")+"Z.json")
	if err := os.WriteFile(name, raw, 0o600); err != nil {
		return fmt.Errorf("database: write approvals import conflicts: %w", err)
	}
	return nil
}
