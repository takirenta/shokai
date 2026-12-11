package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"shokai/internal/version"
)

// `shokai backup`: one restorable snapshot per run, no scheduler
// built in — cron or Task Scheduler decides when, this decides how.
//
// Layout. The destination is a backup root; each run adds one
// timestamped snapshot and never touches an older one:
//
//	<root>/2026-12-11-073000/
//	    manifest.json          what this snapshot is, hash of every file
//	    shokai.db              consistent SQLite snapshot (no -wal/-shm)
//	    attachments/<case_id>/<storage_name>   ...
//
// A snapshot is a data directory as it stands: restoring is stopping
// the server and pointing -db at <snapshot>/shokai.db (or copying
// the directory into place), then `shokai check`. The database file
// is always named shokai.db in the snapshot, whatever the live file
// is called; the manifest records the original name.
//
// Consistency. The database comes first, by VACUUM INTO from a
// read-only connection: SQLite's online snapshot, WAL included,
// safe while the server runs, and the live database is never
// migrated or written. The file list is then read from the snapshot
// database, not the live one, so the snapshot is self-consistent by
// construction: a file uploaded during the backup is not in the
// snapshot database and is not copied (it lands in the next run);
// uploads write bytes before the row, so a row in the snapshot had
// its bytes on disk before the snapshot began. What can still go
// wrong is a file removed or changed under a live row — a purge or a
// hand deletion racing the backup, or damage that predates it. Those
// are detected (missing, size, SHA-256 where recorded, changed while
// copying), written into the manifest, printed, and the command
// exits nonzero — but the snapshot is kept. A backup that refuses to
// exist because one file is damaged leaves the office with no backup
// at all; a marked snapshot plus a failing cron job is the honest
// version. Orphans (bytes no row points at) are counted in the
// manifest and not copied: a restore should not resurrect them.
// Hidden and logically deleted rows keep their files, so they are
// backed up; rows whose bytes were purged (storage_name = '') are
// skipped and counted.
//
// Incremental, where it is safe: a file whose SHA-256 matches the
// previous snapshot's manifest is hard-linked from that snapshot
// instead of copied, after the previous copy's hash is re-verified
// (a damaged old snapshot must not poison a new one). That saves the
// space, which is what makes keeping many snapshots cheap; it does
// not save reading the files, deliberately — trusting size and mtime
// would miss exactly the silent damage a backup should catch. Where
// hard links do not work (another filesystem, a filesystem without
// them), the file is copied. Snapshots are immutable: editing a file
// inside one in place would edit every snapshot linked to it, so
// restore by copying out, never by working in the backup root.
//
// Safety rails: the root may not be inside the data directory (a
// backup inside what it backs up), symlinks are resolved before that
// is judged and never followed for file contents, an existing
// snapshot name is an error rather than an overwrite, the snapshot
// is built in a .incomplete-* directory and renamed into place only
// when the manifest is written, and directories/files are created
// 0700/0600 where the OS has modes — a backup holds everything the
// server holds, password hashes included.

// BackupManifest is manifest.json.
type BackupManifest struct {
	FormatVersion int    `json:"format_version"`
	CreatedAt     string `json:"created_at"` // RFC 3339, local offset kept
	AppVersion    string `json:"app_version"`
	SourceDBName  string `json:"source_db_name"`
	// Migrations applied in the snapshot database: which binary can
	// open it is answerable without opening it.
	Migrations []string       `json:"migrations"`
	Files      []ManifestFile `json:"files"`
	// Problems found while taking the snapshot (missing/damaged
	// referenced files). Empty for a clean snapshot.
	Problems        []string `json:"problems,omitempty"`
	OrphansExcluded int      `json:"orphans_excluded"`
	SkippedEmpty    int      `json:"skipped_empty_storage_name"`
	// ExternalReferences are in the database snapshot as metadata;
	// their bytes were never in Shokai and are not in this backup.
	ExternalReferences int `json:"external_references_bytes_not_included"`
	FilesCopied        int `json:"files_copied"`
	FilesHardlinked    int `json:"files_hardlinked"`
}

// ManifestFile is one file in the snapshot, database included.
//
// SHA256 and RecordedSHA256 are different claims and stay separate
// fields (0023): SHA256 is computed over the bytes actually taken
// into this snapshot, RecordedSHA256 is what the database row
// recorded at registration — "" for the database itself and for a
// pre-0023 attachment that never recorded one. A reader can
// therefore tell "verified against registration" from "this is
// what was on disk at backup time", and a mismatch between the
// two is also a problem in the manifest. The field is additive,
// so the format version stays 1 and an older binary reading a
// previous snapshot's manifest for hard-linking ignores it.
type ManifestFile struct {
	Path           string `json:"path"` // slash-separated, relative to the snapshot
	Size           int64  `json:"size"`
	SHA256         string `json:"sha256"`
	RecordedSHA256 string `json:"recorded_sha256"`
	Kind           string `json:"kind"` // "database" or "attachment"
}

// BackupOptions tunes Backup.
type BackupOptions struct {
	// Now names the snapshot; zero means the current time. For tests.
	Now time.Time
}

// BackupResult is a finished snapshot.
type BackupResult struct {
	Dir      string
	Manifest BackupManifest
}

// ErrBackupProblems is returned, with the result, when the snapshot
// was taken but referenced files were missing or damaged. The
// snapshot exists and is marked; the exit code must still fail so a
// scheduled job is noticed.
var ErrBackupProblems = errors.New("バックアップは取りましたが、問題のあるファイルがあります（manifest.json の problems を参照）")

const backupManifestName = "manifest.json"

// Backup takes one snapshot of the database at dbPath (and the
// attachments beside it) into the backup root destRoot.
func Backup(dbPath, destRoot string, opts BackupOptions) (*BackupResult, error) {
	realDB, err := filepath.EvalSymlinks(dbPath)
	if err != nil {
		return nil, fmt.Errorf("データベースがありません: %s", dbPath)
	}
	if realDB, err = filepath.Abs(realDB); err != nil {
		return nil, err
	}
	dataDir := filepath.Dir(realDB)
	root, err := resolvePath(destRoot)
	if err != nil {
		return nil, err
	}
	if withinDir(dataDir, root) {
		return nil, fmt.Errorf("バックアップ先 %s がデータディレクトリ %s の中です。別の場所（できれば別のディスク）を指定してください", root, dataDir)
	}
	if fi, err := os.Stat(root); err == nil && !fi.IsDir() {
		return nil, fmt.Errorf("バックアップ先 %s はディレクトリではありません", root)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("バックアップ先を作れません: %w", err)
	}

	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	name := now.Format("2006-01-02-150405")
	final := filepath.Join(root, name)
	if _, err := os.Lstat(final); err == nil {
		return nil, fmt.Errorf("%s は既にあります。上書きはしません（1秒待って再実行してください）", final)
	}
	previous := previousSnapshot(root)

	// Refuse an unknown schema before building anything: the file
	// list of a newer database is not this binary's to interpret.
	src, err := openReadOnly(realDB)
	if err != nil {
		return nil, err
	}
	state, err := migrationStateOf(src)
	if err != nil {
		src.Close()
		return nil, err
	}
	if !state.Recorded {
		src.Close()
		return nil, fmt.Errorf("schema_migrations がありません。Shokai のデータベースではないか、空のファイルです: %s", realDB)
	}
	if len(state.Unknown) > 0 {
		src.Close()
		return nil, unknownMigrationError(state)
	}

	tmp, err := os.MkdirTemp(root, ".incomplete-"+name+"-")
	if err != nil {
		src.Close()
		return nil, err
	}
	done := false
	defer func() {
		if !done {
			os.RemoveAll(tmp)
		}
	}()
	os.Chmod(tmp, 0o700)

	snapDB := filepath.Join(tmp, "shokai.db")
	if _, err := src.Exec(`VACUUM INTO ?`, snapDB); err != nil {
		src.Close()
		return nil, fmt.Errorf("データベースのスナップショットを取れません: %w", err)
	}
	src.Close()
	os.Chmod(snapDB, 0o600)

	// The inventory comes from the snapshot, so snapshot and files
	// agree about which rows exist (see the file comment).
	snap, err := openReadOnly(snapDB)
	if err != nil {
		return nil, err
	}
	snapState, err := migrationStateOf(snap)
	var inv *fileInventory
	if err == nil {
		inv, err = collectFileRefs(snap)
	}
	if err == nil {
		rep := &CheckReport{Migrations: snapState}
		if rows, e := snap.Query(`PRAGMA foreign_key_check`); e != nil {
			inv.Problems = append(inv.Problems, "foreign_key_check: "+e.Error())
		} else {
			for rows.Next() {
				inv.Problems = append(inv.Problems, "外部キー違反があります")
				break
			}
			if e := rows.Err(); e != nil {
				inv.Problems = append(inv.Problems, "foreign_key_check: "+e.Error())
			}
			rows.Close()
		}
		checkSearchIndex(snap, rep)
		inv.Problems = append(inv.Problems, rep.Problems...)
		if e := migrationGapError(snapState); e != nil {
			inv.Problems = append(inv.Problems, e.Error())
		}
	}
	snap.Close()
	if err != nil {
		return nil, err
	}
	if err := fillSnapshot(tmp, dataDir, previous, inv, &snapState, realDB, now); err != nil {
		return nil, err
	}
	return finishBackup(tmp, final, &done)
}

// fillSnapshot copies/links the referenced files and writes the
// manifest. File problems are recorded, not fatal; only failing to
// build the snapshot at all (disk full, permissions) returns error.
func fillSnapshot(tmp, dataDir string, previous *previousBackup, inv *fileInventory, state *MigrationState, realDB string, now time.Time) error {
	manifest := BackupManifest{
		FormatVersion: 1,
		CreatedAt:     now.Format(time.RFC3339),
		AppVersion:    version.String(),
		SourceDBName:  filepath.Base(realDB),
		Migrations:    state.Applied,
		Problems:      append([]string{}, inv.Problems...),
		SkippedEmpty:  inv.SkippedEmpty, ExternalReferences: inv.ExternalReferences,
	}
	dbSum, dbSize, err := hashFile(filepath.Join(tmp, "shokai.db"))
	if err != nil {
		return err
	}
	manifest.Files = append(manifest.Files, ManifestFile{
		Path: "shokai.db", Size: dbSize, SHA256: dbSum, Kind: "database",
	})
	for _, ref := range inv.sorted() {
		entry, problem, err := placeFile(tmp, dataDir, previous, ref, &manifest)
		if err != nil {
			return err
		}
		if problem != "" {
			manifest.Problems = append(manifest.Problems, problem)
		}
		if entry != nil {
			manifest.Files = append(manifest.Files, *entry)
		}
	}
	if onDisk, err := scanAttachments(dataDir); err == nil {
		manifest.OrphansExcluded = len(orphansOf(inv, onDisk))
	}
	body, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(tmp, backupManifestName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(append(body, '\n')); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return syncDirPath(tmp)
}

// placeFile puts one referenced file into the snapshot. A missing or
// damaged file is a problem string (the file is still copied when it
// exists — damaged bytes are better than none, and the manifest hash
// is of what was actually taken); error is only for failures to
// write the snapshot.
func placeFile(tmp, dataDir string, previous *previousBackup, ref *fileRef, manifest *BackupManifest) (*ManifestFile, string, error) {
	fi, err := statReferenced(dataDir, ref)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Sprintf("ファイルがありません: %s（%s）。このスナップショットには含まれていません", ref.Rel, ref.describe()), nil
		}
		return nil, fmt.Sprintf("ファイルを読めません: %s（%s）: %v。このスナップショットには含まれていません", ref.Rel, ref.describe(), err), nil
	}
	srcPath := filepath.Join(dataDir, filepath.FromSlash(ref.Rel))
	sum, size, err := hashFile(srcPath)
	if err != nil {
		return nil, fmt.Sprintf("ファイルを読めません: %s（%s）: %v。このスナップショットには含まれていません", ref.Rel, ref.describe(), err), nil
	}
	var problems []string
	if size != ref.Size {
		problems = append(problems, fmt.Sprintf("サイズが記録と違います: %s（%s）記録 %d バイト、実際 %d バイト", ref.Rel, ref.describe(), ref.Size, size))
	}
	if ref.SHA256 != "" && sum != ref.SHA256 {
		problems = append(problems, fmt.Sprintf("SHA-256 が記録と違います: %s（%s）", ref.Rel, ref.describe()))
	}
	dest := filepath.Join(tmp, filepath.FromSlash(ref.Rel))
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return nil, "", err
	}
	if previous != nil && previous.linkIfSame(ref.Rel, sum, size, dest) {
		manifest.FilesHardlinked++
	} else {
		copiedSum, copiedSize, err := copyFileHashed(srcPath, dest)
		if err != nil {
			return nil, "", fmt.Errorf("%s をコピーできません: %w", ref.Rel, err)
		}
		manifest.FilesCopied++
		if copiedSum != sum {
			problems = append(problems, fmt.Sprintf("バックアップ中にファイルが変わりました: %s（%s）。manifest のハッシュは実際にコピーした中身のものです", ref.Rel, ref.describe()))
			sum, size = copiedSum, copiedSize
		}
		os.Chtimes(dest, fi.ModTime(), fi.ModTime())
	}
	return &ManifestFile{Path: ref.Rel, Size: size, SHA256: sum, RecordedSHA256: ref.SHA256, Kind: "attachment"},
		strings.Join(problems, "; "), nil
}

func copyFileHashed(src, dest string) (string, int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", 0, err
	}
	if err := syncDirPath(filepath.Dir(dest)); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// finishBackup renames the built snapshot into place — the moment it
// becomes a backup — and reads the manifest back for the result.
func finishBackup(tmp, final string, done *bool) (*BackupResult, error) {
	if _, err := os.Lstat(final); err == nil {
		return nil, fmt.Errorf("%s は既にあります。上書きはしません", final)
	}
	if err := os.Rename(tmp, final); err != nil {
		return nil, err
	}
	*done = true
	_ = syncDirPath(filepath.Dir(final))
	body, err := os.ReadFile(filepath.Join(final, backupManifestName))
	if err != nil {
		return nil, err
	}
	var manifest BackupManifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return nil, err
	}
	result := &BackupResult{Dir: final, Manifest: manifest}
	if len(manifest.Problems) > 0 {
		return result, ErrBackupProblems
	}
	return result, nil
}

type previousBackup struct {
	dir   string
	files map[string]ManifestFile
}

// previousSnapshot finds the newest readable snapshot in the root,
// for hard-linking. Directories without a parseable manifest —
// .incomplete-* leftovers, unrelated folders — are not snapshots.
func previousSnapshot(root string) *previousBackup {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for _, name := range names {
		body, err := os.ReadFile(filepath.Join(root, name, backupManifestName))
		if err != nil {
			continue
		}
		var m BackupManifest
		if json.Unmarshal(body, &m) != nil || m.FormatVersion != 1 {
			continue
		}
		prev := &previousBackup{dir: filepath.Join(root, name), files: map[string]ManifestFile{}}
		for _, f := range m.Files {
			prev.files[f.Path] = f
		}
		return prev
	}
	return nil
}

// linkIfSame hard-links the previous snapshot's copy when the
// manifest says it is the same bytes and re-hashing it confirms it
// still is. Any doubt or failure means the caller copies.
func (p *previousBackup) linkIfSame(rel, sum string, size int64, dest string) bool {
	old, ok := p.files[rel]
	if !ok || old.SHA256 != sum || old.Size != size {
		return false
	}
	oldPath := filepath.Join(p.dir, filepath.FromSlash(rel))
	if fi, err := os.Lstat(oldPath); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	if actual, _, err := hashFile(oldPath); err != nil || actual != sum {
		return false
	}
	return os.Link(oldPath, dest) == nil
}

// resolvePath makes a path absolute and resolves symlinks in the
// part that exists, so "inside the data directory" cannot be dodged
// (or falsely triggered) through a link.
func resolvePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	rest := ""
	for {
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			return filepath.Join(resolved, rest), nil
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return abs, nil
		}
		rest = filepath.Join(filepath.Base(abs), rest)
		abs = parent
	}
}

// withinDir reports whether path is dir or inside it. Both must be
// absolute and symlink-resolved; on Windows the comparison folds
// case, as the filesystem does.
func withinDir(dir, path string) bool {
	if runtime.GOOS == "windows" {
		dir, path = strings.ToLower(dir), strings.ToLower(path)
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
