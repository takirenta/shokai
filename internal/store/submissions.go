package store

import (
	"database/sql"
	"errors"
	"fmt"

	"shokai/internal/model"
)

// Recipient file/link submissions. File bytes are written by the web
// layer before CreateSubmission (slow I/O stays outside the write
// transaction); if this returns an error the caller removes them.

var ErrEmptySubmission = errors.New("submission has no files or links")

func (s *Store) CreateSubmission(recipientID, submittedBy int64, note string, proxy bool, files []model.SubmissionFile, links []model.SubmissionLink) (model.Submission, error) {
	if len(files) == 0 && len(links) == 0 {
		return model.Submission{}, ErrEmptySubmission
	}
	tx, err := s.db.Begin()
	if err != nil {
		return model.Submission{}, err
	}
	defer tx.Rollback()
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
	res, err := tx.Exec(`INSERT INTO submissions (case_recipient_id,version,submitted_by,note,proxy,created_at) VALUES (?,?,?,?,?,?)`,
		recipientID, version, by, note, proxyInt, now)
	if err != nil {
		return model.Submission{}, fmt.Errorf("insert submission: %w", err)
	}
	id, _ := res.LastInsertId()
	for i := range files {
		r, err := tx.Exec(`INSERT INTO submission_files (submission_id,file_name,content_type,size,storage_name,sha256) VALUES (?,?,?,?,?,?)`,
			id, files[i].FileName, files[i].ContentType, files[i].Size, files[i].StorageName, files[i].SHA256)
		if err != nil {
			return model.Submission{}, err
		}
		files[i].ID, _ = r.LastInsertId()
		files[i].SubmissionID = id
	}
	for i := range links {
		r, err := tx.Exec(`INSERT INTO submission_links (submission_id,location,label) VALUES (?,?,?)`, id, links[i].Location, links[i].Label)
		if err != nil {
			return model.Submission{}, err
		}
		links[i].ID, _ = r.LastInsertId()
		links[i].SubmissionID = id
	}
	if _, err := tx.Exec(`UPDATE case_recipients SET status=?,responded_at=?,updated_at=? WHERE id=?`,
		model.RecipientAnswered, now, now, recipientID); err != nil {
		return model.Submission{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Submission{}, err
	}
	return model.Submission{ID: id, CaseRecipientID: recipientID, Version: version, SubmittedBy: submittedBy,
		Note: note, Proxy: proxy, CreatedAt: ParseTime(now), Files: files, Links: links}, nil
}

func (s *Store) listSubmissions(where string, args ...any) ([]model.Submission, error) {
	rows, err := s.db.Query(`SELECT s.id,s.case_recipient_id,s.version,COALESCE(s.submitted_by,0),COALESCE(u.name,''),s.note,s.proxy,s.created_at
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
		var created string
		if err := rows.Scan(&v.ID, &v.CaseRecipientID, &v.Version, &v.SubmittedBy, &v.SubmittedByName, &v.Note, &proxy, &created); err != nil {
			return nil, err
		}
		v.Proxy = proxy != 0
		v.CreatedAt = ParseTime(created)
		index[v.ID] = len(out)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	// LAN-scale data: fetch child rows and attach only selected IDs.
	frows, err := s.db.Query(`SELECT id,submission_id,file_name,content_type,size,storage_name,sha256 FROM submission_files ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer frows.Close()
	for frows.Next() {
		var f model.SubmissionFile
		if err := frows.Scan(&f.ID, &f.SubmissionID, &f.FileName, &f.ContentType, &f.Size, &f.StorageName, &f.SHA256); err != nil {
			return nil, err
		}
		if i, ok := index[f.SubmissionID]; ok {
			out[i].Files = append(out[i].Files, f)
		}
	}
	if err := frows.Err(); err != nil {
		return nil, err
	}
	lrows, err := s.db.Query(`SELECT id,submission_id,location,label FROM submission_links ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer lrows.Close()
	for lrows.Next() {
		var l model.SubmissionLink
		if err := lrows.Scan(&l.ID, &l.SubmissionID, &l.Location, &l.Label); err != nil {
			return nil, err
		}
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
func (s *Store) ListAllSubmissions() ([]model.Submission, error) {
	return s.listSubmissions(`1=1`)
}

func (s *Store) GetSubmissionFile(id int64) (model.SubmissionFile, error) {
	var f model.SubmissionFile
	err := s.db.QueryRow(`SELECT f.id,f.submission_id,f.file_name,f.content_type,f.size,f.storage_name,f.sha256,r.case_id,r.id,s.version
		FROM submission_files f JOIN submissions s ON s.id=f.submission_id JOIN case_recipients r ON r.id=s.case_recipient_id WHERE f.id=?`, id).
		Scan(&f.ID, &f.SubmissionID, &f.FileName, &f.ContentType, &f.Size, &f.StorageName, &f.SHA256, &f.CaseID, &f.CaseRecipientID, &f.Version)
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
