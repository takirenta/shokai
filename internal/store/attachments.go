package store

import (
	"crypto/rand"
	"fmt"

	"shokai/internal/model"
)

// Attachment metadata (requirement C-05). The bytes themselves live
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

const attachmentSelect = `
SELECT a.id, a.case_id, a.file_name, a.content_type, a.size, a.storage_name,
       COALESCE(a.uploaded_by, 0), a.created_at, COALESCE(a.deleted_at, ''),
       COALESCE(u.name, '')
FROM attachments a
LEFT JOIN users u ON u.id = a.uploaded_by`

func scanAttachment(row interface{ Scan(...any) error }) (model.Attachment, error) {
	var a model.Attachment
	var created, deleted string
	err := row.Scan(&a.ID, &a.CaseID, &a.FileName, &a.ContentType, &a.Size, &a.StorageName,
		&a.UploadedBy, &created, &deleted, &a.UploaderName)
	a.CreatedAt = ParseTime(created)
	a.DeletedAt = ParseTime(deleted)
	return a, err
}

// CreateAttachment inserts one attachment metadata row and returns
// its ID.
func (s *Store) CreateAttachment(a model.Attachment) (int64, error) {
	var uploader any
	if a.UploadedBy > 0 {
		uploader = a.UploadedBy
	}
	res, err := s.db.Exec(`INSERT INTO attachments (case_id, file_name, content_type, size, storage_name, uploaded_by)
		VALUES (?, ?, ?, ?, ?, ?)`,
		a.CaseID, a.FileName, a.ContentType, a.Size, a.StorageName, uploader)
	if err != nil {
		return 0, fmt.Errorf("insert attachment: %w", err)
	}
	return res.LastInsertId()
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
	q += ` ORDER BY a.id ASC`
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
func (s *Store) ListAllAttachments() ([]model.Attachment, error) {
	rows, err := s.db.Query(attachmentSelect + ` ORDER BY a.id ASC`)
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
	_, err := s.db.Exec(`UPDATE attachments SET deleted_at = ? WHERE id = ? AND deleted_at IS NULL`,
		Now(), id)
	return err
}
