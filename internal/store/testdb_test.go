package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
)

// Test database setup, and exactly what is (and is not) relaxed.
//
// Every store test used to open a fresh database, so every test paid
// for all migrations, and every migration test first rebuilt an old
// schema statement by statement in autocommit mode. On a disk where
// fsync is slow that is dozens of syncs of pure setup per test,
// before the behaviour under test runs once, and the package could
// hit the test timeout without anything being wrong.
//
// Two things are shared instead, neither of them production code:
//
//   - A fully migrated database is built once per test process by
//     the production Open (production journal mode, production
//     migrations, production sync settings), checkpointed, and
//     kept as bytes. newTestStore writes a copy into the test's own
//     directory and opens it with the production Open, so each test
//     still gets its own file, its own WAL and the ordinary startup
//     path — only the already-applied migrations are not replayed.
//     Fresh-database migration stays covered directly (the template
//     build itself, TestAuditFixMigrationGapAndPermissions,
//     TestUpgradeFrom0011WithPreMigrationSnapshot's fresh database,
//     and every legacy migration test below).
//   - An old schema ("through" a named migration) is likewise built
//     once per version per process and copied. Building that fixture
//     is not code under test, so its connection runs in one
//     transaction with synchronous=OFF; synchronous is a
//     per-connection setting, so nothing about it persists in the
//     file. The copy a migration test receives is an ordinary
//     delete-journal database at that schema, and the Open that
//     migrates it — the code under test — runs with untouched
//     production settings, pre-migration snapshot included.
//
// newTestStore additionally sets synchronous=OFF on its own
// connection. That drops only power-loss durability of a throwaway
// file: the database stays in WAL mode, transactions stay atomic
// and isolated within the process, and no statement's result
// changes. Tests whose subject is durability-adjacent — backup and
// check, the pre-migration snapshot, purge (secure_delete plus a
// truncating checkpoint), permissions, and migration itself — do
// not use it: they use newProductionTestStore or Open directly.
// Keep it that way when adding tests in those areas.
//
// The tests are not parallelised: some of them restate the
// package-level diskSpaceOf (attachment_hash_test.go), so running
// tests side by side would trade a setup cost that no longer
// dominates for a real race.

type dbTemplate struct {
	body []byte
	err  error
}

var (
	currentTemplateOnce sync.Once
	currentTemplate     dbTemplate

	legacyTemplateMu sync.Mutex
	legacyTemplates  = map[string]dbTemplate{}
)

// newTestStore opens a store on a throwaway copy of the fully
// migrated template database (see the file comment for what that
// does and does not relax).
func newTestStore(t *testing.T) *Store {
	t.Helper()
	currentTemplateOnce.Do(func() { currentTemplate = buildCurrentTemplate() })
	if currentTemplate.err != nil {
		t.Fatalf("migrated template database: %v", currentTemplate.err)
	}
	path := filepath.Join(t.TempDir(), "test.db")
	if err := os.WriteFile(path, currentTemplate.body, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// The pool is held to a single connection here, so the pragma
	// applies to every statement this store runs; a test that wants
	// the production pool uses Open. WAL is kept on purpose:
	// journal_mode=MEMORY would change checkpoint and concurrent
	// reader behaviour that ordinary tests may rely on.
	st.db.SetMaxOpenConns(1)
	if _, err := st.db.Exec(`PRAGMA synchronous=OFF`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// newProductionTestStore is newTestStore with nothing relaxed: a
// fresh database through the production Open, migrations and sync
// settings included. For backup/check, snapshot, purge and other
// durability-adjacent tests.
func newProductionTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func buildCurrentTemplate() dbTemplate {
	dir, err := os.MkdirTemp("", "shokai-store-template-")
	if err != nil {
		return dbTemplate{err: err}
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "template.db")
	st, err := Open(path)
	if err != nil {
		return dbTemplate{err: err}
	}
	// Fold the WAL back into the one file that gets copied.
	if _, err := st.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		st.Close()
		return dbTemplate{err: err}
	}
	if err := st.Close(); err != nil {
		return dbTemplate{err: err}
	}
	if fi, err := os.Stat(path + "-wal"); err == nil && fi.Size() > 0 {
		return dbTemplate{err: fmt.Errorf("template WAL still holds %d bytes after checkpoint", fi.Size())}
	}
	body, err := os.ReadFile(path)
	return dbTemplate{body: body, err: err}
}

// legacySchemaDB writes a copy of the schema as of the named
// migration (that migration included, nothing after it, no rows
// beyond schema_migrations) into the test's own directory and
// returns its path. The caller seeds its old rows and then hands
// the file to the production Open.
func legacySchemaDB(t *testing.T, through string) string {
	t.Helper()
	legacyTemplateMu.Lock()
	tmpl, ok := legacyTemplates[through]
	if !ok {
		tmpl = buildLegacyTemplate(through)
		legacyTemplates[through] = tmpl
	}
	legacyTemplateMu.Unlock()
	if tmpl.err != nil {
		t.Fatalf("legacy template %s: %v", through, tmpl.err)
	}
	path := filepath.Join(t.TempDir(), "legacy.db")
	if err := os.WriteFile(path, tmpl.body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func buildLegacyTemplate(through string) dbTemplate {
	dir, err := os.MkdirTemp("", "shokai-store-legacy-")
	if err != nil {
		return dbTemplate{err: err}
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "legacy.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		return dbTemplate{err: err}
	}
	defer db.Close()
	// One connection, so the fixture-only pragma cannot be left
	// behind on a pooled connection that never saw it.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA synchronous=OFF`); err != nil {
		return dbTemplate{err: err}
	}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return dbTemplate{err: err}
	}
	var names []string
	for _, e := range entries {
		if e.Name() <= through {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) == 0 || names[len(names)-1] != through {
		return dbTemplate{err: fmt.Errorf("no migration named %s", through)}
	}
	tx, err := db.Begin()
	if err != nil {
		return dbTemplate{err: err}
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`CREATE TABLE schema_migrations(version TEXT PRIMARY KEY,applied_at TEXT NOT NULL)`); err != nil {
		return dbTemplate{err: err}
	}
	for _, n := range names {
		b, err := migrationsFS.ReadFile("migrations/" + n)
		if err != nil {
			return dbTemplate{err: err}
		}
		if _, err := tx.Exec(string(b)); err != nil {
			return dbTemplate{err: fmt.Errorf("%s: %w", n, err)}
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations VALUES(?,datetime('now'))`, n); err != nil {
			return dbTemplate{err: err}
		}
	}
	if err := tx.Commit(); err != nil {
		return dbTemplate{err: err}
	}
	if err := db.Close(); err != nil {
		return dbTemplate{err: err}
	}
	body, err := os.ReadFile(path)
	return dbTemplate{body: body, err: err}
}
