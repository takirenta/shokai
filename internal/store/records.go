package store

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"shokai/internal/model"
)

// Auditable records (0022): direct-form versions, the final
// external submission, audit-log filtering, and the per-recipient
// exception deadline. Ledger only — nothing here sends, fetches or
// calculates anything.

var ErrCorrectionReasonRequired = errors.New("correction reason required after the first submission")

// FormSubmissionMeta is who is submitting a form version and, for a
// proxy transcription, when the material actually arrived and by
// what channel.
type FormSubmissionMeta struct {
	ActorID          int64
	Proxy            bool
	ReceivedAt       time.Time
	ReceivedMethod   string
	CorrectionReason string
	// ExpectedToken, when set, is the AnswerToken the screen showed;
	// it is re-read inside the submission transaction. The web flow
	// always sets it and refuses a form without one.
	ExpectedToken string
}

// SubmitFormAnswers fixes one immutable form version and, in the
// same transaction, moves the answers.value cache to it and clears
// the submitted drafts. After the first submission a correction
// reason is mandatory — "the number changed" with no stated reason
// is the record an auditor cannot use. A prior submission is a
// version row, a legacy baseline, or submitted values written
// before versions existed.
func (s *Store) SubmitFormAnswers(recipientID int64, values map[int64]string, m FormSubmissionMeta) (model.FormSubmission, error) {
	return s.submitFormAnswers(recipientID, values, m, nil)
}

// SubmitFormAnswersAudited is the web submit: the version, the
// recipient's 提出済 status, an incoming case's move out of 未着手
// and the audit row audit composes from the fixed version commit
// together or not at all.
func (s *Store) SubmitFormAnswersAudited(recipientID int64, values map[int64]string, m FormSubmissionMeta, audit func(model.FormSubmission) AuditRecord) (model.FormSubmission, error) {
	return s.submitFormAnswers(recipientID, values, m, audit)
}
func (s *Store) submitFormAnswers(recipientID int64, values map[int64]string, m FormSubmissionMeta, audit func(model.FormSubmission) AuditRecord) (model.FormSubmission, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return model.FormSubmission{}, err
	}
	defer tx.Rollback()
	if err := recipientEditableQ(tx, recipientID, m.Proxy); err != nil {
		return model.FormSubmission{}, err
	}
	if m.ExpectedToken != "" {
		if err := checkAnswerTokenQ(tx, recipientID, m.ExpectedToken); err != nil {
			return model.FormSubmission{}, err
		}
	}
	var version, prior int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(version),0)+1,
		(SELECT COUNT(*) FROM form_submissions WHERE case_recipient_id=?) +
		(SELECT COUNT(*) FROM answers WHERE case_recipient_id=? AND value<>'')
		FROM form_submissions WHERE case_recipient_id=?`,
		recipientID, recipientID, recipientID).Scan(&version, &prior); err != nil {
		return model.FormSubmission{}, err
	}
	if prior > 0 && strings.TrimSpace(m.CorrectionReason) == "" {
		return model.FormSubmission{}, ErrCorrectionReasonRequired
	}
	if prior == 0 {
		m.CorrectionReason = ""
	}
	var by any
	if m.ActorID > 0 {
		by = m.ActorID
	}
	received := ""
	if !m.Proxy {
		m.ReceivedAt, m.ReceivedMethod = time.Time{}, ""
	} else if !m.ReceivedAt.IsZero() {
		received = m.ReceivedAt.UTC().Format(time.RFC3339)
	}
	now := Now()
	res, err := tx.Exec(`INSERT INTO form_submissions
		(case_recipient_id,version,submitted_by,proxy,received_at,received_method,correction_reason,legacy,created_at)
		VALUES (?,?,?,?,?,?,?,0,?)`,
		recipientID, version, by, boolInt(m.Proxy), received, m.ReceivedMethod,
		strings.TrimSpace(m.CorrectionReason), now)
	if err != nil {
		return model.FormSubmission{}, fmt.Errorf("insert form submission: %w", err)
	}
	id, _ := res.LastInsertId()
	for qid, v := range values {
		if _, err := tx.Exec(`INSERT INTO form_submission_values (form_submission_id,question_id,value) VALUES (?,?,?)`,
			id, qid, v); err != nil {
			return model.FormSubmission{}, err
		}
		if _, err := tx.Exec(`INSERT INTO answers (case_recipient_id,question_id,value,draft_value,updated_at)
			VALUES (?,?,?,NULL,?)
			ON CONFLICT (case_recipient_id,question_id)
			DO UPDATE SET value=excluded.value, draft_value=NULL, updated_at=excluded.updated_at`,
			recipientID, qid, v, now); err != nil {
			return model.FormSubmission{}, err
		}
	}
	out := model.FormSubmission{ID: id, CaseRecipientID: recipientID, Version: version,
		SubmittedBy: m.ActorID, Proxy: m.Proxy, ReceivedAt: ParseTime(received),
		ReceivedMethod: m.ReceivedMethod, CorrectionReason: strings.TrimSpace(m.CorrectionReason),
		CreatedAt: ParseTime(now), Values: values}
	if audit != nil {
		if _, err := tx.Exec(`UPDATE case_recipients SET status=?,responded_at=?,status_reason='',status_set_by=NULL,status_set_at=NULL,updated_at=? WHERE id=?`,
			model.RecipientAnswered, now, now, recipientID); err != nil {
			return model.FormSubmission{}, err
		}
		if err := startIncomingCaseTx(tx, recipientID); err != nil {
			return model.FormSubmission{}, err
		}
		if err := s.writeAudit(tx, audit(out)); err != nil {
			return model.FormSubmission{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return model.FormSubmission{}, err
	}
	return out, nil
}

func (s *Store) listFormSubmissions(where string, args ...any) ([]model.FormSubmission, error) {
	rows, err := s.db.Query(`SELECT f.id,f.case_recipient_id,f.version,COALESCE(f.submitted_by,0),
		COALESCE(u.name,''),f.proxy,f.received_at,f.received_method,f.correction_reason,f.legacy,COALESCE(f.created_at,'')
		FROM form_submissions f JOIN case_recipients r ON r.id=f.case_recipient_id
		LEFT JOIN users u ON u.id=f.submitted_by WHERE `+where+`
		ORDER BY f.case_recipient_id,f.version`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.FormSubmission
	index := map[int64]int{}
	for rows.Next() {
		var v model.FormSubmission
		var proxy, legacy int
		var received, created string
		if err := rows.Scan(&v.ID, &v.CaseRecipientID, &v.Version, &v.SubmittedBy, &v.SubmittedByName,
			&proxy, &received, &v.ReceivedMethod, &v.CorrectionReason, &legacy, &created); err != nil {
			return nil, err
		}
		v.Proxy, v.Legacy = proxy != 0, legacy != 0
		v.ReceivedAt, v.CreatedAt = ParseTime(received), ParseTime(created)
		v.Values = map[int64]string{}
		index[v.ID] = len(out)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	vrows, err := s.db.Query(`SELECT x.form_submission_id,x.question_id,x.value FROM form_submission_values x JOIN form_submissions f ON f.id=x.form_submission_id JOIN case_recipients r ON r.id=f.case_recipient_id WHERE `+where+` ORDER BY x.form_submission_id,x.question_id`, args...)
	if err != nil {
		return nil, err
	}
	defer vrows.Close()
	for vrows.Next() {
		var fid, qid int64
		var val string
		if err := vrows.Scan(&fid, &qid, &val); err != nil {
			return nil, err
		}
		if i, ok := index[fid]; ok {
			out[i].Values[qid] = val
		}
	}
	return out, vrows.Err()
}

func (s *Store) ListFormSubmissionsForCase(caseID int64) ([]model.FormSubmission, error) {
	return s.listFormSubmissions(`r.case_id=?`, caseID)
}
func (s *Store) ListFormSubmissionsForRecipient(recipientID int64) ([]model.FormSubmission, error) {
	return s.listFormSubmissions(`f.case_recipient_id=?`, recipientID)
}
func (s *Store) ListAllFormSubmissions(viewer ...int64) ([]model.FormSubmission, error) {
	where, args := visibleScope("r.case_id", viewer)
	return s.listFormSubmissions(where, args...)
}

// LatestFormValues is the latest submitted version's values, or nil
// when the row never submitted. The previous-edition reference reads
// this, not the cache, so "前回回答" is a version that exists.
func (s *Store) LatestFormValues(recipientID int64) (map[int64]string, error) {
	vs, err := s.ListFormSubmissionsForRecipient(recipientID)
	if err != nil || len(vs) == 0 {
		return nil, err
	}
	return vs[len(vs)-1].Values, nil
}

// --- Final external submission -------------------------------------------

// CreateFinalSubmission records one sending of an external incoming
// case's answer. File bytes are written by the web layer first, as
// with recipient submissions; on error the caller removes them.
func (s *Store) CreateFinalSubmission(caseID, recordedBy int64, submittedAt time.Time, method, docNumber, note string,
	files []model.FinalSubmissionFile, links []model.FinalSubmissionLink) (model.FinalSubmission, error) {
	return s.createFinalSubmission(caseID, recordedBy, submittedAt, method, docNumber, note, files, links, nil, nil)
}

// CreateFinalSubmissionAudited inserts the audit row audit composes
// from the fixed version in the same transaction.
func (s *Store) CreateFinalSubmissionAudited(caseID, recordedBy int64, submittedAt time.Time, method, docNumber, note string,
	files []model.FinalSubmissionFile, links []model.FinalSubmissionLink, audit func(model.FinalSubmission) AuditRecord) (model.FinalSubmission, error) {
	return s.createFinalSubmission(caseID, recordedBy, submittedAt, method, docNumber, note, files, links, nil, audit)
}

// CreateFinalSubmissionGuardedAudited also requires the latest
// final-submission version to still be expectedVersion, read in the
// transaction: a double click, or a colleague's record landing
// first, is a conflict instead of a duplicate version.
func (s *Store) CreateFinalSubmissionGuardedAudited(caseID, recordedBy int64, submittedAt time.Time, method, docNumber, note string,
	files []model.FinalSubmissionFile, links []model.FinalSubmissionLink, expectedVersion int, audit func(model.FinalSubmission) AuditRecord) (model.FinalSubmission, error) {
	return s.createFinalSubmission(caseID, recordedBy, submittedAt, method, docNumber, note, files, links, &expectedVersion, audit)
}

// LatestFinalSubmissionVersion is 0 when nothing was recorded yet.
func (s *Store) LatestFinalSubmissionVersion(caseID int64) (int, error) {
	var v int
	err := s.db.QueryRow(`SELECT COALESCE(MAX(version),0) FROM final_submissions WHERE case_id=?`, caseID).Scan(&v)
	return v, err
}
func (s *Store) createFinalSubmission(caseID, recordedBy int64, submittedAt time.Time, method, docNumber, note string,
	files []model.FinalSubmissionFile, links []model.FinalSubmissionLink, expected *int, audit func(model.FinalSubmission) AuditRecord) (model.FinalSubmission, error) {
	if len(files) == 0 && len(links) == 0 {
		return model.FinalSubmission{}, ErrEmptySubmission
	}
	if !model.ValidFinalMethod(method) || submittedAt.IsZero() {
		return model.FinalSubmission{}, errors.New("final submission needs a submitted date/time and method")
	}
	for _, f := range files {
		if f.IsHidden() || f.StorageName == "" {
			return model.FinalSubmission{}, errors.New("final submission file has no stored bytes")
		}
	}
	for i := range links {
		if links[i].IsHidden() {
			return model.FinalSubmission{}, errors.New("hidden external reference cannot be recorded again")
		}
		ref, err := model.NormalizeExternalFileReference(links[i].ExternalFileReference)
		if err != nil {
			return model.FinalSubmission{}, err
		}
		links[i].ExternalFileReference = ref
	}
	tx, err := s.db.Begin()
	if err != nil {
		return model.FinalSubmission{}, err
	}
	defer tx.Rollback()
	if err := ensureCaseWritable(tx, caseID); err != nil {
		return model.FinalSubmission{}, err
	}
	var kind, handoff, status string
	if err := tx.QueryRow(`SELECT kind,file_handoff,status FROM cases WHERE id=?`, caseID).Scan(&kind, &handoff, &status); err != nil {
		return model.FinalSubmission{}, err
	}
	if status == model.CaseCancelled {
		return model.FinalSubmission{}, ErrRecipientNotEditable
	}
	if kind != model.CaseKindExternalIncoming {
		return model.FinalSubmission{}, errors.New("final submission is for external incoming cases only")
	}
	if len(files) > 0 && handoff != model.FileHandoffUpload {
		return model.FinalSubmission{}, ErrFileBytesNotAllowed
	}
	var version int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(version),0)+1 FROM final_submissions WHERE case_id=?`, caseID).Scan(&version); err != nil {
		return model.FinalSubmission{}, err
	}
	if expected != nil && version-1 != *expected {
		return model.FinalSubmission{}, ErrStaleState
	}
	var by any
	if recordedBy > 0 {
		by = recordedBy
	}
	now := Now()
	res, err := tx.Exec(`INSERT INTO final_submissions (case_id,version,submitted_at,method,doc_number,note,recorded_by,created_at)
		VALUES (?,?,?,?,?,?,?,?)`, caseID, version, submittedAt.UTC().Format(time.RFC3339), method, docNumber, note, by, now)
	if err != nil {
		return model.FinalSubmission{}, err
	}
	id, _ := res.LastInsertId()
	for i := range files {
		r, err := tx.Exec(`INSERT INTO final_submission_files (final_submission_id,file_name,content_type,size,storage_name,sha256)
			VALUES (?,?,?,?,?,?)`, id, files[i].FileName, files[i].ContentType, files[i].Size, files[i].StorageName, files[i].SHA256)
		if err != nil {
			return model.FinalSubmission{}, err
		}
		files[i].ID, _ = r.LastInsertId()
		files[i].FinalSubmissionID = id
	}
	for i := range links {
		r, err := tx.Exec(`INSERT INTO final_submission_links (final_submission_id,location,label,route,document_number,file_name,size,sha256,note) VALUES (?,?,?,?,?,?,?,?,?)`,
			id, links[i].Location, links[i].Label, links[i].Route, links[i].DocumentNumber, links[i].FileName, links[i].Size, links[i].SHA256, links[i].Note)
		if err != nil {
			return model.FinalSubmission{}, err
		}
		links[i].ID, _ = r.LastInsertId()
		links[i].FinalSubmissionID = id
	}
	out := model.FinalSubmission{ID: id, CaseID: caseID, Version: version, SubmittedAt: submittedAt,
		Method: method, DocNumber: docNumber, Note: note, RecordedBy: recordedBy,
		CreatedAt: ParseTime(now), Files: files, Links: links}
	if audit != nil {
		if err := s.writeAudit(tx, audit(out)); err != nil {
			return model.FinalSubmission{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return model.FinalSubmission{}, err
	}
	return out, nil
}

func maskHiddenFinalFile(f *model.FinalSubmissionFile) {
	if f.IsHidden() {
		f.FileName, f.ContentType, f.StorageName, f.SHA256 = "", "", "", ""
		f.Size = 0
	}
}

// ListFinalSubmissions returns a case's final-submission versions,
// hidden files masked to tombstones. Contents are the consolidating
// unit's; callers must not show files, links or the note to anyone
// else (see model.FinalSubmission).
func (s *Store) ListFinalSubmissions(caseID int64) ([]model.FinalSubmission, error) {
	return s.listFinalSubmissions(`v.case_id=?`, caseID)
}
func (s *Store) ListAllFinalSubmissions(viewer ...int64) ([]model.FinalSubmission, error) {
	where, args := visibleScope("v.case_id", viewer)
	return s.listFinalSubmissions(where, args...)
}

func (s *Store) listFinalSubmissions(where string, args ...any) ([]model.FinalSubmission, error) {
	rows, err := s.db.Query(`SELECT v.id,v.case_id,v.version,v.submitted_at,v.method,v.doc_number,v.note,
		COALESCE(v.recorded_by,0),COALESCE(u.name,''),v.created_at
		FROM final_submissions v LEFT JOIN users u ON u.id=v.recorded_by
		WHERE `+where+` ORDER BY v.case_id,v.version`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.FinalSubmission
	index := map[int64]int{}
	for rows.Next() {
		var v model.FinalSubmission
		var submitted, created string
		if err := rows.Scan(&v.ID, &v.CaseID, &v.Version, &submitted, &v.Method, &v.DocNumber, &v.Note,
			&v.RecordedBy, &v.RecordedByName, &created); err != nil {
			return nil, err
		}
		v.SubmittedAt, v.CreatedAt = ParseTime(submitted), ParseTime(created)
		index[v.ID] = len(out)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	frows, err := s.db.Query(`SELECT f.id,f.final_submission_id,f.file_name,f.content_type,f.size,f.storage_name,f.sha256, `+
		hidingSelect("f")+` FROM final_submission_files f JOIN final_submissions v ON v.id=f.final_submission_id LEFT JOIN users hu ON hu.id=f.hidden_by WHERE `+where+` ORDER BY f.id`, args...)
	if err != nil {
		return nil, err
	}
	defer frows.Close()
	for frows.Next() {
		var f model.FinalSubmissionFile
		var hs hidingScan
		if err := frows.Scan(&f.ID, &f.FinalSubmissionID, &f.FileName, &f.ContentType, &f.Size, &f.StorageName, &f.SHA256,
			&hs.hidden, &f.HiddenBy, &f.HiddenReasonCategory, &hs.purged, &f.HiddenByName); err != nil {
			return nil, err
		}
		hs.apply(&f.AccidentHiding)
		maskHiddenFinalFile(&f)
		if i, ok := index[f.FinalSubmissionID]; ok {
			f.CaseID, f.Version = out[i].CaseID, out[i].Version
			out[i].Files = append(out[i].Files, f)
		}
	}
	if err := frows.Err(); err != nil {
		return nil, err
	}
	lrows, err := s.db.Query(`SELECT l.id,l.final_submission_id,l.route,l.document_number,l.location,l.label,l.file_name,l.size,l.sha256,l.note, `+hidingSelect("l")+` FROM final_submission_links l JOIN final_submissions v ON v.id=l.final_submission_id LEFT JOIN users hu ON hu.id=l.hidden_by WHERE `+where+` ORDER BY l.id`, args...)
	if err != nil {
		return nil, err
	}
	defer lrows.Close()
	for lrows.Next() {
		var l model.FinalSubmissionLink
		var hs hidingScan
		if err := lrows.Scan(&l.ID, &l.FinalSubmissionID, &l.Route, &l.DocumentNumber, &l.Location, &l.Label, &l.FileName, &l.Size, &l.SHA256, &l.Note,
			&hs.hidden, &l.HiddenBy, &l.HiddenReasonCategory, &hs.purged, &l.HiddenByName); err != nil {
			return nil, err
		}
		hs.apply(&l.AccidentHiding)
		maskHiddenReference(&l.ExternalFileReference, l.AccidentHiding)
		if i, ok := index[l.FinalSubmissionID]; ok {
			out[i].Links = append(out[i].Links, l)
		}
	}
	return out, lrows.Err()
}

func (s *Store) GetFinalSubmissionFile(id int64) (model.FinalSubmissionFile, error) {
	var f model.FinalSubmissionFile
	var hs hidingScan
	err := s.db.QueryRow(`SELECT f.id,f.final_submission_id,f.file_name,f.content_type,f.size,f.storage_name,f.sha256,
		v.case_id,v.version, `+hidingSelect("f")+`
		FROM final_submission_files f JOIN final_submissions v ON v.id=f.final_submission_id
		LEFT JOIN users hu ON hu.id=f.hidden_by WHERE f.id=?`, id).
		Scan(&f.ID, &f.FinalSubmissionID, &f.FileName, &f.ContentType, &f.Size, &f.StorageName, &f.SHA256,
			&f.CaseID, &f.Version, &hs.hidden, &f.HiddenBy, &f.HiddenReasonCategory, &hs.purged, &f.HiddenByName)
	hs.apply(&f.AccidentHiding)
	maskHiddenFinalFile(&f)
	return f, err
}

// --- Per-recipient exception deadline ------------------------------------

// SetRecipientDeadlineOverride records (or, with date "", clears)
// one row's exception deadline. A set needs a reason; the audit
// entry is the caller's, as elsewhere.
func (s *Store) SetRecipientDeadlineOverride(recipientID, actorID int64, date, clock, reason string) error {
	if err := s.ensureRecipientWritable(recipientID); err != nil {
		return err
	}
	if date == "" {
		_, err := s.db.Exec(`UPDATE case_recipients SET deadline_override='',deadline_override_time='',
			deadline_override_reason='',deadline_override_set_by=NULL,deadline_override_set_at=NULL,updated_at=?
			WHERE id=?`, Now(), recipientID)
		return err
	}
	if !model.ValidDate(date) || !model.ValidClock(clock) || strings.TrimSpace(reason) == "" {
		return errors.New("exception deadline needs a valid date and a reason")
	}
	var by any
	if actorID > 0 {
		by = actorID
	}
	_, err := s.db.Exec(`UPDATE case_recipients SET deadline_override=?,deadline_override_time=?,
		deadline_override_reason=?,deadline_override_set_by=?,deadline_override_set_at=?,updated_at=?
		WHERE id=?`, date, clock, strings.TrimSpace(reason), by, Now(), Now(), recipientID)
	return err
}

// --- Audit-log filtering ---------------------------------------------------

// AuditFilter narrows the admin audit log. From/To are inclusive
// RFC3339 bounds the web layer derives from Japanese dates; CaseID
// matches case-entity rows only (a UID is resolved to an ID before
// this, without joining the case — no title ever enters the query).
type AuditFilter struct {
	From, To     string
	ActorID      int64
	CaseID       int64
	Action       string
	ViewerOrgID  int64
	ViewerUserID int64
}

func (f AuditFilter) where() (string, []any) {
	q := ` WHERE 1=1`
	var args []any
	if f.ViewerUserID > 0 {
		q += ` AND (a.entity_type <> 'case' OR COALESCE(a.entity_id,0)=0 OR EXISTS (SELECT 1 FROM cases c WHERE c.id=a.entity_id AND ` + visibleCaseCondition + `))`
		args = append(args, f.ViewerOrgID, f.ViewerOrgID, f.ViewerUserID)
	}
	if f.From != "" {
		q += ` AND a.created_at >= ?`
		args = append(args, f.From)
	}
	if f.To != "" {
		q += ` AND a.created_at < ?`
		args = append(args, f.To)
	}
	if f.ActorID > 0 {
		q += ` AND a.actor_user_id = ?`
		args = append(args, f.ActorID)
	}
	if f.CaseID > 0 {
		q += ` AND a.entity_type = 'case' AND a.entity_id = ?`
		args = append(args, f.CaseID)
	}
	if f.Action != "" {
		q += ` AND a.action = ?`
		args = append(args, f.Action)
	}
	return q, args
}

// ListAuditFiltered returns one page (newest first) and the total.
// Limit <= 0 means every matching row (the CSV).
func (s *Store) ListAuditFiltered(f AuditFilter, limit, offset int) ([]model.AuditEntry, int, error) {
	where, args := f.where()
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM audit_log a`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	q := auditSelect + where + ` ORDER BY a.id DESC`
	if limit > 0 {
		q += fmt.Sprintf(` LIMIT %d OFFSET %d`, limit, offset)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, 0, err
	}
	out, err := scanAuditRows(rows)
	return out, total, err
}

// ListAuditActions is the distinct action list for the filter select.
func (s *Store) ListAuditActions(viewer ...int64) ([]string, error) {
	where, args := "", []any(nil)
	if len(viewer) == 2 && viewer[1] > 0 {
		where = ` WHERE (a.entity_type <> 'case' OR COALESCE(a.entity_id,0)=0 OR EXISTS (SELECT 1 FROM cases c WHERE c.id=a.entity_id AND ` + visibleCaseCondition + `))`
		args = []any{viewer[0], viewer[0], viewer[1]}
	}
	rows, err := s.db.Query(`SELECT DISTINCT action FROM audit_log a`+where+` ORDER BY action`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CaseIDByUID resolves SHK-000123 / SHK-P42-000123 / a bare ID to a
// case ID that exists, or 0. It returns the ID alone: the audit
// screen must not learn a title from a UID.
func (s *Store) CaseIDByUID(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	tail := raw
	if i := strings.LastIndex(raw, "-"); i >= 0 {
		tail = raw[i+1:]
	}
	if tail == "" {
		return 0, nil
	}
	for _, r := range tail {
		if r < '0' || r > '9' {
			return 0, nil
		}
	}
	var id int64
	if _, err := fmt.Sscanf(tail, "%d", &id); err != nil || id <= 0 {
		return 0, nil
	}
	// Only the fields the UID is derived from — never the title.
	var c model.Case
	var periodic int
	err := s.db.QueryRow(`SELECT id,COALESCE(previous_case_id,0),COALESCE(series_id,0),is_periodic,COALESCE(cadence,'') FROM cases WHERE id=?`, id).
		Scan(&c.ID, &c.PreviousCaseID, &c.SeriesID, &periodic, &c.Cadence)
	if err != nil {
		return 0, nil // no such case
	}
	c.IsPeriodic = periodic != 0
	if raw != tail && !strings.EqualFold(raw, c.UID()) {
		return 0, nil
	}
	return id, nil
}

// CaseIDByUIDVisible resolves only inside current visibility.
func (s *Store) CaseIDByUIDVisible(raw string, orgID, userID int64) (int64, error) {
	id, err := s.CaseIDByUID(raw)
	if err != nil || id == 0 {
		return 0, err
	}
	ok, err := s.CaseVisibleTo(id, orgID, userID)
	if err != nil || !ok {
		return 0, err
	}
	return id, nil
}
