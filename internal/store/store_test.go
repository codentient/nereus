package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openTemp opens a store in a fresh temp directory and closes it with the test.
func openTemp(t *testing.T) *sql.DB {
	t.Helper()
	db, err := Open(context.Background(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestOpenAppliesV0Schema(t *testing.T) {
	db := openTemp(t)
	var count int
	err := db.QueryRow(`SELECT count(*) FROM sqlite_master
		WHERE type = 'table' AND name IN
		('companies','agents','tasks','task_comments','ledger_entries','runs',
		 'run_steps','approvals','audit_events','schedules','jobs')`).Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, 11, count, "every v0 table must exist")
}

func TestOpenIsIdempotentAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	first, err := Open(ctx, dir)
	require.NoError(t, err)
	_, err = first.ExecContext(ctx, `INSERT INTO companies (name, goal) VALUES ('Acme', 'Sell things')`)
	require.NoError(t, err)
	require.NoError(t, first.Close())

	// Reopening must not re-apply migrations or lose data.
	second, err := Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })
	var name string
	require.NoError(t, second.QueryRow(`SELECT name FROM companies`).Scan(&name))
	assert.Equal(t, "Acme", name)
}

func TestOpenCreatesNestedDataDir(t *testing.T) {
	db, err := Open(context.Background(), filepath.Join(t.TempDir(), "a", "b"))
	require.NoError(t, err)
	require.NoError(t, db.Close())
}

func TestOpenRejectsUnusableDataDir(t *testing.T) {
	// A regular file cannot be a directory: MkdirAll must fail readably.
	file := filepath.Join(t.TempDir(), "blocker")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	_, err := Open(context.Background(), file)
	require.Error(t, err)
	assert.ErrorContains(t, err, "create data dir")
}

func TestOpenRejectsDataDirThatShiftsDSNQuery(t *testing.T) {
	// A '?' in the data dir shifts the DSN query boundary, so the driver
	// silently drops the journal_mode pragma. Open must fail fast rather
	// than hand back a database whose promises did not take effect.
	dir := filepath.Join(t.TempDir(), "di?r")
	_, err := Open(context.Background(), dir)
	require.Error(t, err)
	assert.ErrorContains(t, err, "journal_mode")
}

func TestPragmasAreActive(t *testing.T) {
	db := openTemp(t)
	var journal string
	require.NoError(t, db.QueryRow(`PRAGMA journal_mode`).Scan(&journal))
	assert.Equal(t, "wal", journal)
	var fk int
	require.NoError(t, db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk))
	assert.Equal(t, 1, fk)
}

func TestForeignKeysAreEnforced(t *testing.T) {
	db := openTemp(t)
	_, err := db.ExecContext(context.Background(),
		`INSERT INTO agents (company_id, name, role_title, provider, model, instructions)
		 VALUES (999, 'Ghost', 'x', 'gemini', 'm', 'i')`)
	require.Error(t, err, "insert with a dangling company_id must be rejected")
}

func TestWithTxCommitsOnSuccess(t *testing.T) {
	db := openTemp(t)
	err := WithTx(context.Background(), db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO companies (name, goal) VALUES ('A', 'g')`)
		return err
	})
	require.NoError(t, err)
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM companies`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestWithTxRollsBackOnFailure(t *testing.T) {
	db := openTemp(t)
	sentinel := errors.New("nope")
	err := WithTx(context.Background(), db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(context.Background(), `INSERT INTO companies (name, goal) VALUES ('A', 'g')`); err != nil {
			return err
		}
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM companies`).Scan(&count))
	assert.Equal(t, 0, count, "a failed transaction must leave no rows")
}

func TestWithTxRollsBackOnPanic(t *testing.T) {
	db := openTemp(t)
	assert.Panics(t, func() {
		_ = WithTx(context.Background(), db, func(*sql.Tx) error { panic("boom") })
	})
	// The pool must still work: the panicked transaction was rolled back.
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM companies`).Scan(&count))
	assert.Equal(t, 0, count)
}

func TestMigrateFailureLeavesSchemaUntouched(t *testing.T) {
	db := openTemp(t) // real schema already applied
	fsys := fstest.MapFS{
		"migrations/0004_broken.sql": &fstest.MapFile{
			Data: []byte(`CREATE TABLE fine (id INTEGER); CREATE TABLE oops (id INTEGER REFERENCES nowhere(id);`),
		},
	}
	err := migrate(context.Background(), db, fsys)
	require.Error(t, err)
	assert.ErrorContains(t, err, "apply migration 4")

	var count int
	require.NoError(t, db.QueryRow(
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name IN ('fine', 'oops')`).Scan(&count))
	assert.Equal(t, 0, count, "a failed migration must not leave partial tables behind")
}

func TestOpenFailsWhenMigrationStoreIsBroken(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(context.Background(), dir)
	require.NoError(t, err)
	// A view where the migrations table belongs: the runner must fail
	// readably through Open, not hand back a half-migrated database.
	_, err = db.ExecContext(context.Background(), `DROP TABLE schema_migrations`)
	require.NoError(t, err)
	_, err = db.ExecContext(context.Background(),
		`CREATE VIEW schema_migrations AS SELECT 1 AS v`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	_, err = Open(context.Background(), dir)
	require.Error(t, err)
}

func TestOpenRejectsCorruptDatabase(t *testing.T) {
	dir := t.TempDir()
	// Not a SQLite file: the migration runner must fail readably, not hang.
	require.NoError(t, os.WriteFile(filepath.Join(dir, FileName), []byte("not a database"), 0o600))
	_, err := Open(context.Background(), dir)
	require.Error(t, err)
	assert.ErrorContains(t, err, "file is not a database")
}

func TestWithTxOnClosedDBFailsReadably(t *testing.T) {
	db := openTemp(t)
	require.NoError(t, db.Close())
	err := WithTx(context.Background(), db, func(*sql.Tx) error { return nil })
	require.Error(t, err)
	assert.ErrorContains(t, err, "begin transaction")
}

func TestApplyMigrationOnClosedDBFailsReadably(t *testing.T) {
	db := openTemp(t)
	require.NoError(t, db.Close())
	err := applyMigration(context.Background(), db, migration{version: 1, name: "x", statement: "SELECT 1;"})
	require.Error(t, err)
	assert.ErrorContains(t, err, "begin migration 1")
}

func TestLoadMigrationsRejectsUnreadableFile(t *testing.T) {
	root := t.TempDir()
	// A directory named like a migration matches the glob but cannot be read.
	require.NoError(t, os.MkdirAll(filepath.Join(root, "migrations", "0001_x.sql"), 0o755))
	_, err := loadMigrations(os.DirFS(root))
	require.Error(t, err)
	assert.ErrorContains(t, err, "read migration 0001_x.sql")
}

func TestLoadMigrationsRejectsBadNames(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{
			name:    "missing version prefix",
			files:   map[string]string{"migrations/init.sql": "SELECT 1;"},
			wantErr: "want NNNN_name.sql",
		},
		{
			name:    "non-numeric version",
			files:   map[string]string{"migrations/one_x.sql": "SELECT 1;"},
			wantErr: "want NNNN_name.sql",
		},
		{
			name: "duplicate versions",
			files: map[string]string{
				"migrations/0001_a.sql": "SELECT 1;",
				"migrations/0001_b.sql": "SELECT 2;",
			},
			wantErr: "duplicate version 1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := fstest.MapFS{}
			for path, data := range tt.files {
				fsys[path] = &fstest.MapFile{Data: []byte(data)}
			}
			_, err := loadMigrations(fsys)
			require.Error(t, err)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestLoadMigrationsSortsByVersion(t *testing.T) {
	fsys := fstest.MapFS{
		"migrations/0002_two.sql": &fstest.MapFile{Data: []byte("SELECT 2;")},
		"migrations/0001_one.sql": &fstest.MapFile{Data: []byte("SELECT 1;")},
		"migrations/0010_ten.sql": &fstest.MapFile{Data: []byte("SELECT 10;")},
	}
	migrations, err := loadMigrations(fsys)
	require.NoError(t, err)
	var versions []int
	for _, m := range migrations {
		versions = append(versions, m.version)
	}
	assert.Equal(t, []int{1, 2, 10}, versions)
}
