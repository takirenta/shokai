package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"shokai/internal/model"
)

// Recipient submissions: external references ordinarily; exception
// file bytes are written by the web
// layer before CreateSubmission (slow I/O stays outside the write
// transaction); if this returns an error the caller removes them.

var ErrEmptySubmission = errors.New("submission has no files or external references")
var ErrSubmissionStale = errors.New("submission set changed")

type SubmissionGuard struct {
	ExpectedVersion                int
	CarriedFileIDs, CarriedLinkIDs []int64
}

// ErrFileBytesNotAllowed is the reference-case rule at the store
// boundary, not merely a hidden form field.
var ErrFileBytesNotAllowed = errors.New("reference case does not accept submission or final file bytes")

// CreateSubmission records a direct (or metadata-less) version.
func (s *Store) CreateSubmission(recipientID, submittedBy int64, note string, proxy bool, files []model.SubmissionFile, links []model.SubmissionLink) (model.Submission, error) {
	return s.CreateSubmissionRecord(recipientID, submittedBy, note, proxy, time.Time{}, "", files, links)
}

// CreateSubmissionRecord records one immutable, complete version.
// receivedAt / receivedMethod are the proxy facts — when the
// material actually arrived and by what channel — and are stored
// only for a proxy registration: a direct submission arrived by
// being submitted, and its created_at already says when. Carried
// files arrive here with the previous version's storage name and
// hash, so no bytes are written for them at all.
func (s *Store) CreateSubmissionRecord(recipientID, submittedBy int64, note string, proxy bool, receivedAt time.Time, receivedMethod string, files []model.SubmissionFile, links []model.SubmissionLink) (model.Submission, error) {
	return s.createSubmissionRecord(recipientID, submittedBy, note, proxy, receivedAt, receivedMethod, files, links, nil, nil)
}
func (s *Store) CreateSubmissionRecordGuarded(recipientID, submittedBy int64, note string, proxy bool, receivedAt time.Time, receivedMethod string, files []model.SubmissionFile, links []model.SubmissionLink, guard SubmissionGuard) (model.Submission, error) {
	return s.createSubmissionRecord(recipientID, submittedBy, note, proxy, receivedAt, receivedMethod, files, links, &guard, nil)
}

// CreateSubmissionRecordGuardedAudited also moves an incoming case
// still 未着手 to 作成中 and inserts the audit row audit composes
// from the fixed version, all in the submission's transaction: an
// audit failure records no version (the caller removes any uploaded
// exception bytes, as on every error here).
func (s *Store) CreateSubmissionRecordGuardedAudited(recipientID, submittedBy int64, note string, proxy bool, receivedAt time.Time, receivedMethod string, files []model.SubmissionFile, links []model.SubmissionLink, guard SubmissionGuard, audit func(model.Submission) AuditRecord) (model.Submission, error) {
	return s.createSubmissionRecord(recipientID, submittedBy, note, proxy, receivedAt, receivedMethod, files, links, &guard, audit)
}
func (s *Store) createSubmissionRecord(recipientID, submittedBy int64, note string, proxy bool, receivedAt time.Time, receivedMethod string, files []model.SubmissionFile, links []model.SubmissionLink, guard *SubmissionGuard, audit func(model.Submission) AuditRecord) (model.Submission, error) {
	if err := s.ensureRecipientWritable(recipientID); err != nil {
		return model.Submission{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return model.Submission{}, err
	}
	defer tx.Rollback()
	if guard != nil {
		var latest int
		var latestID int64
		_ = tx.QueryRow(`SELECT COALESCE(MAX(version),0), COALESCE((SELECT id FROM submissions WHERE case_recipient_id=? ORDER BY version DESC LIMIT 1),0) FROM submissions WHERE case_recipient_id=?`, recipientID, recipientID).Scan(&latest, &latestID)
		if latest != guard.ExpectedVersion {
			return model.Submission{}, ErrSubmissionStale
		}
		for _, id := range guard.CarriedFileIDs {
			var n int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM submission_files WHERE id=? AND submission_id=? AND hidden_at IS NULL`, id, latestID).Scan(&n); err != nil || n != 1 {
				return model.Submission{}, ErrSubmissionStale
			}
		}
		for _, id := range guard.CarriedLinkIDs {
			var n int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM submission_links WHERE id=? AND submission_id=? AND hidden_at IS NULL`, id, latestID).Scan(&n); err != nil || n != 1 {
				return model.Submission{}, ErrSubmissionStale
			}
		}
	}
	sub, err := createSubmissionTx(tx, recipientID, submittedBy, note, proxy, receivedAt, receivedMethod, files, links)
	if err != nil {
		return model.Submission{}, err
	}
	if audit != nil {
		if err := startIncomingCaseTx(tx, recipientID); err != nil {
			return model.Submission{}, err
		}
		if err := s.writeAudit(tx, audit(sub)); err != nil {
			return model.Submission{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return model.Submission{}, err
	}
	return sub, nil
}

// createSubmissionTx is CreateSubmissionRecord inside a caller's
// transaction, so bulk reference recording can fix many versions,
// their audit rows and their notifications in one transaction.
func createSubmissionTx(tx querier, recipientID, submittedBy int64, note string, proxy bool, receivedAt time.Time, receivedMethod string, files []model.SubmissionFile, links []model.SubmissionLink) (model.Submission, error) {
	if err := ensureRecipientWritableQ(tx, recipientID); err != nil {
		return model.Submission{}, err
	}
	if len(files) == 0 && len(links) == 0 {
		return model.Submission{}, ErrEmptySubmission
	}
	for _, f := range files {
		// A hidden file arrives masked (no storage name); it must
		// never be carried into a new version (accident.go).
		if f.IsHidden() || f.StorageName == "" {
			return model.Submission{}, errors.New("submission file has no stored bytes")
		}
	}
	for i := range links {
		if links[i].IsHidden() {
			return model.Submission{}, errors.New("hidden external reference cannot be carried")
		}
		ref, err := model.NormalizeExternalFileReference(links[i].ExternalFileReference)
		if err != nil {
			return model.Submission{}, err
		}
		links[i].ExternalFileReference = ref
	}
	var handoff string
	if err := tx.QueryRow(`SELECT c.file_handoff FROM cases c JOIN case_recipients r ON r.case_id=c.id WHERE r.id=?`, recipientID).Scan(&handoff); err != nil {
		return model.Submission{}, err
	}
	if len(files) > 0 && handoff != model.FileHandoffUpload {
		return model.Submission{}, ErrFileBytesNotAllowed
	}
	var version int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(version),0)+1 FROM submissions WHERE case_recipient_id=?`, recipientID).Scan(&version); err != nil {
		return model.Submission{}, err
	}
	var by any
	if submittedBy > 0 {
		by = submittedBy
	}
	proxyInt := 0
	if proxy {
		proxyInt = 1
	}
	now := Now()
	received := ""
	if !proxy {
		receivedAt, receivedMethod = time.Time{}, ""
	} else if !receivedAt.IsZero() {
		received = receivedAt.UTC().Format(time.RFC3339)
	}
	res, err := tx.Exec(`INSERT INTO submissions (case_recipient_id,version,submitted_by,note,proxy,created_at,received_at,received_method) VALUES (?,?,?,?,?,?,?,?)`,
		recipientID, version, by, note, proxyInt, now, received, receivedMethod)
	if err != nil {
		return model.Submission{}, fmt.Errorf("insert submission: %w", err)
	}
	id, _ := res.LastInsertId()
	for i := range files {
		r, err := tx.Exec(`INSERT INTO submission_files (submission_id,file_name,content_type,size,storage_name,sha256,carried) VALUES (?,?,?,?,?,?,?)`,
			id, files[i].FileName, files[i].ContentType, files[i].Size, files[i].StorageName, files[i].SHA256, boolInt(files[i].Carried))
		if err != nil {
			return model.Submission{}, err
		}
		files[i].ID, _ = r.LastInsertId()
		files[i].SubmissionID = id
	}
	for i := range links {
		r, err := tx.Exec(`INSERT INTO submission_links (submission_id,location,label,carried,route,document_number,file_name,size,sha256,note) VALUES (?,?,?,?,?,?,?,?,?,?)`, id, links[i].Location, links[i].Label, boolInt(links[i].Carried), links[i].Route, links[i].DocumentNumber, links[i].FileName, links[i].Size, links[i].SHA256, links[i].Note)
		if err != nil {
			return model.Submission{}, err
		}
		links[i].ID, _ = r.LastInsertId()
		links[i].SubmissionID = id
	}
	if _, err := tx.Exec(`UPDATE case_recipients SET status=?,responded_at=?,status_reason='',status_set_by=NULL,status_set_at=NULL,updated_at=? WHERE id=?`,
		model.RecipientAnswered, now, now, recipientID); err != nil {
		return model.Submission{}, err
	}
	return model.Submission{ID: id, CaseRecipientID: recipientID, Version: version, SubmittedBy: submittedBy,
		Note: note, Proxy: proxy, ReceivedAt: ParseTime(received), ReceivedMethod: receivedMethod,
		CreatedAt: ParseTime(now), Files: files, Links: links}, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Store) listSubmissions(where string, args ...any) ([]model.Submission, error) {
	return listSubmissionsQ(s.db, where, args...)
}

func listSubmissionsQ(q querier, where string, args ...any) ([]model.Submission, error) {
	rows, err := q.Query(`SELECT s.id,s.case_recipient_id,s.version,COALESCE(s.submitted_by,0),COALESCE(u.name,''),s.note,s.proxy,s.created_at,s.received_at,s.received_method
		FROM submissions s JOIN case_recipients r ON r.id=s.case_recipient_id LEFT JOIN users u ON u.id=s.submitted_by
		WHERE `+where+` ORDER BY s.case_recipient_id,s.version`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Submission
	index := map[int64]int{}
	for rows.Next() {
		var v model.Submission
		var proxy int
		var created, received string
		if err := rows.Scan(&v.ID, &v.CaseRecipientID, &v.Version, &v.SubmittedBy, &v.SubmittedByName, &v.Note, &proxy, &created, &received, &v.ReceivedMethod); err != nil {
			return nil, err
		}
		v.Proxy = proxy != 0
		v.CreatedAt = ParseTime(created)
		v.ReceivedAt = ParseTime(received)
		index[v.ID] = len(out)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	// Child rows use the same case/recipient scope. Fetching every
	// file in a years-old ledger to render one case was the obvious
	// scale failure at hundreds of thousands of recipient rows.
	frows, err := q.Query(`SELECT f.id,f.submission_id,f.file_name,f.content_type,f.size,f.storage_name,f.sha256,f.carried, `+hidingSelect("f")+`
		FROM submission_files f JOIN submissions s ON s.id=f.submission_id
		JOIN case_recipients r ON r.id=s.case_recipient_id
		LEFT JOIN users hu ON hu.id = f.hidden_by WHERE `+where+` ORDER BY f.id`, args...)
	if err != nil {
		return nil, err
	}
	defer frows.Close()
	for frows.Next() {
		var f model.SubmissionFile
		var carried int
		var hs hidingScan
		if err := frows.Scan(&f.ID, &f.SubmissionID, &f.FileName, &f.ContentType, &f.Size, &f.StorageName, &f.SHA256, &carried,
			&hs.hidden, &f.HiddenBy, &f.HiddenReasonCategory, &hs.purged, &f.HiddenByName); err != nil {
			return nil, err
		}
		f.Carried = carried != 0
		hs.apply(&f.AccidentHiding)
		maskHiddenFile(&f) // accident hiding: tombstone only (accident.go)
		if i, ok := index[f.SubmissionID]; ok {
			out[i].Files = append(out[i].Files, f)
		}
	}
	if err := frows.Err(); err != nil {
		return nil, err
	}
	lrows, err := q.Query(`SELECT l.id,l.submission_id,l.route,l.document_number,l.location,l.label,l.file_name,l.size,l.sha256,l.note,l.carried, `+hidingSelect("l")+`
		FROM submission_links l JOIN submissions s ON s.id=l.submission_id
		JOIN case_recipients r ON r.id=s.case_recipient_id
		LEFT JOIN users hu ON hu.id=l.hidden_by WHERE `+where+` ORDER BY l.id`, args...)
	if err != nil {
		return nil, err
	}
	defer lrows.Close()
	for lrows.Next() {
		var l model.SubmissionLink
		var carried int
		var hs hidingScan
		if err := lrows.Scan(&l.ID, &l.SubmissionID, &l.Route, &l.DocumentNumber, &l.Location, &l.Label, &l.FileName, &l.Size, &l.SHA256, &l.Note, &carried,
			&hs.hidden, &l.HiddenBy, &l.HiddenReasonCategory, &hs.purged, &l.HiddenByName); err != nil {
			return nil, err
		}
		l.Carried = carried != 0
		hs.apply(&l.AccidentHiding)
		maskHiddenReference(&l.ExternalFileReference, l.AccidentHiding)
		if i, ok := index[l.SubmissionID]; ok {
			out[i].Links = append(out[i].Links, l)
		}
	}
	return out, lrows.Err()
}

func (s *Store) ListSubmissionsForCase(caseID int64) ([]model.Submission, error) {
	return s.listSubmissions(`r.case_id=?`, caseID)
}
func (s *Store) ListSubmissionsForRecipient(recipientID int64) ([]model.Submission, error) {
	return s.listSubmissions(`s.case_recipient_id=?`, recipientID)
}
func (s *Store) ListAllSubmissions(viewer ...int64) ([]model.Submission, error) {
	where, args := visibleScope("r.case_id", viewer)
	return s.listSubmissions(where, args...)
}

func (s *Store) GetSubmissionFile(id int64) (model.SubmissionFile, error) {
	var f model.SubmissionFile
	var carried int
	var hs hidingScan
	err := s.db.QueryRow(`SELECT f.id,f.submission_id,f.file_name,f.content_type,f.size,f.storage_name,f.sha256,f.carried,r.case_id,r.id,s.version, `+hidingSelect("f")+`
		FROM submission_files f JOIN submissions s ON s.id=f.submission_id JOIN case_recipients r ON r.id=s.case_recipient_id
		LEFT JOIN users hu ON hu.id = f.hidden_by WHERE f.id=?`, id).
		Scan(&f.ID, &f.SubmissionID, &f.FileName, &f.ContentType, &f.Size, &f.StorageName, &f.SHA256, &carried, &f.CaseID, &f.CaseRecipientID, &f.Version,
			&hs.hidden, &f.HiddenBy, &f.HiddenReasonCategory, &hs.purged, &f.HiddenByName)
	f.Carried = carried != 0
	hs.apply(&f.AccidentHiding)
	maskHiddenFile(&f)
	return f, err
}

// CaseHasResponses protects response-method changes from orphaning
// either form answers (drafts included) or submission versions.
func (s *Store) CaseHasResponses(caseID int64) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM answers a JOIN case_recipients r ON r.id=a.case_recipient_id WHERE r.case_id=?) +
		(SELECT COUNT(*) FROM submissions s JOIN case_recipients r ON r.id=s.case_recipient_id WHERE r.case_id=?)`, caseID, caseID).Scan(&n)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return n > 0, err
}
