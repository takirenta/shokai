package store

import (
	"crypto/rand"
	"errors"
	"fmt"
	"strings"

	"shokai/internal/model"
)

// Attachment metadata (requirement C-05). External rows hold no
// bytes; uploaded bytes live
// on disk — see AttachmentFilePath in store.go — and the file write
// happens outside any DB transaction (architecture doc §2.1: slow
// work stays out of write transactions). The web layer therefore
// writes the file first and calls CreateAttachment second, removing
// the file again if this insert fails.

// NewStorageName returns a random UUID (v4) used as an attachment's
// on-disk name.
func NewStorageName() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10xx
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// The replaced row's name joins only while that row is live, so a
// deleted attachment never comes back through its replacement.
const attachmentSelect = `
SELECT a.id, a.case_id, a.file_name, a.content_type, a.size, a.storage_name, a.sha256,
       COALESCE(a.uploaded_by, 0), a.created_at, COALESCE(a.deleted_at, ''),
       COALESCE(u.name, ''), a.kind, a.template_state, a.superseded_reason,
       COALESCE(a.replaces_attachment_id, 0), COALESCE(old.file_name, ''), a.route, a.document_number, a.location, a.note, a.label
FROM attachments a
LEFT JOIN users u ON u.id = a.uploaded_by
LEFT JOIN attachments old ON old.id = a.replaces_attachment_id AND old.deleted_at IS NULL`

func scanAttachment(row interface{ Scan(...any) error }) (model.Attachment, error) {
	var a model.Attachment
	var created, deleted string
	err := row.Scan(&a.ID, &a.CaseID, &a.FileName, &a.ContentType, &a.Size, &a.StorageName, &a.SHA256,
		&a.UploadedBy, &created, &deleted, &a.UploaderName, &a.Kind, &a.TemplateState,
		&a.SupersededReason, &a.ReplacesAttachmentID, &a.ReplacesFileName, &a.Route, &a.DocumentNumber, &a.Location, &a.Note, &a.Label)
	a.CreatedAt = ParseTime(created)
	a.DeletedAt = ParseTime(deleted)
	return a, err
}

// normalizeAttachment keeps kind and state coherent whatever the
// caller handed in: no kind is a reference, a template with no
// state is current, and only an old template carries a superseded
// reason.
func normalizeAttachment(a *model.Attachment) {
	if !model.ValidAttachmentKind(a.Kind) {
		a.Kind = model.AttachmentReference
	}
	if a.Kind != model.AttachmentTemplate {
		a.TemplateState, a.SupersededReason, a.ReplacesAttachmentID = "", "", 0
		return
	}
	if a.TemplateState != model.TemplateOld {
		a.TemplateState, a.SupersededReason = model.TemplateCurrent, ""
	}
}

func insertAttachment(q querier, a model.Attachment) (int64, error) {
	normalizeAttachment(&a)
	if a.StorageName == "" || a.Route != "" {
		// External template/original/reference: metadata only. A
		// row cannot claim both Shokai bytes and an external route.
		if a.StorageName != "" {
			return 0, errors.New("attachment cannot be both stored and external")
		}
		ref, err := model.NormalizeExternalFileReference(a.Reference())
		if err != nil {
			return 0, err
		}
		a.Route, a.DocumentNumber, a.Location, a.Note, a.Label = ref.Route, ref.DocumentNumber, ref.Location, ref.Note, ref.Label
		a.FileName, a.Size, a.SHA256, a.ContentType = ref.FileName, ref.Size, ref.SHA256, ""
	}
	var uploader, replaces any
	if a.UploadedBy > 0 {
		uploader = a.UploadedBy
	}
	if a.ReplacesAttachmentID > 0 {
		replaces = a.ReplacesAttachmentID
	}
	// SHA256 is stored as the caller computed it over the bytes it
	// wrote (0023), folded to the lower case every comparison uses.
	// "" stays "": only rows whose bytes this binary did not see
	// registered may carry it, and nothing here invents a hash.
	res, err := q.Exec(`INSERT INTO attachments (case_id, file_name, content_type, size, storage_name, sha256, uploaded_by,
		kind, template_state, superseded_reason, replaces_attachment_id, route, document_number, location, note, label)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.CaseID, a.FileName, a.ContentType, a.Size, a.StorageName, strings.ToLower(strings.TrimSpace(a.SHA256)), uploader,
		a.Kind, a.TemplateState, a.SupersededReason, replaces, a.Route, a.DocumentNumber, a.Location, a.Note, a.Label)
	if err != nil {
		return 0, fmt.Errorf("insert attachment: %w", err)
	}
	return res.LastInsertId()
}

// CreateAttachment inserts one attachment metadata row and returns
// its ID.
func (s *Store) CreateAttachment(a model.Attachment) (int64, error) {
	if err := s.ensureCaseWritable(a.CaseID); err != nil {
		return 0, err
	}
	return insertAttachment(s.db, a)
}

// ErrTemplateNotCurrent: the row a replacement named is not a live
// current template of the case (already old, deleted, another
// case, or not a template). Nothing is registered.
var ErrTemplateNotCurrent = errors.New("replaced attachment is not a live current template")

// CreateTemplateReplacement registers a new current template and
// marks the current template it replaces old, with the reason, in
// one transaction — the case never shows both as current, and never
// neither. The old row is re-read inside the transaction.
func (s *Store) CreateTemplateReplacement(a model.Attachment, replacesID int64, reason string) (int64, model.Attachment, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, model.Attachment{}, err
	}
	defer tx.Rollback()
	if err := ensureCaseWritable(tx, a.CaseID); err != nil {
		return 0, model.Attachment{}, err
	}
	old, err := scanAttachment(tx.QueryRow(attachmentSelect+` WHERE a.id = ?`, replacesID))
	if err != nil || old.CaseID != a.CaseID || !old.IsCurrentTemplate() {
		return 0, model.Attachment{}, ErrTemplateNotCurrent
	}
	a.Kind, a.TemplateState, a.ReplacesAttachmentID = model.AttachmentTemplate, model.TemplateCurrent, replacesID
	id, err := insertAttachment(tx, a)
	if err != nil {
		return 0, model.Attachment{}, err
	}
	if _, err := tx.Exec(`UPDATE attachments SET template_state = ?, superseded_reason = ? WHERE id = ?`,
		model.TemplateOld, reason, replacesID); err != nil {
		return 0, model.Attachment{}, err
	}
	if err := tx.Commit(); err != nil {
		return 0, model.Attachment{}, err
	}
	return id, old, nil
}

// ClassifyAttachment sets a live attachment's kind and, for a
// template, its current/old state and superseded reason. It reports
// whether a live row matched; authority and the reason rules are
// the web layer's. The replaces link is left as history.
func (s *Store) ClassifyAttachment(id int64, kind, state, reason string) (bool, error) {
	if err := s.ensureAttachmentWritable(id); err != nil {
		return false, err
	}
	a := model.Attachment{Kind: kind, TemplateState: state, SupersededReason: reason}
	normalizeAttachment(&a)
	res, err := s.db.Exec(`UPDATE attachments SET kind = ?, template_state = ?, superseded_reason = ?
		WHERE id = ? AND deleted_at IS NULL`, a.Kind, a.TemplateState, a.SupersededReason, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ListCurrentTemplates returns a case's live current templates,
// oldest first. This is the hook a later next-edition carry-over
// reads: current templates only, never old, deleted, original or
// reference rows, and the caller decides what copying the bytes
// into the new case means.
func (s *Store) ListCurrentTemplates(caseID int64) ([]model.Attachment, error) {
	return listCurrentTemplatesQ(s.db, caseID)
}

func listCurrentTemplatesQ(q querier, caseID int64) ([]model.Attachment, error) {
	rows, err := q.Query(attachmentSelect+`
		WHERE a.case_id = ? AND a.deleted_at IS NULL
		  AND a.kind = 'template' AND a.template_state = 'current'
		ORDER BY a.id ASC`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Attachment
	for rows.Next() {
		a, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListAttachments returns a case's live (not logically deleted)
// attachments, oldest first — the case detail page's list.
func (s *Store) ListAttachments(caseID int64) ([]model.Attachment, error) {
	return s.listAttachments(caseID, false)
}

// ListAttachmentsAll returns a case's attachments including
// logically deleted ones (the exports carry the deletion state so
// it can propagate, requirements §9).
func (s *Store) ListAttachmentsAll(caseID int64) ([]model.Attachment, error) {
	return s.listAttachments(caseID, true)
}

func (s *Store) listAttachments(caseID int64, includeDeleted bool) ([]model.Attachment, error) {
	q := attachmentSelect + ` WHERE a.case_id = ?`
	if !includeDeleted {
		q += ` AND a.deleted_at IS NULL`
	}
	// Current templates first, then originals and references, old
	// templates last: the file to fill in is never below the file
	// not to use.
	q += ` ORDER BY CASE
		WHEN a.kind = 'template' AND a.template_state = 'current' THEN 0
		WHEN a.kind = 'original' THEN 1
		WHEN a.kind = 'reference' THEN 2
		ELSE 3 END, a.id ASC`
	rows, err := s.db.Query(q, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Attachment
	for rows.Next() {
		a, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListAllAttachments returns every attachment row in the database,
// including logically deleted ones — the full-data export filters
// by case visibility itself.
func (s *Store) ListAllAttachments(viewer ...int64) ([]model.Attachment, error) {
	where, args := visibleScope("a.case_id", viewer)
	rows, err := s.db.Query(attachmentSelect+` WHERE `+where+` ORDER BY a.id ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Attachment
	for rows.Next() {
		a, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetAttachment returns one attachment row, including logically
// deleted ones; callers check DeletedAt themselves so a deleted
// attachment can be answered with the same 404 as a missing one.
func (s *Store) GetAttachment(id int64) (model.Attachment, error) {
	return scanAttachment(s.db.QueryRow(attachmentSelect+` WHERE a.id = ?`, id))
}

// DeleteAttachment logically deletes an attachment (deleted_at).
// The metadata row and the file bytes stay in place (requirements
// §5.1: no physical deletion); the attachment simply stops being
// listed or served, and the deletion is recorded in the audit log
// by the caller.
func (s *Store) DeleteAttachment(id int64) error {
	if err := s.ensureAttachmentWritable(id); err != nil {
		return err
	}
	_, err := s.db.Exec(`UPDATE attachments SET deleted_at = ? WHERE id = ? AND deleted_at IS NULL`,
		Now(), id)
	return err
}

// CreateAttachments registers a set in one transaction: all rows or none.
func (s *Store) CreateAttachments(atts []model.Attachment) ([]int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, a := range atts {
		if err := ensureCaseWritable(tx, a.CaseID); err != nil {
			return nil, err
		}
	}
	var ids []int64
	for _, a := range atts {
		id, err := insertAttachment(tx, a)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, tx.Commit()
}
