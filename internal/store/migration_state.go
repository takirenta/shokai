package store

import (
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Migration state, and the guard against running an old binary on a
// newer database.
//
// Migrations only ever move forward, and an old binary cannot know
// what a newer one changed — a column it would write NULL into, a
// CHECK it would violate, a table it rebuilt. So any applied
// migration this binary does not carry is a hard refusal in Open,
// before anything is written: not only a higher number (the plain
// "database is newer than the binary" case, e.g. rolling the binary
// back after an upgrade) but also an unknown name at a number this
// binary knows (a forked or renamed migration — the schema is just
// as unknown). `shokai check` reports the same state read-only
// instead of refusing, so an operator can see what they have.

// MigrationState compares the migrations recorded in a database
// with the ones embedded in this binary.
type MigrationState struct {
	// Recorded is false when the database has no schema_migrations
	// table at all (not a Shokai database, or an empty file).
	Recorded bool
	Known    []string // embedded in this binary, in order
	Applied  []string // recorded in the database, in order
	Pending  []string // known but not applied; serve would apply them
	// Unknown is applied but not in this binary. Non-empty means
	// this binary must not open the database for writing.
	Unknown []string
	// Newer is the subset of Unknown numbered above every known
	// migration — the database was migrated by a newer Shokai.
	Newer []string
}

// LatestApplied is the last applied migration, or "".
func (m MigrationState) LatestApplied() string {
	if len(m.Applied) == 0 {
		return ""
	}
	return m.Applied[len(m.Applied)-1]
}

// knownMigrations lists the embedded migrations in filename order.
func knownMigrations() ([]string, error) {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return nil, fmt.Errorf("read migrations: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// migrationNumber is the numeric prefix of a migration filename
// ("0016_exceptions.sql" -> 16), or -1 when there is none.
func migrationNumber(name string) int {
	end := 0
	for end < len(name) && name[end] >= '0' && name[end] <= '9' {
		end++
	}
	if end == 0 {
		return -1
	}
	n, err := strconv.Atoi(name[:end])
	if err != nil {
		return -1
	}
	return n
}

func tableExists(db *sql.DB, name string) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n)
	return n > 0, err
}

// migrationStateOf reads the state without writing anything: no
// schema_migrations table is created for a database that lacks one.
func migrationStateOf(db *sql.DB) (MigrationState, error) {
	known, err := knownMigrations()
	if err != nil {
		return MigrationState{}, err
	}
	state := MigrationState{Known: known}
	recorded, err := tableExists(db, "schema_migrations")
	if err != nil {
		return state, fmt.Errorf("look for schema_migrations: %w", err)
	}
	state.Recorded = recorded
	if recorded {
		rows, err := db.Query(`SELECT version FROM schema_migrations ORDER BY version`)
		if err != nil {
			return state, fmt.Errorf("read schema_migrations: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				return state, err
			}
			state.Applied = append(state.Applied, v)
		}
		if err := rows.Err(); err != nil {
			return state, err
		}
	}
	knownSet := map[string]bool{}
	maxKnown := -1
	for _, k := range known {
		knownSet[k] = true
		if n := migrationNumber(k); n > maxKnown {
			maxKnown = n
		}
	}
	appliedSet := map[string]bool{}
	for _, a := range state.Applied {
		appliedSet[a] = true
		if !knownSet[a] {
			state.Unknown = append(state.Unknown, a)
			if migrationNumber(a) > maxKnown {
				state.Newer = append(state.Newer, a)
			}
		}
	}
	for _, k := range known {
		if !appliedSet[k] {
			state.Pending = append(state.Pending, k)
		}
	}
	return state, nil
}

// MigrationState reports the open database's migration state (the
// admin system screen). After Open it is normally fully applied;
// it is read live anyway so the screen never asserts what it did
// not check.
func (s *Store) MigrationState() (MigrationState, error) {
	return migrationStateOf(s.db)
}

// unknownMigrationError is the refusal Open and backup share. It
// names the migrations and the way out, because the person reading
// it is usually mid-rollback.
func unknownMigrationError(state MigrationState) error {
	if len(state.Newer) == len(state.Unknown) && len(state.Newer) > 0 {
		return fmt.Errorf("このデータベースは、このバイナリより新しい Shokai で更新されています（未知のマイグレーション: %s）。古いバイナリでは開けません。データベースを更新したのと同じか、それより新しい Shokai を使ってください",
			strings.Join(state.Unknown, ", "))
	}
	return fmt.Errorf("このデータベースには、このバイナリが知らないマイグレーションが記録されています（%s）。スキーマが分からないため開けません。このデータベースを作った Shokai を使ってください",
		strings.Join(state.Unknown, ", "))
}

func migrationGapError(state MigrationState) error {
	applied := map[string]bool{}
	for _, a := range state.Applied {
		applied[a] = true
	}
	seenPending := ""
	for _, k := range state.Known {
		if !applied[k] && seenPending == "" {
			seenPending = k
		}
		if applied[k] && seenPending != "" {
			return fmt.Errorf("マイグレーションに欠落があります（%s が未適用のまま %s が適用済み）。開けません。バックアップと作成したバイナリを確認してください", seenPending, k)
		}
	}
	return nil
}
