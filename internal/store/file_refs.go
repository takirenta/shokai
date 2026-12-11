package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// The file inventory backup and check share: every byte the database
// points at, and every byte on disk under attachments/.
//
// Three tables point at files, all under attachments/<case_id>/:
// case attachments (0009; size, and since 0023 the SHA-256 recorded
// at registration — rows older than that carry no hash, were
// deliberately not backfilled, and can be verified by size only),
// submission files (0014) and final submission files (0022), both
// with size and SHA-256. Rows are read whole:
// logically deleted and hidden rows keep their files on purpose, so
// they are referenced, backed up and checked like any other. The
// one exception is storage_name = '' — bytes deliberately purged,
// the row kept as the record — which is skipped and counted, never
// reported missing. A carried submission file (0016) reuses the
// original storage name, so several rows can point at one file; the
// inventory is keyed by path and rows that disagree about that
// file's size or hash are a problem in themselves.

// fileRef is one referenced file.
type fileRef struct {
	Rel         string // slash-separated, e.g. attachments/12/<uuid>
	CaseID      int64
	StorageName string
	Size        int64
	SHA256      string // recorded at registration; "" = no row recorded one (a pre-0023 attachment)
	Rows        []string
}

func (r *fileRef) describe() string { return strings.Join(r.Rows, ", ") }

// safeStorageName reports whether a stored name is a plain file name.
// Names are server-generated UUIDs, so anything with a separator or
// a dot segment is a damaged or tampered row, and following it could
// read or copy outside the data directory.
func safeStorageName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.ContainsAny(name, "/\\\x00")
}

type fileInventory struct {
	Refs               map[string]*fileRef
	SkippedEmpty       int      // uploaded rows with storage_name = '' (purged bytes)
	ExternalReferences int      // metadata rows whose bytes were never in Shokai
	Problems           []string // unsafe names, rows disagreeing about a file
}

func (inv *fileInventory) add(caseID int64, storageName string, size int64, sha, row string) {
	if storageName == "" {
		inv.SkippedEmpty++
		return
	}
	if !safeStorageName(storageName) {
		inv.Problems = append(inv.Problems,
			fmt.Sprintf("安全でない storage_name %q（%s）。ファイルには触れていません", storageName, row))
		return
	}
	rel := "attachments/" + strconv.FormatInt(caseID, 10) + "/" + storageName
	ref, ok := inv.Refs[rel]
	if !ok {
		ref = &fileRef{Rel: rel, CaseID: caseID, StorageName: storageName, Size: size, SHA256: sha}
		inv.Refs[rel] = ref
	} else {
		if ref.Size != size {
			inv.Problems = append(inv.Problems,
				fmt.Sprintf("%s: 行ごとに記録サイズが違います（%d と %d）", rel, ref.Size, size))
		}
		if sha != "" && ref.SHA256 != "" && ref.SHA256 != sha {
			inv.Problems = append(inv.Problems,
				fmt.Sprintf("%s: 行ごとに記録された SHA-256 が違います", rel))
		}
		if ref.SHA256 == "" {
			ref.SHA256 = sha
		}
	}
	ref.Rows = append(ref.Rows, row)
}

// columnExists reports whether a table has a column, for the
// schemas check and backup meet without migrating them.
func columnExists(db querier, table, column string) (bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// collectFileRefs reads the inventory from a database handle. Tables
// a not-yet-migrated database does not have are simply absent, so
// check and backup work on an old database without migrating it.
func collectFileRefs(db querier) (*fileInventory, error) {
	inv := &fileInventory{Refs: map[string]*fileRef{}}
	if ok, err := tableExists(db, "attachments"); err != nil {
		return nil, err
	} else if ok {
		// A database check or backup meets may predate 0023: no
		// sha256 column at all, which reads as no hash recorded —
		// exactly what those rows are.
		shaExpr := `''`
		if has, err := columnExists(db, "attachments", "sha256"); err != nil {
			return nil, err
		} else if has {
			shaExpr = "sha256"
		}
		routeExpr := `''`
		if has, err := columnExists(db, "attachments", "route"); err != nil {
			return nil, err
		} else if has {
			routeExpr = "route"
		}
		rows, err := db.Query(`SELECT id, case_id, size, storage_name, ` + shaExpr + `, ` + routeExpr + ` FROM attachments ORDER BY id`)
		if err != nil {
			return nil, fmt.Errorf("read attachments: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, caseID, size int64
			var name, sha, route string
			if err := rows.Scan(&id, &caseID, &size, &name, &sha, &route); err != nil {
				return nil, err
			}
			if route != "" && name == "" {
				inv.ExternalReferences++
				continue
			}
			inv.add(caseID, name, size, strings.ToLower(strings.TrimSpace(sha)), fmt.Sprintf("添付 #%d", id))
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		rows.Close()
	}
	if ok, err := tableExists(db, "submission_files"); err != nil {
		return nil, err
	} else if ok {
		rows, err := db.Query(`
			SELECT f.id, r.case_id, f.size, f.storage_name, f.sha256
			FROM submission_files f
			JOIN submissions s ON s.id = f.submission_id
			JOIN case_recipients r ON r.id = s.case_recipient_id
			ORDER BY f.id`)
		if err != nil {
			return nil, fmt.Errorf("read submission_files: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, caseID, size int64
			var name, sha string
			if err := rows.Scan(&id, &caseID, &size, &name, &sha); err != nil {
				return nil, err
			}
			inv.add(caseID, name, size, strings.ToLower(sha), fmt.Sprintf("提出ファイル #%d", id))
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if ok, err := tableExists(db, "final_submission_files"); err != nil {
		return nil, err
	} else if ok {
		rows, err := db.Query(`
			SELECT f.id, v.case_id, f.size, f.storage_name, f.sha256
			FROM final_submission_files f
			JOIN final_submissions v ON v.id = f.final_submission_id
			ORDER BY f.id`)
		if err != nil {
			return nil, fmt.Errorf("read final_submission_files: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, caseID, size int64
			var name, sha string
			if err := rows.Scan(&id, &caseID, &size, &name, &sha); err != nil {
				return nil, err
			}
			inv.add(caseID, name, size, strings.ToLower(sha), fmt.Sprintf("最終提出ファイル #%d", id))
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	for _, table := range []string{"submission_links", "final_submission_links"} {
		if ok, err := tableExists(db, table); err != nil {
			return nil, err
		} else if ok {
			var n int
			if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
				return nil, err
			}
			inv.ExternalReferences += n
		}
	}
	return inv, nil
}

func (inv *fileInventory) sorted() []*fileRef {
	refs := make([]*fileRef, 0, len(inv.Refs))
	for _, r := range inv.Refs {
		refs = append(refs, r)
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Rel < refs[j].Rel })
	return refs
}

// diskFile is one thing found under attachments/.
type diskFile struct {
	Rel     string
	Size    int64
	Regular bool
	Note    string // why it is not a regular file
}

// scanAttachments walks <dataDir>/attachments without following
// symlinks: a symlinked directory is reported and not entered, so a
// stray link can neither inflate the inventory nor pull outside
// files into a backup.
func scanAttachments(dataDir string) ([]diskFile, error) {
	root := filepath.Join(dataDir, "attachments")
	info, err := os.Lstat(root)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return []diskFile{{Rel: "attachments", Note: "ディレクトリではありません（シンボリックリンク等）"}}, nil
	}
	var out []diskFile
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			rel, _ := filepath.Rel(dataDir, path)
			out = append(out, diskFile{Rel: filepath.ToSlash(rel), Note: "読めません: " + err.Error()})
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if path == root {
			return nil
		}
		rel, _ := filepath.Rel(dataDir, path)
		rel = filepath.ToSlash(rel)
		switch {
		case d.Type()&os.ModeSymlink != 0:
			out = append(out, diskFile{Rel: rel, Note: "シンボリックリンク"})
			return nil // WalkDir does not follow it
		case d.IsDir():
			return nil
		case !d.Type().IsRegular():
			out = append(out, diskFile{Rel: rel, Note: "通常ファイルではありません"})
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			out = append(out, diskFile{Rel: rel, Note: "読めません: " + err.Error()})
			return nil
		}
		out = append(out, diskFile{Rel: rel, Size: fi.Size(), Regular: true})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out, err
}

// orphansOf is what is on disk that no row points at: crashed
// uploads (the file is written before the row), manual copies, a
// purge that removed the row's name but not the bytes.
func orphansOf(inv *fileInventory, onDisk []diskFile) []diskFile {
	var out []diskFile
	for _, f := range onDisk {
		if _, ok := inv.Refs[f.Rel]; !ok {
			out = append(out, f)
		}
	}
	return out
}

// statReferenced Lstats one referenced file, refusing symlinks in
// the file itself or its two directory components.
func statReferenced(dataDir string, ref *fileRef) (os.FileInfo, error) {
	parts := []string{
		filepath.Join(dataDir, "attachments"),
		filepath.Join(dataDir, "attachments", strconv.FormatInt(ref.CaseID, 10)),
	}
	for _, dir := range parts {
		fi, err := os.Lstat(dir)
		if err != nil {
			return nil, err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return nil, fmt.Errorf("%s はディレクトリではありません（シンボリックリンク等）", dir)
		}
	}
	path := filepath.Join(dataDir, filepath.FromSlash(ref.Rel))
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("通常ファイルではありません（シンボリックリンク等）")
	}
	return fi, nil
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// openReadOnly opens an existing database with mode=ro: check and
// backup never create a file, never migrate, and never write to the
// database they are examining. A live WAL is read through its -shm
// as usual, so both work while the server runs; a WAL left without
// its -shm (copied by hand, say) cannot be read read-only and the
// error says so rather than silently reading a stale database.
// (No query_only pragma: mode=ro already forbids writes, and
// query_only would also forbid the VACUUM INTO backup needs.)
func openReadOnly(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("データベースがありません: %s", path)
	}
	if resolved, err := resolvePath(path); err == nil {
		path = resolved
	}
	// One connection walking the whole file (VACUUM INTO,
	// integrity_check): a 64 MB page cache, not the 2 MB default.
	dsn := sqliteDSN(path, "mode=ro&_pragma=busy_timeout(30000)&_pragma=cache_size(-65536)&_pragma=temp_store(2)")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("データベースを読み取り専用で開けません（%s）: %w", path, err)
	}
	return db, nil
}

// Capacity is what Shokai occupies and what the disk has left.
type Capacity struct {
	DBBytes         int64
	WALBytes        int64
	AttachmentBytes int64
	AttachmentFiles int
	DiskTotal       int64
	DiskAvailable   int64
	DiskKnown       bool
}

func capacityOf(dbPath string, onDisk []diskFile) Capacity {
	var c Capacity
	if fi, err := os.Stat(dbPath); err == nil {
		c.DBBytes = fi.Size()
	}
	if fi, err := os.Stat(dbPath + "-wal"); err == nil {
		c.WALBytes = fi.Size()
	}
	for _, f := range onDisk {
		if f.Regular {
			c.AttachmentBytes += f.Size
			c.AttachmentFiles++
		}
	}
	c.DiskTotal, c.DiskAvailable, c.DiskKnown = diskSpaceOf(filepath.Dir(dbPath))
	return c
}

// HumanBytes is a human size up to TB, for capacity lines in the CLI
// and the admin system screen.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 3; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGT"[exp])
}
