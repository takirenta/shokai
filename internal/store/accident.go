package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"shokai/internal/model"
)

// Accident exit (migration 0018). Three formal paths for things that
// go wrong in real use, none of them a general administrator
// backdoor:
//
//   - Hiding a submitted file or a comment/Q&A post that contains a
//     sensitive mistake. Administrators are system-wide ACCOUNT
//     administrators, not implicit readers of every case
//     (visibility.go), so the path is by exact reported ID and the
//     lookup returns no title, filename, body, author or unit —
//     only enough to confirm the report names a real row. Content
//     is masked here in the store, so UI, downloads, ZIP, CSV and
//     JSON cannot leak what they never received; search reads the
//     rows themselves and excludes hidden files in its filename leg
//     (filters.go), and never searches a body at all. Notifications
//     never carried comment or
//     file content either, with one exception handled below: a
//     差し戻し reason is copied into the thread, the recipient's
//     status_reason, the audit detail and the notification, so
//     hiding that thread post scrubs those exact copies too.
//   - Physical purge, server command only (PurgeHiddenItems).
//   - Reassigning a case whose consolidating unit has no active
//     staff left, and restoring a logically deleted attachment.

const (
	AccidentSubmissionFile = "submission_file"
	AccidentFinalFile      = "final_submission_file" // 0022: same exit, consolidated file
	AccidentSubmissionRef  = "submission_reference"  // 0024
	AccidentFinalRef       = "final_submission_reference"
	AccidentComment        = "comment"
)

var (
	ErrInvalidHideCategory     = errors.New("invalid hide reason category")
	ErrAlreadyHidden           = errors.New("item is already hidden")
	ErrCaseNotOrphaned         = errors.New("case consolidating unit still has active staff")
	ErrInvalidReassignTarget   = errors.New("reassignment target is not an active internal worker")
	ErrReassignTargetRecipient = errors.New("reassignment target unit is a recipient of the case")
)

// maskHiddenFile / maskHiddenComment are the single masking point:
// every store read of these rows passes through them.
func maskHiddenFile(f *model.SubmissionFile) {
	if f.IsHidden() {
		f.FileName, f.ContentType, f.StorageName, f.SHA256 = "", "", "", ""
		f.Size = 0
	}
}

func maskHiddenReference(r *model.ExternalFileReference, h model.AccidentHiding) {
	if h.IsHidden() {
		*r = model.ExternalFileReference{}
	}
}

func maskHiddenComment(c *model.Comment) {
	if c.IsHidden() {
		c.Body = ""
	}
}

// hidingSelect is the tombstone column list for alias a, with the
// hiding administrator joined as hu.
func hidingSelect(a string) string {
	return fmt.Sprintf(`COALESCE(%s.hidden_at,''), COALESCE(%s.hidden_by,0), %s.hidden_reason_category, COALESCE(%s.purged_at,''), COALESCE(hu.name,'')`, a, a, a, a)
}

type hidingScan struct{ hidden, purged string }

func (h hidingScan) apply(t *model.AccidentHiding) {
	t.HiddenAt = ParseTime(h.hidden)
	t.PurgedAt = ParseTime(h.purged)
}

// AccidentItem is the minimal metadata an administrator sees for a
// reported row: identifiers they typed, when it was created, and
// structural facts. Deliberately no case title, filename, body,
// hash, author or organization.
type AccidentItem struct {
	Type      string
	ID        int64
	CaseID    int64
	CreatedAt time.Time
	Version   int  // submission files only
	Thread    bool // comments only: Q&A thread rather than case-level
	// AffectedRows is how many submission-file rows in the case
	// hold the same bytes (carried copies share the storage name; a
	// re-upload of identical bytes shares the hash). All of them
	// hide together. 1 for a comment.
	AffectedRows int
	model.AccidentHiding
}

type rowQuerier interface {
	QueryRow(string, ...any) *sql.Row
}

// sameBytesCondition matches submission-file rows of one case
// (aliased f, with submissions s and case_recipients r joined)
// holding the same bytes as the reported row. Args: caseID,
// storageName, storageName, sha256, sha256.
const sameBytesCondition = `r.case_id = ? AND ((? <> '' AND f.storage_name = ?) OR (? <> '' AND f.sha256 = ?))`

type accidentRaw struct {
	storage, sha, body, recipient string
	ref                           *model.ExternalFileReference
}

// referenceMatch is a condition on alias l. A declared hash ties a
// reference to uploaded bytes and to other references; without one,
// carried/exact copies are tied by route + document number +
// location + filename. Nothing is guessed from a filename alone.
func referenceMatch(raw accidentRaw) (string, []any) {
	cond := `(? <> '' AND l.sha256 = ?)`
	args := []any{raw.sha, raw.sha}
	if raw.ref != nil {
		cond = `(` + cond + ` OR (l.route=? AND l.document_number=? AND l.location=? AND l.file_name=?))`
		args = append(args, raw.ref.Route, raw.ref.DocumentNumber, raw.ref.Location, raw.ref.FileName)
	}
	return cond, args
}

func accidentTableQueries(caseID int64, raw accidentRaw) []struct {
	table, selectIDs string
	args             []any
} {
	refCond, refArgs := referenceMatch(raw)
	withCase := func(args []any) []any { return append([]any{caseID}, args...) }
	return []struct {
		table, selectIDs string
		args             []any
	}{
		{"submission_files", `SELECT f.id FROM submission_files f JOIN submissions s ON s.id=f.submission_id JOIN case_recipients r ON r.id=s.case_recipient_id WHERE ` + sameBytesCondition,
			[]any{caseID, raw.storage, raw.storage, raw.sha, raw.sha}},
		{"final_submission_files", `SELECT f.id FROM final_submission_files f JOIN final_submissions v ON v.id=f.final_submission_id WHERE v.case_id=? AND ((?<>'' AND f.storage_name=?) OR (?<>'' AND f.sha256=?))`,
			[]any{caseID, raw.storage, raw.storage, raw.sha, raw.sha}},
		{"submission_links", `SELECT l.id FROM submission_links l JOIN submissions s ON s.id=l.submission_id JOIN case_recipients r ON r.id=s.case_recipient_id WHERE r.case_id=? AND ` + refCond, withCase(refArgs)},
		{"final_submission_links", `SELECT l.id FROM final_submission_links l JOIN final_submissions v ON v.id=l.final_submission_id WHERE v.case_id=? AND ` + refCond, withCase(refArgs)},
	}
}

func countSameBytes(q rowQuerier, caseID int64, raw accidentRaw, it *AccidentItem) error {
	total := 0
	for _, t := range accidentTableQueries(caseID, raw) {
		var n int
		if err := q.QueryRow(`SELECT COUNT(*) FROM (`+t.selectIDs+`)`, t.args...).Scan(&n); err != nil {
			return err
		}
		total += n
	}
	if total > 0 {
		it.AffectedRows = total
	}
	return nil
}

func lookupAccidentItem(q rowQuerier, itemType string, id, caseID int64) (AccidentItem, accidentRaw, error) {
	// Returns the item plus, for internal use only, the file's raw
	// storage name and hash (or the comment's raw body and "").
	// Callers above the store get AccidentItem alone.
	it := AccidentItem{Type: itemType, ID: id, CaseID: caseID, AffectedRows: 1}
	var hs hidingScan
	var created string
	switch itemType {
	case AccidentSubmissionFile:
		var storage, sha string
		err := q.QueryRow(`SELECT s.created_at, s.version, f.storage_name, f.sha256, `+hidingSelect("f")+`
			FROM submission_files f
			JOIN submissions s ON s.id = f.submission_id
			JOIN case_recipients r ON r.id = s.case_recipient_id
			LEFT JOIN users hu ON hu.id = f.hidden_by
			WHERE f.id = ? AND r.case_id = ?`, id, caseID).
			Scan(&created, &it.Version, &storage, &sha, &hs.hidden, &it.HiddenBy, &it.HiddenReasonCategory, &hs.purged, &it.HiddenByName)
		if err != nil {
			return it, accidentRaw{}, err
		}
		it.CreatedAt = ParseTime(created)
		hs.apply(&it.AccidentHiding)
		if err := countSameBytes(q, caseID, accidentRaw{storage: storage, sha: sha}, &it); err != nil {
			return it, accidentRaw{}, err
		}
		return it, accidentRaw{storage: storage, sha: sha}, nil
	case AccidentFinalFile:
		var storage, sha string
		err := q.QueryRow(`SELECT v.created_at, v.version, f.storage_name, f.sha256, `+hidingSelect("f")+`
			FROM final_submission_files f
			JOIN final_submissions v ON v.id = f.final_submission_id
			LEFT JOIN users hu ON hu.id = f.hidden_by
			WHERE f.id = ? AND v.case_id = ?`, id, caseID).
			Scan(&created, &it.Version, &storage, &sha, &hs.hidden, &it.HiddenBy, &it.HiddenReasonCategory, &hs.purged, &it.HiddenByName)
		if err != nil {
			return it, accidentRaw{}, err
		}
		it.CreatedAt = ParseTime(created)
		hs.apply(&it.AccidentHiding)
		if err := countSameBytes(q, caseID, accidentRaw{storage: storage, sha: sha}, &it); err != nil {
			return it, accidentRaw{}, err
		}
		return it, accidentRaw{storage: storage, sha: sha}, nil
	case AccidentSubmissionRef, AccidentFinalRef:
		var ref model.ExternalFileReference
		query := `SELECT s.created_at, s.version, l.route,l.document_number,l.location,l.label,l.file_name,l.size,l.sha256,l.note, ` + hidingSelect("l") + `
			FROM submission_links l JOIN submissions s ON s.id=l.submission_id
			JOIN case_recipients r ON r.id=s.case_recipient_id
			LEFT JOIN users hu ON hu.id=l.hidden_by WHERE l.id=? AND r.case_id=?`
		if itemType == AccidentFinalRef {
			query = `SELECT v.created_at, v.version, l.route,l.document_number,l.location,l.label,l.file_name,l.size,l.sha256,l.note, ` + hidingSelect("l") + `
				FROM final_submission_links l JOIN final_submissions v ON v.id=l.final_submission_id
				LEFT JOIN users hu ON hu.id=l.hidden_by WHERE l.id=? AND v.case_id=?`
		}
		err := q.QueryRow(query, id, caseID).Scan(&created, &it.Version, &ref.Route, &ref.DocumentNumber,
			&ref.Location, &ref.Label, &ref.FileName, &ref.Size, &ref.SHA256, &ref.Note,
			&hs.hidden, &it.HiddenBy, &it.HiddenReasonCategory, &hs.purged, &it.HiddenByName)
		if err != nil {
			return it, accidentRaw{}, err
		}
		it.CreatedAt = ParseTime(created)
		hs.apply(&it.AccidentHiding)
		raw := accidentRaw{sha: ref.SHA256, ref: &ref}
		if err := countSameBytes(q, caseID, raw, &it); err != nil {
			return it, accidentRaw{}, err
		}
		return it, raw, nil
	case AccidentComment:
		var body string
		var recipientID int64
		err := q.QueryRow(`SELECT c.created_at, COALESCE(c.case_recipient_id,0), c.body, `+hidingSelect("c")+`
			FROM comments c LEFT JOIN users hu ON hu.id = c.hidden_by
			WHERE c.id = ? AND c.case_id = ?`, id, caseID).
			Scan(&created, &recipientID, &body, &hs.hidden, &it.HiddenBy, &it.HiddenReasonCategory, &hs.purged, &it.HiddenByName)
		if err != nil {
			return it, accidentRaw{}, err
		}
		it.CreatedAt = ParseTime(created)
		it.Thread = recipientID != 0
		hs.apply(&it.AccidentHiding)
		return it, accidentRaw{body: body, recipient: fmt.Sprint(recipientID)}, nil
	}
	return it, accidentRaw{}, sql.ErrNoRows
}

// LookupAccidentItem resolves an exact reported (type, item ID,
// case ID) triple to minimal metadata. A wrong case ID is the same
// not-found as a wrong item ID: the administrator cannot probe
// which case a row belongs to.
func (s *Store) LookupAccidentItem(itemType string, id, caseID int64) (AccidentItem, error) {
	it, _, err := lookupAccidentItem(s.db, itemType, id, caseID)
	return it, err
}

func (s *Store) auditTx(tx *sql.Tx, actorID int64, action, entityType string, entityID int64, detail string) error {
	return s.writeAudit(tx, AuditRecord{actorID, action, entityType, entityID, detail})
}

// HideAccidentItem hides one reported row — for a file, every row
// of the case holding the same bytes, so a carried copy in another
// version never stays downloadable — with a required reason
// category, in one transaction with its audit entry. The audit
// entity is the item, not the case: case history is readable by
// watchers and other recipients, who may not even know the file or
// thread exists; the tombstone itself shows only where the content
// was visible. Authority (administrator) is the web layer's check.
func (s *Store) HideAccidentItem(actorID int64, itemType string, id, caseID int64, category string) (int, error) {
	if !model.ValidHideReasonCategory(category) {
		return 0, ErrInvalidHideCategory
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	it, raw, err := lookupAccidentItem(tx, itemType, id, caseID)
	if err != nil {
		return 0, err
	}
	if it.IsHidden() {
		return 0, ErrAlreadyHidden
	}
	now := Now()
	affected := 1
	var detail string
	if itemType != AccidentComment {
		affected = 0
		for _, t := range accidentTableQueries(caseID, raw) {
			// t.table is a literal from accidentTableQueries.
			res, err := tx.Exec(`UPDATE `+t.table+` SET hidden_at=?, hidden_by=?, hidden_reason_category=?
				WHERE hidden_at IS NULL AND id IN (`+t.selectIDs+`)`,
				append([]any{now, actorID, category}, t.args...)...)
			if err != nil {
				return 0, err
			}
			n, _ := res.RowsAffected()
			affected += int(n)
		}
		what := map[string]string{
			AccidentSubmissionFile: "提出ファイル", AccidentFinalFile: "最終提出ファイル",
			AccidentSubmissionRef: "提出の外部ファイル参照", AccidentFinalRef: "最終提出の外部ファイル参照",
		}[itemType]
		detail = fmt.Sprintf("%s（ID %d、案件ID %d）を事故対応で非表示（理由分類：%s、同一内容・同一参照 %d 行）",
			what, id, caseID, model.HideReasonCategoryLabel(category), affected)
	} else {
		if _, err := tx.Exec(`UPDATE comments SET hidden_at = ?, hidden_by = ?, hidden_reason_category = ?
			WHERE id = ? AND hidden_at IS NULL`, now, actorID, category, id); err != nil {
			return 0, err
		}
		if err := scrubReturnReasonCopies(tx, caseID, raw.body, raw.recipient); err != nil {
			return 0, err
		}
		kind := "案件コメント"
		if it.Thread {
			kind = "質疑スレッド投稿"
		}
		detail = fmt.Sprintf("%s（ID %d、案件ID %d）を事故対応で非表示（理由分類：%s）",
			kind, id, caseID, model.HideReasonCategoryLabel(category))
	}
	if err := s.auditTx(tx, actorID, "accident.hide", itemType, id, detail); err != nil {
		return 0, err
	}
	return affected, tx.Commit()
}

// scrubReturnReasonCopies handles the one place comment content was
// ever copied: a 差し戻し reason lands in the thread post, the
// recipient's status_reason, the case audit detail and the
// notification body, all as the exact same string. Hiding the post
// replaces those exact copies; nothing is pattern-matched or
// guessed. recipientRaw is the comment's case_recipient_id.
func scrubReturnReasonCopies(tx *sql.Tx, caseID int64, body, recipientRaw string) error {
	const prefix = "差し戻し理由："
	if recipientRaw == "0" || !strings.HasPrefix(body, prefix) {
		return nil
	}
	reason := strings.TrimPrefix(body, prefix)
	if reason == "" {
		return nil
	}
	if _, err := tx.Exec(`UPDATE case_recipients SET status_reason = '（事故対応で非表示）'
		WHERE id = ? AND status_reason = ?`, recipientRaw, reason); err != nil {
		return err
	}
	old, repl := "（理由："+reason+"）", "（理由：事故対応で非表示）"
	for _, q := range []struct{ sel, upd string }{
		{`SELECT id, detail FROM audit_log WHERE entity_type = 'case' AND entity_id = ?`,
			`UPDATE audit_log SET detail = ? WHERE id = ?`},
		{`SELECT id, body FROM notifications WHERE case_id = ?`,
			`UPDATE notifications SET body = ? WHERE id = ?`},
	} {
		rows, err := tx.Query(q.sel, caseID)
		if err != nil {
			return err
		}
		type fix struct {
			id   int64
			text string
		}
		var fixes []fix
		for rows.Next() {
			var f fix
			if err := rows.Scan(&f.id, &f.text); err != nil {
				rows.Close()
				return err
			}
			if strings.Contains(f.text, old) {
				f.text = strings.ReplaceAll(f.text, old, repl)
				fixes = append(fixes, f)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, f := range fixes {
			if _, err := tx.Exec(q.upd, f.text, f.id); err != nil {
				return err
			}
		}
	}
	return nil
}

// --- Physical purge -------------------------------------------------------

// PurgeReport counts one PurgeHiddenItems run. SkippedShared rows
// stay hidden-but-unpurged because their bytes are still referenced
// by a live row (see below); MissingFiles were already gone.
type PurgeReport struct {
	FileRowsPurged       int
	PhysicalFilesRemoved int
	MissingFiles         int
	CommentsPurged       int
	ReferenceRowsPurged  int
	SkippedShared        int
	SkippedHold          int // hidden rows of cases under a hold (0026)
}

// A case under a legal/administrative hold (0026) is out of the
// purge whole: its hidden rows stay hidden-but-unpurged until the
// hold is released. These fragments name each table's case; held is
// "the case has a hold", so a purgeable row is NOT held.
const (
	heldSubmissionRow = `EXISTS (SELECT 1 FROM submissions hs JOIN case_recipients hr ON hr.id = hs.case_recipient_id
		JOIN cases hc ON hc.id = hr.case_id WHERE hs.id = %s.submission_id AND hc.hold_kind <> '')`
	heldFinalRow = `EXISTS (SELECT 1 FROM final_submissions hv JOIN cases hc ON hc.id = hv.case_id
		WHERE hv.id = %s.final_submission_id AND hc.hold_kind <> '')`
	heldCommentRow = `EXISTS (SELECT 1 FROM cases hc WHERE hc.id = comments.case_id AND hc.hold_kind <> '')`
)

func heldRow(fragment, alias string) string { return fmt.Sprintf(fragment, alias) }

// HiddenItemCounts reports what a purge would touch, for the CLI's
// confirmation prompt: held cases are not in the count, because the
// purge will not touch them. Counts only — no names, no content.
func (s *Store) HiddenItemCounts() (files, comments int, err error) {
	err = s.db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM submission_files f WHERE f.hidden_at IS NOT NULL AND f.purged_at IS NULL AND NOT `+heldRow(heldSubmissionRow, "f")+`) +
		(SELECT COUNT(*) FROM final_submission_files f WHERE f.hidden_at IS NOT NULL AND f.purged_at IS NULL AND NOT `+heldRow(heldFinalRow, "f")+`) +
		(SELECT COUNT(*) FROM submission_links l WHERE l.hidden_at IS NOT NULL AND l.purged_at IS NULL AND NOT `+heldRow(heldSubmissionRow, "l")+`) +
		(SELECT COUNT(*) FROM final_submission_links l WHERE l.hidden_at IS NOT NULL AND l.purged_at IS NULL AND NOT `+heldRow(heldFinalRow, "l")+`),
		(SELECT COUNT(*) FROM comments WHERE hidden_at IS NOT NULL AND purged_at IS NULL AND NOT `+heldCommentRow+`)`).Scan(&files, &comments)
	return files, comments, err
}

func (s *Store) heldHiddenCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM submission_files f WHERE f.hidden_at IS NOT NULL AND f.purged_at IS NULL AND ` + heldRow(heldSubmissionRow, "f") + `) +
		(SELECT COUNT(*) FROM final_submission_files f WHERE f.hidden_at IS NOT NULL AND f.purged_at IS NULL AND ` + heldRow(heldFinalRow, "f") + `) +
		(SELECT COUNT(*) FROM submission_links l WHERE l.hidden_at IS NOT NULL AND l.purged_at IS NULL AND ` + heldRow(heldSubmissionRow, "l") + `) +
		(SELECT COUNT(*) FROM final_submission_links l WHERE l.hidden_at IS NOT NULL AND l.purged_at IS NULL AND ` + heldRow(heldFinalRow, "l") + `) +
		(SELECT COUNT(*) FROM comments WHERE hidden_at IS NOT NULL AND purged_at IS NULL AND ` + heldCommentRow + `)`).Scan(&n)
	return n, err
}

// PurgeHiddenItems physically removes hidden content: the bytes of
// hidden submission files and the bodies of hidden comments. It is
// for the confirmed server command only — there is no web route —
// and it touches hidden, unpurged rows exclusively. Tombstones and
// audit stay. A purged file row has storage_name = ” (and blank
// filename/hash/content type, size 0), which is the contract
// backup/check tooling reads: ” references nothing on disk, while
// a hidden-but-unpurged row still names a real file that a backup
// must carry and a check must find.
//
// Shared storage: hiding already took every same-bytes submission
// row of the case, but purge re-checks before unlinking — if a
// non-hidden submission row or any attachment row of the case still
// references the storage name, the group is skipped whole and
// reported, never unlinked under a live row.
func (s *Store) PurgeHiddenItems() (PurgeReport, error) {
	var rep PurgeReport
	if n, err := s.heldHiddenCount(); err != nil {
		return rep, err
	} else {
		rep.SkippedHold = n
	}
	rows, err := s.db.Query(`SELECT 'submission_files', f.id, r.case_id, f.storage_name FROM submission_files f
		JOIN submissions s ON s.id = f.submission_id
		JOIN case_recipients r ON r.id = s.case_recipient_id
		JOIN cases hc ON hc.id = r.case_id AND hc.hold_kind = ''
		WHERE f.hidden_at IS NOT NULL AND f.purged_at IS NULL
		UNION ALL
		SELECT 'final_submission_files', f.id, v.case_id, f.storage_name FROM final_submission_files f
		JOIN final_submissions v ON v.id = f.final_submission_id
		JOIN cases hc ON hc.id = v.case_id AND hc.hold_kind = ''
		WHERE f.hidden_at IS NOT NULL AND f.purged_at IS NULL ORDER BY 1, 2`)
	if err != nil {
		return rep, err
	}
	type fileRow struct {
		table string
		id    int64
	}
	type group struct {
		caseID  int64
		storage string
		ids     []fileRow
	}
	groups := map[string]*group{}
	var order []*group
	for rows.Next() {
		var id, caseID int64
		var table, storage string
		if err := rows.Scan(&table, &id, &caseID, &storage); err != nil {
			rows.Close()
			return rep, err
		}
		key := fmt.Sprintf("%d/%s", caseID, storage)
		g := groups[key]
		if g == nil {
			g = &group{caseID: caseID, storage: storage}
			groups[key] = g
			order = append(order, g)
		}
		g.ids = append(g.ids, fileRow{table, id})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, err
	}

	// secure_delete is per-connection, and the pool holds several:
	// the purge, its checkpoint and its VACUUM run on one dedicated
	// connection, or the pragma could be set on a connection that
	// then does none of the deleting.
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return rep, err
	}
	defer conn.Close()
	_, _ = conn.ExecContext(ctx, `PRAGMA secure_delete=ON`)
	var groupErrs []error
	// One transaction per file group, held across the unlink: the
	// hold and live-reference checks are read under the write lock,
	// so a hold placed a moment later cannot find the bytes already
	// gone, and writers queue behind one unlink, not the whole purge.
	for _, g := range order {
		err := func() error {
			tx, err := conn.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			var hold string
			if err := tx.QueryRow(`SELECT hold_kind FROM cases WHERE id = ?`, g.caseID).Scan(&hold); err != nil {
				return err
			}
			if hold != "" {
				rep.SkippedHold += len(g.ids)
				return nil
			}
			if g.storage != "" {
				if !safeStorageName(g.storage) {
					groupErrs = append(groupErrs, fmt.Errorf("case %d: unsafe storage name", g.caseID))
					return nil
				}
				var live int
				if err := tx.QueryRow(`SELECT
					(SELECT COUNT(*) FROM submission_files f
						JOIN submissions s ON s.id = f.submission_id
						JOIN case_recipients r ON r.id = s.case_recipient_id
						WHERE r.case_id = ? AND f.storage_name = ? AND f.hidden_at IS NULL) +
					(SELECT COUNT(*) FROM attachments WHERE case_id = ? AND storage_name = ?) +
					(SELECT COUNT(*) FROM final_submission_files f JOIN final_submissions v ON v.id = f.final_submission_id
						WHERE v.case_id = ? AND f.storage_name = ? AND f.hidden_at IS NULL)`,
					g.caseID, g.storage, g.caseID, g.storage, g.caseID, g.storage).Scan(&live); err != nil {
					return err
				}
				if live > 0 {
					rep.SkippedShared += len(g.ids)
					return nil
				}
				// Unlink before the DB update: a crash in between
				// leaves a hidden row naming a missing file, which
				// the next purge run finishes (MissingFiles), never
				// live bytes under a row that claims to be purged.
				path := s.AttachmentFilePath(g.caseID, g.storage)
				if fi, e := os.Lstat(path); e == nil && !fi.Mode().IsRegular() {
					groupErrs = append(groupErrs, fmt.Errorf("case %d: not a regular file", g.caseID))
					return nil
				}
				if fi, e := os.Lstat(filepath.Dir(path)); e == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir()) {
					groupErrs = append(groupErrs, fmt.Errorf("case %d: unsafe directory", g.caseID))
					return nil
				}
				switch err := os.Remove(path); {
				case err == nil:
					rep.PhysicalFilesRemoved++
				case errors.Is(err, os.ErrNotExist):
					rep.MissingFiles++
				default:
					groupErrs = append(groupErrs, fmt.Errorf("remove hidden file of case %d: %w", g.caseID, err))
					return nil
				}
			}
			now := Now()
			for _, row := range g.ids {
				// row.table is one of the two literals the query
				// above produced, never caller input.
				res, err := tx.Exec(`UPDATE `+row.table+`
					SET file_name = '', content_type = '', size = 0, storage_name = '', sha256 = '', purged_at = ?
					WHERE id = ? AND hidden_at IS NOT NULL AND purged_at IS NULL`, now, row.id)
				if err != nil {
					return err
				}
				n, _ := res.RowsAffected()
				rep.FileRowsPurged += int(n)
			}
			return tx.Commit()
		}()
		if err != nil {
			return rep, err
		}
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return rep, err
	}
	defer tx.Rollback()
	now := Now()
	for _, l := range []struct{ table, held string }{
		{"submission_links", heldRow(heldSubmissionRow, "submission_links")},
		{"final_submission_links", heldRow(heldFinalRow, "final_submission_links")},
	} {
		res, err := tx.Exec(`UPDATE `+l.table+` SET route='other', document_number='', location='', label='',
			file_name='', size=0, sha256='', note='', purged_at=?
			WHERE hidden_at IS NOT NULL AND purged_at IS NULL AND NOT `+l.held, now)
		if err != nil {
			return rep, err
		}
		n, _ := res.RowsAffected()
		rep.ReferenceRowsPurged += int(n)
	}
	res, err := tx.Exec(`UPDATE comments SET body = '', purged_at = ?
		WHERE hidden_at IS NOT NULL AND purged_at IS NULL AND NOT `+heldCommentRow, now)
	if err != nil {
		return rep, err
	}
	n, _ := res.RowsAffected()
	rep.CommentsPurged = int(n)
	if rep.FileRowsPurged > 0 || rep.ReferenceRowsPurged > 0 || rep.CommentsPurged > 0 {
		if err := s.auditTx(tx, 0, "accident.purge", "accident", 0,
			fmt.Sprintf("非表示項目をサーバコマンドで物理削除（提出ファイル %d 行・実ファイル %d 件、外部参照 %d 行、コメント・質疑 %d 件、共有のため見送り %d 行、ホールド中のため見送り %d 行）",
				rep.FileRowsPurged, rep.PhysicalFilesRemoved, rep.ReferenceRowsPurged, rep.CommentsPurged, rep.SkippedShared, rep.SkippedHold)); err != nil {
			return rep, err
		}
	}
	if err := tx.Commit(); err != nil {
		return rep, err
	}
	// Best-effort physical scrub of freed pages/WAL; a busy live DB may
	// refuse VACUUM, which is reported rather than hidden.
	if _, err := conn.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		groupErrs = append(groupErrs, err)
	}
	if _, err := conn.ExecContext(ctx, `VACUUM`); err != nil {
		groupErrs = append(groupErrs, fmt.Errorf("VACUUM: %w", err))
	}
	return rep, errors.Join(groupErrs...)
}

// --- Attachment restore ---------------------------------------------------

// RestoreAttachment undoes a logical attachment deletion. The
// bytes never left the disk (attachments.go), so this is the whole
// operation; authority and the audit entry are the web layer's.
// Reports whether a deleted row was actually restored.
func (s *Store) RestoreAttachment(id int64) (bool, error) {
	if err := s.ensureAttachmentWritable(id); err != nil {
		return false, err
	}
	res, err := s.db.Exec(`UPDATE attachments SET deleted_at = NULL WHERE id = ? AND deleted_at IS NOT NULL`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// --- Orphaned cases ---------------------------------------------------------

// OrphanedCase is the minimum an administrator needs to reassign a
// case whose consolidating unit has no active staff: UID, kind,
// status, deadlines, the empty unit and how many recipient rows
// exist. No title — reassignment is account administration, not
// case reading, and the reporter can name the UID.
type OrphanedCase struct {
	ID                   int64
	UID                  string
	Kind                 string
	Direction            string
	Status               string
	Deadline             string
	DeadlineTime         string
	InternalDeadline     string
	InternalDeadlineTime string
	OwnerOrgID           int64
	OwnerOrgName         string
	RecipientTotal       int
}

func (c OrphanedCase) DeadlineText() string { return model.DeadlineText(c.Deadline, c.DeadlineTime) }
func (c OrphanedCase) InternalDeadlineText() string {
	return model.DeadlineText(c.InternalDeadline, c.InternalDeadlineTime)
}

// activeStaffCondition: an enabled worker (not a viewer) exists in
// the unit. Arg: orgID expression substituted by the caller.
func activeStaffExists(orgExpr string) string {
	return `EXISTS (SELECT 1 FROM users u WHERE u.org_id = ` + orgExpr +
		` AND u.disabled = 0 AND u.role IN ` + workerRoles + `)`
}

// ListOrphanedCases returns every case — terminal ones included,
// or a closed case of an emptied unit would be stranded unreadable
// forever — whose consolidating unit has no enabled worker left.
func (s *Store) ListOrphanedCases() ([]OrphanedCase, error) {
	rows, err := s.db.Query(`SELECT c.id, c.kind, c.direction, c.status,
		COALESCE(c.deadline,''), c.deadline_time, COALESCE(c.internal_deadline,''), c.internal_deadline_time, ` + ownerOrgExpr + `,
		COALESCE(NULLIF(o.path,''), o.name, ''),
		(SELECT COUNT(*) FROM case_recipients r WHERE r.case_id = c.id),
		COALESCE(c.previous_case_id,0), COALESCE(c.series_id,0), c.is_periodic, c.cadence
		FROM cases c LEFT JOIN organizations o ON o.id = ` + ownerOrgExpr + `
		WHERE NOT ` + activeStaffExists(ownerOrgExpr) + `
		ORDER BY c.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrphanedCase
	for rows.Next() {
		var oc OrphanedCase
		var prev, series int64
		var periodic int
		var cadence string
		if err := rows.Scan(&oc.ID, &oc.Kind, &oc.Direction, &oc.Status, &oc.Deadline, &oc.DeadlineTime,
			&oc.InternalDeadline, &oc.InternalDeadlineTime, &oc.OwnerOrgID, &oc.OwnerOrgName, &oc.RecipientTotal,
			&prev, &series, &periodic, &cadence); err != nil {
			return nil, err
		}
		oc.UID = model.Case{ID: oc.ID, PreviousCaseID: prev, SeriesID: series,
			IsPeriodic: periodic != 0, Cadence: cadence}.UID()
		out = append(out, oc)
	}
	return out, rows.Err()
}

// ReassignCandidate is one person an orphaned case can move to: an
// enabled worker of an active internal unit. Choosing the person
// chooses the unit, so a case can never land in another empty or
// abolished unit.
type ReassignCandidate struct {
	UserID  int64
	Name    string
	OrgID   int64
	OrgName string
}

func (s *Store) ListReassignCandidates() ([]ReassignCandidate, error) {
	rows, err := s.db.Query(`SELECT u.id, u.name, u.org_id, COALESCE(NULLIF(o.path,''), o.name)
		FROM users u JOIN organizations o ON o.id = u.org_id
		WHERE o.kind = 'internal' AND o.active = 1 AND u.disabled = 0 AND u.role IN ` + workerRoles + `
		ORDER BY o.path, u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReassignCandidate
	for rows.Next() {
		var c ReassignCandidate
		if err := rows.Scan(&c.UserID, &c.Name, &c.OrgID, &c.OrgName); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ReassignOrphanedCase moves a case whose consolidating unit has no
// active staff to the target worker's unit, naming that worker the
// case owner, in one transaction with a case-history audit entry
// that preserves the former unit's name.
//
// Party shapes (ValidateCaseParties) are kept, not broken:
//   - external_incoming: the sender is the external counterparty
//     and never changes; the new unit may already be a recipient
//     (it keeps its own share, as the shape allows).
//   - internal / legacy external_outgoing: sender and owner are the same
//     unit by shape, so both move. A target unit that is already a
//     recipient of an internal case is refused — the shape forbids
//     sender = recipient, and silently dropping or keeping the row
//     would break later edits; pick another unit.
//
// Recipients, their assignees and watchers are untouched. The old
// unit keeps access only if it is a recipient or has watchers —
// it has no active staff by definition. Orphanhood is re-checked
// inside the transaction, so this can never become a general
// "administrator moves any case" path.
func (s *Store) ReassignOrphanedCase(actorID, caseID, targetUserID int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var kind string
	var ownerOrgID int64
	var oldName string
	err = tx.QueryRow(`SELECT c.kind, `+ownerOrgExpr+`, COALESCE(NULLIF(o.path,''), o.name, '')
		FROM cases c LEFT JOIN organizations o ON o.id = `+ownerOrgExpr+`
		WHERE c.id = ?`, caseID).Scan(&kind, &ownerOrgID, &oldName)
	if err != nil {
		return err
	}
	var staff int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM users WHERE org_id = ? AND disabled = 0 AND role IN `+workerRoles,
		ownerOrgID).Scan(&staff); err != nil {
		return err
	}
	if staff > 0 {
		return ErrCaseNotOrphaned
	}
	var target ReassignCandidate
	err = tx.QueryRow(`SELECT u.id, u.name, u.org_id, COALESCE(NULLIF(o.path,''), o.name)
		FROM users u JOIN organizations o ON o.id = u.org_id
		WHERE u.id = ? AND o.kind = 'internal' AND o.active = 1 AND u.disabled = 0 AND u.role IN `+workerRoles,
		targetUserID).Scan(&target.UserID, &target.Name, &target.OrgID, &target.OrgName)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalidReassignTarget
	}
	if err != nil {
		return err
	}
	if kind != model.CaseKindExternalIncoming {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM case_recipients WHERE case_id = ? AND org_id = ?`,
			caseID, target.OrgID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrReassignTargetRecipient
		}
	}
	if kind == model.CaseKindExternalIncoming {
		_, err = tx.Exec(`UPDATE cases SET owner_org_id = ?, owner_user_id = ?, updated_at = ? WHERE id = ?`,
			target.OrgID, target.UserID, Now(), caseID)
	} else {
		_, err = tx.Exec(`UPDATE cases SET owner_org_id = ?, sender_org_id = ?, owner_user_id = ?, updated_at = ? WHERE id = ?`,
			target.OrgID, target.OrgID, target.UserID, Now(), caseID)
	}
	if err != nil {
		return err
	}
	if err := s.auditTx(tx, actorID, "case.reassigned", "case", caseID,
		fmt.Sprintf("取りまとめ部署「%s」に有効な担当者がいないため、管理者が案件を「%s」へ移管（担当者：%s）",
			oldName, target.OrgName, target.Name)); err != nil {
		return err
	}
	return tx.Commit()
}
