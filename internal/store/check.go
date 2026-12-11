package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// `shokai check`: is this data directory sound, asked read-only.
//
// The database is opened mode=ro and never migrated, and every
// database read below runs in one read-only transaction, so the
// migration state, integrity, foreign keys, search-index counts
// and file inventory all describe one snapshot even while a server
// writes. The files on disk are inherently outside that snapshot:
// the directory is scanned before it and hashed after it closes
// (holding a snapshot through hashing would pin the WAL), so a
// file written or removed meanwhile can still show as an orphan or
// a miss — re-running settles it, as with an upload in flight.
// Check is safe to run from cron against a live server, against a backup
// snapshot, and against a database newer than the binary (which it
// reports instead of refusing the way Open does). What it verifies:
//
//   - SQLite integrity_check and foreign_key_check;
//   - migration state (pending is a warning — serve would apply
//     them; unknown/newer is a problem, and file checks are then
//     skipped because the schema is not this binary's to interpret);
//   - every referenced file exists, is a regular file, and has the
//     recorded size, and its recorded SHA-256 where one exists.
//     An attachment registered before 0023 recorded no hash and was
//     deliberately not backfilled, so size is all that can be
//     verified for it — the report counts those files separately
//     rather than implying more was checked;
//   - files on disk no row points at (orphans). An upload in flight
//     at this instant looks like one, since bytes are written before
//     the row; re-running settles it.
//   - the derived keyword index (0025), when that migration is
//     applied: each trigram table's row count against its ledger
//     source, a disagreement being a problem whose remedy is
//     `shokai rebuild-search` (search_index.go). Pending, it is
//     skipped: there is no index yet to be wrong;
//   - capacity: database, WAL, attachments, disk left, with the
//     shared disk-space thresholds (disk_warning.go): low is a
//     warning, critical is a problem, so a scheduled check fails
//     before the disk fills.
//
// Problems make the command exit nonzero; warnings do not.

// CheckOptions tunes Check.
type CheckOptions struct {
	// Quick skips integrity_check and SHA-256 hashing (existence,
	// size, orphans, foreign keys and migration state still run).
	Quick bool
}

// CheckReport is the whole result; the CLI prints it, tests read it.
type CheckReport struct {
	DBPath     string
	Migrations MigrationState
	Problems   []string
	Warnings   []string
	// FilesReferenced / FilesOK count distinct referenced files;
	// HashesVerified those whose SHA-256 was checked and matched,
	// SizeOnly those with no recorded hash. SkippedEmpty counts rows
	// whose bytes were deliberately purged (storage_name = '').
	FilesReferenced    int
	FilesOK            int
	HashesVerified     int
	SizeOnly           int
	SkippedEmpty       int
	ExternalReferences int
	Orphans            int
	// SearchIndex holds one count pair per trigram table, and is
	// nil when 0025 is not applied (the comparison was skipped).
	SearchIndex  []SearchIndexCount
	IntegrityOK  bool
	IntegrityRan bool
	Capacity     Capacity
}

// OK reports whether no problem was found.
func (r *CheckReport) OK() bool { return len(r.Problems) == 0 }

// Check examines the database at dbPath and the attachments beside
// it, read-only.
func Check(dbPath string, opts CheckOptions) (*CheckReport, error) {
	if resolved, err := resolvePath(dbPath); err == nil {
		dbPath = resolved
	}
	db, err := openReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return checkDB(db, dbPath, opts)
}

func checkDB(db *sql.DB, dbPath string, opts CheckOptions) (*CheckReport, error) {
	report := &CheckReport{DBPath: dbPath}
	dataDir := filepath.Dir(dbPath)
	onDisk, err := scanAttachments(dataDir)
	if err != nil {
		return nil, fmt.Errorf("attachments を読めません: %w", err)
	}
	report.Capacity = capacityOf(dbPath, onDisk)
	addDiskSpaceFinding(report)

	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	state, err := migrationStateOf(tx)
	if err != nil {
		return nil, err
	}
	report.Migrations = state
	if !state.Recorded {
		report.Problems = append(report.Problems,
			"schema_migrations がありません。Shokai のデータベースではないか、空のファイルです")
	}
	if len(state.Unknown) > 0 {
		report.Problems = append(report.Problems, unknownMigrationError(state).Error())
	}
	if err := migrationGapError(state); err != nil {
		report.Problems = append(report.Problems, err.Error())
	}
	if len(state.Pending) > 0 && state.Recorded {
		report.Warnings = append(report.Warnings, fmt.Sprintf(
			"未適用のマイグレーションが %d 件あります（%s）。serve の起動時に適用されます。check では適用していません",
			len(state.Pending), strings.Join(state.Pending, ", ")))
	}

	if !opts.Quick {
		report.IntegrityRan = true
		rows, err := tx.Query(`PRAGMA integrity_check`)
		if err != nil {
			report.Problems = append(report.Problems, "integrity_check を実行できません: "+err.Error())
		} else {
			report.IntegrityOK = true
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					report.Problems = append(report.Problems, "integrity_check: "+err.Error())
					report.IntegrityOK = false
					break
				}
				if line != "ok" {
					report.IntegrityOK = false
					report.Problems = append(report.Problems, "integrity_check: "+line)
				}
			}
			if err := rows.Err(); err != nil {
				report.Problems = append(report.Problems, "integrity_check: "+err.Error())
				report.IntegrityOK = false
			}
			rows.Close()
		}
	}
	if rows, err := tx.Query(`PRAGMA foreign_key_check`); err != nil {
		report.Problems = append(report.Problems, "foreign_key_check を実行できません: "+err.Error())
	} else {
		for rows.Next() {
			var table, parent string
			var rowid sql.NullInt64
			var fkid int64
			if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
				report.Problems = append(report.Problems, "foreign_key_check: "+err.Error())
				break
			}
			report.Problems = append(report.Problems, fmt.Sprintf(
				"外部キー違反: %s の rowid %d が指す %s の行がありません", table, rowid.Int64, parent))
		}
		if err := rows.Err(); err != nil {
			report.Problems = append(report.Problems, "foreign_key_check: "+err.Error())
		}
		rows.Close()
	}

	if !state.Recorded || len(state.Unknown) > 0 {
		// The schema is not this binary's to interpret; saying the
		// files are fine would be a guess.
		report.Warnings = append(report.Warnings,
			"スキーマが分からないため、ファイルの照合は行っていません")
		return report, nil
	}

	checkSearchIndex(tx, report)

	inv, err := collectFileRefs(tx)
	if err != nil {
		return nil, err
	}
	// Snapshot closed before hashing: disk was never in it.
	_ = tx.Rollback()
	report.Problems = append(report.Problems, inv.Problems...)
	report.SkippedEmpty = inv.SkippedEmpty
	report.ExternalReferences = inv.ExternalReferences
	report.FilesReferenced = len(inv.Refs)
	for _, ref := range inv.sorted() {
		if checkOneFile(report, dataDir, ref, opts.Quick) {
			report.FilesOK++
		}
	}
	orphans := orphansOf(inv, onDisk)
	report.Orphans = len(orphans)
	for _, f := range orphans {
		note := ""
		if f.Note != "" {
			note = "（" + f.Note + "）"
		}
		report.Problems = append(report.Problems, fmt.Sprintf(
			"孤立ファイル: %s%s。どの行からも参照されていません（アップロード中・中断、手作業のコピーなど）。再実行しても残るなら、内容を確認してから手で移すか消してください",
			f.Rel, note))
	}
	checkManifest(report, dataDir, opts.Quick)
	return report, nil
}
func checkManifest(report *CheckReport, dataDir string, quick bool) {
	body, err := os.ReadFile(filepath.Join(dataDir, backupManifestName))
	if err != nil {
		return
	}
	var m BackupManifest
	if json.Unmarshal(body, &m) != nil || m.FormatVersion != 1 {
		report.Problems = append(report.Problems, "manifest.json を読めません")
		return
	}
	for _, f := range m.Files {
		if f.Path == "" || strings.Contains(f.Path, "..") || filepath.IsAbs(f.Path) {
			report.Problems = append(report.Problems, "manifest の安全でないパス: "+f.Path)
			continue
		}
		path := filepath.Join(dataDir, filepath.FromSlash(f.Path))
		fi, err := os.Lstat(path)
		if err != nil || !fi.Mode().IsRegular() {
			report.Problems = append(report.Problems, "manifest のファイルがありません: "+f.Path)
			continue
		}
		if fi.Size() != f.Size {
			report.Problems = append(report.Problems, "manifest とサイズが違います: "+f.Path)
			continue
		}
		if !quick && f.SHA256 != "" {
			sum, _, err := hashFile(path)
			if err != nil || sum != f.SHA256 {
				report.Problems = append(report.Problems, "manifest と SHA-256 が違います: "+f.Path)
			}
		}
	}
	if len(m.Problems) > 0 {
		report.Problems = append(report.Problems, "manifest に記録された問題があります: "+strings.Join(m.Problems, "; "))
	}
}

// addDiskSpaceFinding files the shared disk-space judgement
// (disk_warning.go) as a warning or a problem. It runs whatever
// the schema state is: a full disk is worth saying even about a
// database this binary cannot interpret.
func addDiskSpaceFinding(report *CheckReport) {
	switch report.Capacity.DiskSpaceLevel() {
	case DiskSpaceCritical:
		report.Problems = append(report.Problems, report.Capacity.DiskSpaceMessage())
	case DiskSpaceWarning:
		report.Warnings = append(report.Warnings, report.Capacity.DiskSpaceMessage())
	}
}

// checkOneFile verifies one referenced file, appending problems.
// It returns whether the file passed everything that ran.
func checkOneFile(report *CheckReport, dataDir string, ref *fileRef, quick bool) bool {
	fi, err := statReferenced(dataDir, ref)
	if err != nil {
		if os.IsNotExist(err) {
			report.Problems = append(report.Problems, fmt.Sprintf(
				"ファイルがありません: %s（%s）", ref.Rel, ref.describe()))
		} else {
			report.Problems = append(report.Problems, fmt.Sprintf(
				"ファイルを読めません: %s（%s）: %v", ref.Rel, ref.describe(), err))
		}
		return false
	}
	ok := true
	if fi.Size() != ref.Size {
		report.Problems = append(report.Problems, fmt.Sprintf(
			"サイズが記録と違います: %s（%s）記録 %d バイト、実際 %d バイト",
			ref.Rel, ref.describe(), ref.Size, fi.Size()))
		ok = false
	}
	if ref.SHA256 == "" {
		report.SizeOnly++
		return ok
	}
	if quick {
		return ok
	}
	sum, _, err := hashFile(filepath.Join(dataDir, filepath.FromSlash(ref.Rel)))
	if err != nil {
		report.Problems = append(report.Problems, fmt.Sprintf(
			"ファイルを読めません: %s（%s）: %v", ref.Rel, ref.describe(), err))
		return false
	}
	if sum != ref.SHA256 {
		report.Problems = append(report.Problems, fmt.Sprintf(
			"SHA-256 が記録と違います: %s（%s）。登録後に中身が変わったか、壊れています",
			ref.Rel, ref.describe()))
		return false
	}
	report.HashesVerified++
	return ok
}

// SystemStatus is the admin screen's light summary: migration state,
// capacity, and file existence/size/orphan counts from the live
// database. No integrity_check and no hashing — a page load must not
// read every byte Shokai holds; the screen points at `shokai check`
// for the full pass.
type SystemStatus struct {
	Migrations      MigrationState
	Capacity        Capacity
	FilesReferenced int
	FilesMissing    int
	FilesWrongSize  int
	// FilesUnhashed are referenced files no row recorded a SHA-256
	// for (attachments registered before 0023): size is all check
	// can ever verify for them, and the screen says how many.
	FilesUnhashed      int
	Orphans            int
	SkippedEmpty       int
	ExternalReferences int
}

// SystemStatus reads the light summary.
func (s *Store) SystemStatus() (SystemStatus, error) {
	var st SystemStatus
	state, err := migrationStateOf(s.db)
	if err != nil {
		return st, err
	}
	st.Migrations = state
	onDisk, err := scanAttachments(s.dir)
	if err != nil {
		return st, err
	}
	st.Capacity = capacityOf(s.path, onDisk)
	inv, err := collectFileRefs(s.db)
	if err != nil {
		return st, err
	}
	st.FilesReferenced = len(inv.Refs)
	st.SkippedEmpty = inv.SkippedEmpty
	st.ExternalReferences = inv.ExternalReferences
	st.Orphans = len(orphansOf(inv, onDisk))
	for _, ref := range inv.Refs {
		if ref.SHA256 == "" {
			st.FilesUnhashed++
		}
		fi, err := statReferenced(s.dir, ref)
		if err != nil {
			st.FilesMissing++
		} else if fi.Size() != ref.Size {
			st.FilesWrongSize++
		}
	}
	return st, nil
}

// Ping asks the database one trivial question — the health
// endpoint's whole check. A real query, not driver Ping alone, so a
// handle whose file has gone away underneath it does not answer ok.
func (s *Store) Ping(ctx context.Context) error {
	var migrations int
	db := s.health
	if db == nil {
		db = s.db
	}
	return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&migrations)
}
