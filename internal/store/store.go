// Package store owns Nereus's SQLite database: opening it, applying the
// embedded migrations, and the transaction helper domain adapters share.
//
// Per-capability store interfaces (the narrow ports domain services talk
// to) land with the capabilities that define their queries; this package
// deliberately stops at *sql.DB plus WithTx so no unused surface accumulates.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// FileName is the database file inside the data directory.
const FileName = "nereus.db"

// Open opens (creating if needed) the database in dataDir and applies every
// pending migration. DSN pragmas give each pooled connection WAL mode,
// foreign-key enforcement, a busy timeout, and immediate transactions:
// concurrent writers serialize, and a transaction's reads see the latest
// committed state.
func Open(ctx context.Context, dataDir string) (*sql.DB, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir %s: %w", dataDir, err)
	}
	dsn := filepath.Join(dataDir, FileName) +
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)" +
		"&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	// SQLite is single-writer: one connection makes contention queue in
	//-process instead of surfacing as SQLITE_BUSY, and guarantees every
	// statement sees the same per-connection pragmas.
	db.SetMaxOpenConns(1)
	if err := verifyPragmas(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := migrate(ctx, db, migrationFiles); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// verifyPragmas confirms the guarantee the DSN promises actually took
// effect. The driver parses the DSN query silently and drops misparsed
// _pragma entries (a data dir containing '?' shifts the query boundary),
// so degrade-quietly is the failure mode to catch: every parse failure
// that drops foreign_keys also drops journal_mode or fails the connection,
// and journal_mode is persistent per database while the pool is one
// connection, so checking it here covers the whole degradation surface.
// Foreign-key enforcement itself is pinned by the schema tests.
func verifyPragmas(ctx context.Context, db *sql.DB) error {
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return fmt.Errorf("read journal_mode: %w", err)
	}
	if !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("journal_mode is %q, want wal: check --data-dir for '?', '%%' or '#'", mode)
	}
	return nil
}

// WithTx runs fn in a single transaction: commit when fn returns nil,
// rollback otherwise. Domain services use it so a state change and its
// audit event land atomically.
//
// Contract: fn may use tx and nothing else. The pool holds exactly one
// connection and the transaction holds it for the callback's lifetime, so
// querying db inside fn waits forever for a second connection that can
// never be released; pass state through the caller's types instead.
func WithTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) (err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	// A panicking fn would otherwise leak the open transaction and, on the
	// single-connection pool, wedge every later query. Restore and re-panic.
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
	}()
	if err := fn(tx); err != nil {
		// Best-effort rollback: the caller's error is the one that matters.
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// migration is one ordered schema change with its recorded version.
type migration struct {
	version   int
	name      string
	statement string
}

// migrate applies every migration not yet recorded in schema_migrations,
// oldest first. Each migration and its version record commit together, so
// a failed migration leaves the database exactly as it was before.
func migrate(ctx context.Context, db *sql.DB, fsys fs.FS) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		applied_at TEXT NOT NULL DEFAULT (datetime('now'))
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	migrations, err := loadMigrations(fsys)
	if err != nil {
		return err
	}
	for _, m := range migrations {
		var one int
		err := db.QueryRowContext(ctx,
			`SELECT 1 FROM schema_migrations WHERE version = ?`, m.version).Scan(&one)
		if err == nil {
			continue // already applied: re-running migrations is a no-op
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check migration %d: %w", m.version, err)
		}
		if err := applyMigration(ctx, db, m); err != nil {
			return err
		}
	}
	return nil
}

// applyMigration runs one migration statement and records its version in
// the same transaction.
func applyMigration(ctx context.Context, db *sql.DB, m migration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration %d: %w", m.version, err)
	}
	defer func() { _ = tx.Rollback() }() // no-op after a successful commit
	if _, err := tx.ExecContext(ctx, m.statement); err != nil {
		return fmt.Errorf("apply migration %d (%s): %w", m.version, m.name, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, name) VALUES (?, ?)`, m.version, m.name); err != nil {
		return fmt.Errorf("record migration %d: %w", m.version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %d: %w", m.version, err)
	}
	return nil
}

// loadMigrations reads migrations/*.sql named NNNN_name.sql, sorted by
// version. Duplicate versions are rejected: order would be ambiguous.
func loadMigrations(fsys fs.FS) ([]migration, error) {
	entries, err := fs.Glob(fsys, "migrations/*.sql")
	if err != nil {
		return nil, fmt.Errorf("list migrations: %w", err)
	}
	var migrations []migration
	seen := map[int]bool{}
	for _, path := range entries {
		base := filepath.Base(path)
		head, name, ok := strings.Cut(base, "_")
		version, atoiErr := strconv.Atoi(head)
		if !ok || atoiErr != nil {
			return nil, fmt.Errorf("migration %s: want NNNN_name.sql", base)
		}
		if seen[version] {
			return nil, fmt.Errorf("migration %s: duplicate version %d", base, version)
		}
		seen[version] = true
		body, err := fs.ReadFile(fsys, path)
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", base, err)
		}
		migrations = append(migrations, migration{version: version, name: name, statement: string(body)})
	}
	sort.Slice(migrations, func(i, j int) bool { return migrations[i].version < migrations[j].version })
	return migrations, nil
}
