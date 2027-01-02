package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/sqlite"
)

// ErrVersionTooNew is returned when the database on disk was
// migrated by a newer build than this one. Opening is refused
// before any write: an old daemon/collab process must not
// silently run against (and downgrade) a newer schema.
var ErrVersionTooNew = errors.New("database: schema version newer than this build supports")

// ErrChecksumMismatch is returned when a recorded migration
// checksum does not match this build's migration definition.
var ErrChecksumMismatch = errors.New("database: migration checksum mismatch")

// migrateMu serializes migration across handles in this
// process (state.Open + storage.Open in tests, or a reopen
// racing a Migrate call). Cross-process exclusion stays with
// SQLite: BEGIN IMMEDIATE per step plus snapshot retry below —
// no application lock file (M12 design §6/§7).
var migrateMu sync.Mutex

// DB is the one handle to state.db. The process that opens it
// owns it; repositories (state.Store, storage.DB) borrow SQL()
// and do not close it. Close is idempotent.
type DB struct {
	sql  *sql.DB // never nilled: borrowers read it unlocked
	path string

	mu        sync.Mutex // serializes Migrate within this process
	closeOnce sync.Once
	closeErr  error
}

// Open opens (creating if needed) the database at path with the
// durable posture, enforces the version gate, snapshots before
// migrating an existing database, and applies any pending
// migrations. Journal/synchronous/FK/busy_timeout are exactly
// the pre-M12 state+storage preset (sqlite.Durable).
func Open(path string) (*DB, error) {
	if path == "" {
		return nil, errors.New("database: empty database path")
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("database: create data dir: %w", err)
		}
	}
	// Pre-existing data is what a snapshot protects. A brand-new
	// file (or a zero-byte placeholder) with no approvals.json
	// beside it has nothing to roll back to, so first creation
	// does not litter the data dir with an empty snapshot.
	preExisting := false
	if st, err := os.Stat(path); err == nil && st.Size() > 0 {
		preExisting = true
	}
	if _, err := os.Stat(filepath.Join(dir, "approvals.json")); err == nil {
		preExisting = true
	}
	handle, err := sqlite.Open(path, sqlite.Durable("database"))
	if err != nil {
		return nil, err
	}
	d := &DB{sql: handle, path: path}
	if err := d.migrate(preExisting); err != nil {
		handle.Close()
		return nil, err
	}
	return d, nil
}

// SQL returns the shared *sql.DB (single pooled connection).
// Borrowers must not close it; the opener owns the lifetime.
func (d *DB) SQL() *sql.DB { return d.sql }

// Path returns the database file path as opened.
func (d *DB) Path() string { return d.path }

// Close closes the underlying handle. Idempotent; concurrent
// borrowers finish or fail with "database is closed".
func (d *DB) Close() error {
	d.closeOnce.Do(func() { d.closeErr = d.sql.Close() })
	return d.closeErr
}

// Migrate re-checks the gate and applies any pending steps.
// Idempotent: with nothing pending it writes nothing and takes
// no snapshot. (storage.DB.Migrate delegates here, preserving
// its historical public API.)
func (d *DB) Migrate() error {
	return d.migrate(true)
}

// Version returns the highest applied migration version (0 when
// none is recorded).
func (d *DB) Version() (int, error) {
	applied, err := readApplied(context.Background(), d.sql)
	if err != nil {
		return 0, err
	}
	max := 0
	for v := range applied {
		if v > max {
			max = v
		}
	}
	return max, nil
}

// TableNames lists user tables (diagnostics/tests).
func (d *DB) TableNames() ([]string, error) {
	rows, err := d.sql.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Querier is the subset of *sql.DB / *sql.Conn repository
// code runs against, inside or outside a transaction. It is
// exported for the infrastructure repositories that borrow
// this handle (state/storage/approvalstore); the raw handle
// itself never escapes infrastructure.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

type querier = Querier

// InTx runs fn inside one BEGIN IMMEDIATE transaction on a
// dedicated connection: the write lock is taken up front
// (busy_timeout queues the other process), and fn's writes
// commit or roll back together. This is the single
// cross-process decision-atomicity primitive for approval
// transactions (M12 steps 5-6) — CAS RowsAffected inside fn
// decides the first-decision winner; returning an error
// rolls everything back so the card/row stays pending and
// retryable. fn must use only the Querier it is given: the
// pool has one connection, so calling back into the handle
// (or another repository over it) deadlocks until
// busy_timeout. Keep fn short: no network/model/file IO
// beyond the approvals.json import's conflict record.
func (d *DB) InTx(fn func(q Querier) error) error {
	ctx := context.Background()
	conn, err := d.sql.Conn(ctx)
	if err != nil {
		return fmt.Errorf("database: tx conn: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("database: tx begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, `ROLLBACK`)
		}
	}()
	if err := fn(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("database: tx commit: %w", err)
	}
	committed = true
	return nil
}

// readApplied returns version -> recorded checksum ("" for
// pre-M12 rows). A missing schema_migrations table means no
// migration has ever been recorded (state-only legacy database
// or fresh file): version 0, not an error.
func readApplied(ctx context.Context, q querier) (map[int]string, error) {
	var exists int
	err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='schema_migrations'`).Scan(&exists)
	if err != nil {
		return nil, fmt.Errorf("database: read schema version: %w", err)
	}
	applied := map[int]string{}
	if exists == 0 {
		return applied, nil
	}
	cols, err := tableColumns(ctx, q, "schema_migrations")
	if err != nil {
		return nil, err
	}
	query := `SELECT version, '' FROM schema_migrations`
	if cols["checksum"] {
		query = `SELECT version, COALESCE(checksum, '') FROM schema_migrations`
	}
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("database: read schema version: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var v int
		var sum string
		if err := rows.Scan(&v, &sum); err != nil {
			return nil, err
		}
		applied[v] = sum
	}
	return applied, rows.Err()
}

func tableColumns(ctx context.Context, q querier, table string) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, fmt.Errorf("database: pragma %s: %w", table, err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

// checkGate enforces the version gate and checksum integrity
// against the applied set. It performs no writes.
func checkGate(applied map[int]string) error {
	known := map[int]migration{}
	for _, m := range migrations {
		known[m.version] = m
	}
	for v, sum := range applied {
		if v > CurrentVersion {
			return fmt.Errorf("%w: database is at schema version %d, this build supports up to %d; upgrade Lever or restore a pre-migration snapshot",
				ErrVersionTooNew, v, CurrentVersion)
		}
		if v <= 0 {
			return fmt.Errorf("database: corrupt schema_migrations version %d", v)
		}
		if m, ok := known[v]; ok && sum != "" && sum != m.checksum() {
			return fmt.Errorf("%w: version %d recorded %s, this build expects %s",
				ErrChecksumMismatch, v, sum, m.checksum())
		}
	}
	return nil
}

func pendingMigrations(applied map[int]string) []migration {
	var out []migration
	for _, m := range migrations {
		if _, ok := applied[m.version]; !ok {
			out = append(out, m)
		}
	}
	return out
}

func maxVersion(applied map[int]string) int {
	max := 0
	for v := range applied {
		if v > max {
			max = v
		}
	}
	return max
}

// migrate is the Open/Migrate core: schema steps first, then
// the one-time approvals.json data import (M12 step 5), which
// also runs when no schema step is pending so a legacy file
// restored beside a migrated database still merges.
func (d *DB) migrate(snapshotWanted bool) error {
	if err := d.migrateSchema(snapshotWanted); err != nil {
		return err
	}
	return d.importApprovalsJSON()
}

// migrateSchema applies pending schema steps. snapshotWanted
// reports whether pre-existing data must be snapshotted
// before the first pending step runs; snapshot failure
// refuses the migration (fail-closed, database left at its
// old version).
func (d *DB) migrateSchema(snapshotWanted bool) error {
	migrateMu.Lock()
	defer migrateMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	ctx := context.Background()
	applied, err := readApplied(ctx, d.sql)
	if err != nil {
		return err
	}
	if err := checkGate(applied); err != nil {
		return err
	}
	pending := pendingMigrations(applied)
	if len(pending) == 0 {
		return nil
	}
	var snap *snapshot
	if snapshotWanted {
		snap, err = d.takeSnapshotWithRetry(applied)
		if err != nil {
			return err
		}
		if snap == nil {
			// A concurrent opener finished migrating while our
			// snapshot contended with its write lock; nothing
			// is pending anymore.
			return nil
		}
		// Another process may have finished migrating while we
		// snapshotted; then our snapshot is not a pre-migration
		// image of anything pending — remove it and re-check.
		applied, err = readApplied(ctx, d.sql)
		if err != nil {
			return err
		}
		if err := checkGate(applied); err != nil {
			return err
		}
		pending = pendingMigrations(applied)
		if len(pending) == 0 {
			snap.discard()
			return nil
		}
	}
	for _, m := range pending {
		if err := d.applyMigration(ctx, m); err != nil {
			return err
		}
	}
	if snap != nil {
		snap.pruneOld()
	}
	return nil
}

// applyMigration runs one step in a single BEGIN IMMEDIATE
// transaction: DDL, legacy column additions and the version row
// commit or roll back together. BEGIN IMMEDIATE takes the write
// lock up front (busy_timeout queues the other process), and
// the applied set is re-read inside the lock, so a concurrent
// first-open that already applied this step is a no-op here.
func (d *DB) applyMigration(ctx context.Context, m migration) error {
	conn, err := d.sql.Conn(ctx)
	if err != nil {
		return fmt.Errorf("database: migrate v%d: %w", m.version, err)
	}
	defer conn.Close()
	// Ensure-style re-runs of earlier steps (below) can re-enter
	// a table-rebuild step (v5: v2's legacy columns are re-added
	// to the narrowed workflows table, then v5 rebuilds it
	// again), so FK must be off for this step whenever any
	// step it re-runs requires it — not only its own flag.
	// (Latent until v6: v5 was the last step, so its own flag
	// always covered the rebuild.)
	fkOff := m.disableForeignKeys
	for _, prev := range migrations {
		if prev.version < m.version && prev.disableForeignKeys {
			fkOff = true
		}
	}
	if fkOff {
		// Table-rebuild steps (v5): FK enforcement must be off
		// before BEGIN (the pragma is a no-op inside a
		// transaction) and is restored on this connection
		// afterwards; foreign_key_check gates the commit.
		if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
			return fmt.Errorf("database: migrate v%d fk off: %w", m.version, err)
		}
		defer func() { _, _ = conn.ExecContext(ctx, `PRAGMA foreign_keys=ON`) }()
	}
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("database: migrate v%d begin: %w", m.version, err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, `ROLLBACK`)
		}
	}()
	applied, err := readApplied(ctx, conn)
	if err != nil {
		return err
	}
	if err := checkGate(applied); err != nil {
		return err
	}
	if _, done := applied[m.version]; done {
		if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
			return fmt.Errorf("database: migrate v%d commit: %w", m.version, err)
		}
		committed = true
		return nil
	}
	// schema_migrations itself may predate the checksum column;
	// bring its shape current inside this transaction before
	// recording the step.
	if err := ensureMigrationsTable(ctx, conn); err != nil {
		return err
	}
	// Ensure-style: re-run earlier steps' statements before this
	// step's own. Every statement is CREATE/INSERT IF NOT EXISTS
	// or a probed column addition, so this is a no-op on a
	// well-formed database and completes the union on one whose
	// recorded version overstates its actual shape (the pre-M12
	// migrators were non-atomic and order-dependent; M12 does
	// not assume their output). Future steps must keep their
	// statements idempotent for this to stay safe.
	for _, prev := range migrations {
		if prev.version >= m.version {
			continue
		}
		if err := runStatements(ctx, conn, m, prev.statements); err != nil {
			return err
		}
		if err := addLegacyColumns(ctx, conn, m, prev.legacyColumns); err != nil {
			return err
		}
		if prev.apply != nil {
			if err := prev.apply(ctx, conn); err != nil {
				return err
			}
		}
		for _, stmt := range postLegacyStatements[prev.version] {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("database: migrate v%d (%s): %w\n%s",
					m.version, m.name, err, firstLine(stmt))
			}
		}
	}
	if err := runStatements(ctx, conn, m, m.statements); err != nil {
		return err
	}
	if err := addLegacyColumns(ctx, conn, m, m.legacyColumns); err != nil {
		return err
	}
	if m.apply != nil {
		if err := m.apply(ctx, conn); err != nil {
			return err
		}
	}
	if fkOff {
		rows, err := conn.QueryContext(ctx, `PRAGMA foreign_key_check`)
		if err != nil {
			return fmt.Errorf("database: migrate v%d fk check: %w", m.version, err)
		}
		violations := 0
		for rows.Next() {
			violations++
		}
		rerr := rows.Err()
		rows.Close()
		if rerr != nil {
			return fmt.Errorf("database: migrate v%d fk check: %w", m.version, rerr)
		}
		if violations > 0 {
			return fmt.Errorf("database: migrate v%d: %d foreign key violation(s) after rebuild; rolling back", m.version, violations)
		}
	}
	for _, stmt := range postLegacyStatements[m.version] {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("database: migrate v%d (%s): %w\n%s",
				m.version, m.name, err, firstLine(stmt))
		}
	}
	// Backfill checksums for rows recorded before checksums
	// existed (pre-M12 version 1), then record this step.
	for _, prev := range migrations {
		if prev.version < m.version {
			if _, err := conn.ExecContext(ctx,
				`UPDATE schema_migrations SET checksum = ? WHERE version = ? AND (checksum IS NULL OR checksum = '')`,
				prev.checksum(), prev.version); err != nil {
				return fmt.Errorf("database: migrate v%d backfill checksum: %w", m.version, err)
			}
		}
	}
	if _, err := conn.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at, checksum) VALUES (?, ?, ?)`,
		m.version, time.Now().UTC().Format(time.RFC3339Nano), m.checksum()); err != nil {
		return fmt.Errorf("database: migrate v%d record: %w", m.version, err)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("database: migrate v%d commit: %w", m.version, err)
	}
	committed = true
	return nil
}

func runStatements(ctx context.Context, conn querier, m migration, stmts []string) error {
	for _, stmt := range stmts {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("database: migrate v%d (%s): %w\n%s",
				m.version, m.name, err, firstLine(stmt))
		}
	}
	return nil
}

func addLegacyColumns(ctx context.Context, conn querier, m migration, legacy map[string]map[string]string) error {
	for table, cols := range legacy {
		existing, err := tableColumns(ctx, conn, table)
		if err != nil {
			return err
		}
		for col, ddl := range cols {
			if !existing[col] {
				if _, err := conn.ExecContext(ctx, ddl); err != nil {
					return fmt.Errorf("database: migrate v%d add %s.%s: %w",
						m.version, table, col, err)
				}
			}
		}
	}
	return nil
}

func ensureMigrationsTable(ctx context.Context, conn querier) error {
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL,
		checksum TEXT NOT NULL DEFAULT '')`); err != nil {
		return fmt.Errorf("database: ensure schema_migrations: %w", err)
	}
	cols, err := tableColumns(ctx, conn, "schema_migrations")
	if err != nil {
		return err
	}
	if !cols["checksum"] {
		if _, err := conn.ExecContext(ctx,
			`ALTER TABLE schema_migrations ADD COLUMN checksum TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("database: add schema_migrations.checksum: %w", err)
		}
	}
	return nil
}

// snapshot is one pre-migration image: a VACUUM INTO copy of
// the database plus a byte copy of approvals.json when present
// (approvals still live there until M12 step 5; the pair is the
// rollback unit). Retained: the newest two of each kind.
type snapshot struct {
	dir           string
	dbPath        string
	approvalsPath string // "" when no approvals.json existed
}

// takeSnapshotWithRetry snapshots, retrying while another
// process holds the write lock mid-migration (VACUUM INTO
// against a BEGIN IMMEDIATE writer can surface as busy/locked/
// disk-I/O rather than queueing). Returns (nil, nil) when the
// pending set drained under us — the other opener migrated, so
// no snapshot of ours is needed. Any other snapshot failure is
// fail-closed: migration is refused.
func (d *DB) takeSnapshotWithRetry(applied map[int]string) (*snapshot, error) {
	deadline := time.Now().Add(5 * time.Second)
	backoff := 50 * time.Millisecond
	for {
		snap, err := d.takeSnapshot(maxVersion(applied), CurrentVersion)
		if err == nil {
			return snap, nil
		}
		// Did the other opener finish while we contended?
		if now, rerr := readApplied(context.Background(), d.sql); rerr == nil {
			if gerr := checkGate(now); gerr != nil {
				return nil, gerr
			}
			if len(pendingMigrations(now)) == 0 {
				return nil, nil
			}
			applied = now
		}
		if !isContentionError(err) || time.Now().After(deadline) {
			return nil, fmt.Errorf("database: pre-migration snapshot failed, refusing to migrate: %w", err)
		}
		time.Sleep(backoff)
		if backoff < 250*time.Millisecond {
			backoff *= 2
		}
	}
}

func isContentionError(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "busy") ||
		strings.Contains(msg, "locked") ||
		strings.Contains(msg, "disk I/O error")
}

func (d *DB) takeSnapshot(from, to int) (*snapshot, error) {
	dir := filepath.Dir(d.path)
	ts := time.Now().UTC().Format("20060102T150405.000000000") + "Z"
	snap := &snapshot{
		dir:    dir,
		dbPath: filepath.Join(dir, fmt.Sprintf("pre-migrate-%d-%d-%s.db", from, to, ts)),
	}
	// VACUUM INTO gives a consistent image even while the other
	// process holds the file open; the target must not exist.
	target := "'" + strings.ReplaceAll(snap.dbPath, "'", "''") + "'"
	if _, err := d.sql.Exec(`VACUUM INTO ` + target); err != nil {
		_ = os.Remove(snap.dbPath) // partial image, if any
		return nil, fmt.Errorf("vacuum into %s: %w", snap.dbPath, err)
	}
	src := filepath.Join(dir, "approvals.json")
	if _, err := os.Stat(src); err == nil {
		dst := filepath.Join(dir, "approvals.json.pre-migrate-"+ts)
		if err := copyFileExclusive(src, dst); err != nil {
			_ = os.Remove(snap.dbPath)
			return nil, fmt.Errorf("copy approvals.json: %w", err)
		}
		snap.approvalsPath = dst
	} else if !errors.Is(err, os.ErrNotExist) {
		_ = os.Remove(snap.dbPath)
		return nil, err
	}
	return snap, nil
}

func copyFileExclusive(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

// discard removes a snapshot that turned out not to precede
// any migration by this process (a concurrent opener won).
func (s *snapshot) discard() {
	_ = os.Remove(s.dbPath)
	if s.approvalsPath != "" {
		_ = os.Remove(s.approvalsPath)
	}
}

// pruneOld keeps the newest two pre-migration snapshots of
// each kind. Best-effort: pruning failure never blocks or
// undoes a migration.
func (s *snapshot) pruneOld() {
	prunePattern(s.dir, "pre-migrate-*.db", 2)
	prunePattern(s.dir, "approvals.json.pre-migrate-*", 2)
}

func prunePattern(dir, pattern string, keep int) {
	matches, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil || len(matches) <= keep {
		return
	}
	type entry struct {
		path string
		mod  time.Time
	}
	entries := make([]entry, 0, len(matches))
	for _, p := range matches {
		if st, err := os.Stat(p); err == nil {
			entries = append(entries, entry{p, st.ModTime()})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].mod.Equal(entries[j].mod) {
			return entries[i].mod.After(entries[j].mod)
		}
		return entries[i].path > entries[j].path
	})
	for _, e := range entries[keep:] {
		_ = os.Remove(e.path)
	}
}
