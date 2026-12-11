// Package store is Shokai's data layer: a single SQLite file accessed
// through database/sql with the pure-Go modernc.org/sqlite driver
// (CGO-free, so `go build` produces one static binary).
package store

import (
	"database/sql"
	"embed"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// AttachmentFilePath returns the on-disk path of one attachment's
// bytes: <data dir>/attachments/<case_id>/<storageName>
// (architecture doc §2.3). storageName is a server-generated UUID,
// never the original filename, so this join cannot escape the
// attachments directory.
func (s *Store) AttachmentFilePath(caseID int64, storageName string) string {
	return filepath.Join(s.dir, "attachments", strconv.FormatInt(caseID, 10), storageName)
}

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store wraps the database handle.
type Store struct {
	db *sql.DB
	// health is a dedicated read-only connection for Ping: under a
	// deadline burst every pooled connection can be a writer queued
	// on the write lock, and a health check that queues behind them
	// reports the office's busiest healthy moment as down. WAL
	// readers do not wait for the writer.
	health *sql.DB
	// dir is the data directory (the directory containing the
	// database file). Attachment files live under it
	// (architecture doc §2.1: DB, attachments and logs in one place,
	// so copying the directory replicates the environment).
	dir string
	// path is the database file as given to Open (the admin system
	// screen and capacity reporting name it).
	path string
	// sourceIP is set only on a request-scoped clone (WithSourceIP):
	// the RemoteAddr of the request being served, stamped on audit
	// rows that request writes. The shared store's is "", so CLI and
	// system events record no address.
	sourceIP string
}

// WithSourceIP returns a clone sharing the database, whose audit
// rows carry ip. A clone per request, never a field on the shared
// store: concurrent requests must not stamp each other's address.
func (s *Store) WithSourceIP(ip string) *Store {
	c := *s
	c.sourceIP = ip
	return &c
}

// Open opens (creating if needed) the SQLite database at path and runs
// all pending migrations. A database carrying a migration this
// binary does not know — newer, or unknown at a known number — is
// refused before any migration runs (migration_state.go). An
// existing database with pending migrations is snapshotted first
// (preMigrationBackup); if that fails, Open fails.
func sqliteDSN(path, params string) string {
	escaped := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
	return "file:" + escaped + "?" + params
}

// syncDirPath fsyncs a directory so a new or renamed entry in it
// survives a crash, not just the file's bytes (callers Sync the file
// itself first). On Windows it is a no-op: os.Open gives a read-only
// handle and File.Sync (FlushFileBuffers) rejects one, so the call
// would fail every copy and backup there. That leaves directory-
// entry durability on Windows to NTFS metadata journaling rather
// than an explicit flush; the file-data Sync before it still runs
// on every platform.
func syncDirPath(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
func Open(path string) (*Store, error) {
	path, err := resolvePath(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// No WAL pragma yet: a newer/unknown/gapped schema is refused
	// before journal conversion writes anything.
	// _txlock=immediate: every transaction here writes, so it takes
	// the write lock at BEGIN and queues on busy_timeout instead of
	// reading a snapshot first and failing with SQLITE_BUSY_SNAPSHOT
	// when another writer committed meanwhile — the failure
	// busy_timeout cannot retry. Thirty seconds covers the longest
	// write the office makes (a restructuring, a bulk import) with
	// room to spare; a writer that cannot get in by then is told so
	// rather than hanging. cache_size is 4 MB a connection, not
	// SQLite's 2 MB default: a five-year ledger is hundreds of
	// megabytes, and the load test found the server re-reading its
	// own pages from the operating system on every dashboard.
	db, err := sql.Open("sqlite", sqliteDSN(path, "_txlock=immediate&_pragma=foreign_keys(1)&_pragma=busy_timeout(30000)&_pragma=cache_size(-4096)&_pragma=temp_store(2)"))
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	// One connection while the schema is checked and migrated:
	// applyMigration switches foreign_keys off on its connection
	// before BEGIN, and that must be the connection the transaction
	// runs on. The pool widens below, once nothing is per-connection
	// any more.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	// Refuse an unknown schema before migrate runs — including
	// creating schema_migrations.
	state, err := migrationStateOf(db)
	if err != nil {
		db.Close()
		return nil, err
	}
	if len(state.Unknown) > 0 {
		db.Close()
		return nil, unknownMigrationError(state)
	}
	if err := migrationGapError(state); err != nil {
		db.Close()
		return nil, err
	}
	if state.Recorded && len(state.Pending) > 0 {
		if _, err := preMigrationBackup(db, path, state); err != nil {
			db.Close()
			return nil, err
		}
	}
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		db.Close()
		return nil, err
	}
	_ = os.Chmod(path, 0o600)
	_ = os.Chmod(path+"-wal", 0o600)
	_ = os.Chmod(path+"-shm", 0o600)
	_ = os.MkdirAll(filepath.Join(filepath.Dir(path), "attachments"), 0o700)
	_ = os.Chmod(filepath.Join(filepath.Dir(path), "attachments"), 0o700)
	s := &Store{db: db, dir: filepath.Dir(path), path: path}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	// WAL lets readers run beside the one writer, but only on their
	// own connections: on a single connection a dashboard's queries
	// and a submission took turns one statement at a time, and sixty
	// users at a human pace on a deadline afternoon waited seconds
	// for pages that take a tenth of one alone (load test). Writers
	// still serialize inside SQLite, on the write lock, as they must.
	// The pool is wider than the cores on purpose: a writer queued
	// on the write lock holds its connection while it waits, so a
	// pool of eight under sixty simultaneous submissions is eight
	// waiting writers and no connection left for a reader (load
	// test). Twenty-four leaves readers connections beside a queue
	// of writers; only eight stay idle, so the page caches
	// of a burst are returned with it.
	db.SetMaxOpenConns(24)
	db.SetMaxIdleConns(8)
	health, err := sql.Open("sqlite", sqliteDSN(path, "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(500)"))
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("open health connection: %w", err)
	}
	health.SetMaxOpenConns(1)
	s.health = health
	return s, nil
}

// preMigrationBackup snapshots the database file alone, beside it,
// before pending migrations touch an existing database — never on a
// fresh one (no schema_migrations yet), never when nothing is
// pending, so ordinary startups make no copy. VACUUM INTO is one
// consistent SQLite snapshot including the WAL; attachments are
// deliberately not copied (migrations do not rewrite them, and a
// full snapshot is `shokai backup`), so this file alone is not a
// backup of the data directory. Failure is fatal: migrating
// without the way back is worse than not starting. Copies are
// never pruned here — deleting the operator's rollback point on a
// schedule nobody chose is not this code's call.
func preMigrationBackup(db *sql.DB, path string, state MigrationState) (string, error) {
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	dest := path + ".pre-migration-" + stamp + ".bak"
	if _, err := os.Stat(dest); err == nil {
		return "", fmt.Errorf("移行前バックアップ先が既にあります（%s）。マイグレーションは適用していません", dest)
	}
	if _, err := db.Exec(`VACUUM INTO ?`, dest); err != nil {
		_ = os.Remove(dest)
		return "", fmt.Errorf("移行前バックアップ（%s）を作れないため、マイグレーションを適用せずに停止しました。ディスク空きと書き込み権限を確認してください: %w", dest, err)
	}
	if err := os.Chmod(dest, 0o600); err != nil {
		return "", fmt.Errorf("移行前バックアップ（%s）の権限を設定できないため、マイグレーションを適用せずに停止しました: %w", dest, err)
	}
	_ = syncDirPath(filepath.Dir(path))
	log.Printf("pre-migration database snapshot: %s (pending %s; attachments not copied)", dest, strings.Join(state.Pending, ", "))
	return dest, nil
}

// DB exposes the raw handle (used by the seed command).
func (s *Store) DB() *sql.DB { return s.db }

// DBPath returns the database file path as given to Open.
func (s *Store) DBPath() string { return s.path }

// DataDir returns the data directory (the database file's directory).
func (s *Store) DataDir() string { return s.dir }

// Close closes the database.
func (s *Store) Close() error {
	if s.health != nil {
		_ = s.health.Close()
	}
	return s.db.Close()
}

// migrate applies embedded migrations in filename order, recording
// applied versions in schema_migrations.
func (s *Store) migrate() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version TEXT PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	names, err := knownMigrations()
	if err != nil {
		return err
	}

	for _, name := range names {
		var count int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, name).Scan(&count); err != nil {
			return fmt.Errorf("check migration %s: %w", name, err)
		}
		if count > 0 {
			continue
		}
		body, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		if err := s.applyMigration(name, string(body)); err != nil {
			return err
		}
	}
	return nil
}

// applyMigration runs one migration the way SQLite documents for
// schema changes that rebuild a table other tables reference
// (0016 widens case_recipients.status): foreign keys off — the
// pragma is a no-op inside a transaction, so it is set before
// BEGIN — then foreign_key_check inside the transaction, and the
// migration is rolled back whole if anything would be left
// dangling. Open holds the pool to a single connection until
// migration is done, so the pragma is set on the connection the
// transaction runs on and cannot leak to another user of the
// database, and it is restored on every path.
func (s *Store) applyMigration(name, body string) (err error) {
	if _, err := s.db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		return fmt.Errorf("migration %s: foreign_keys off: %w", name, err)
	}
	defer func() {
		if _, e := s.db.Exec(`PRAGMA foreign_keys = ON`); err == nil && e != nil {
			err = fmt.Errorf("migration %s: foreign_keys on: %w", name, e)
		}
	}()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(body); err != nil {
		return fmt.Errorf("apply migration %s: %w", name, err)
	}
	rows, err := tx.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("migration %s: foreign_key_check: %w", name, err)
	}
	broken := rows.Next()
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		return rerr
	}
	if broken {
		return fmt.Errorf("apply migration %s: foreign_key_check found a dangling reference", name)
	}
	if _, err := tx.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
		name, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return fmt.Errorf("record migration %s: %w", name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %s: %w", name, err)
	}
	return nil
}

// Now returns the current UTC time in the storage format.
func Now() string { return time.Now().UTC().Format(time.RFC3339) }

// ParseTime parses a stored timestamp; zero time on failure.
func ParseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339, s)
	return t
}
