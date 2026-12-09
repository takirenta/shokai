package web

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"shokai/internal/model"
	"shokai/internal/store"
)

// File attachments (requirement C-05; architecture doc §2.3, §5.3).
//
// Permission rules:
//   - Upload is a write: the user's organization must be involved
//     in the case (sender or recipient — watcher-only access is not
//     enough, same rule as comments) and the role must be 管理者／
//     発照会担当／回答者 (閲覧者 cannot upload).
//   - Download is a read: anyone who can see the case (U-03,
//     including watchers) may download. Every download is written
//     to the audit log (architecture doc §5.1 lists 添付の登録・
//     ダウンロード as audit targets).
//   - Delete: the uploader themselves, or a 管理者 of an involved
//     organization. Deletion is logical (the metadata row and the
//     file stay; the attachment stops being listed/served) and is
//     audit-logged.
//
// File-type policy (architecture doc §5.3: allowlist, checked on
// content as well as name):
//   - The extension must be on the allowlist below (office
//     documents, PDF, plain text/CSV, basic raster images).
//     Executables, scripts and SVG (scriptable) are not allowed.
//   - The leading bytes are checked too: PE (MZ), ELF and Mach-O
//     magics and a "#!" shebang are rejected whatever the name says.
//   - Downloads are always served as Content-Disposition:
//     attachment with the original filename, the content type
//     sniffed at upload time, and X-Content-Type-Options: nosniff,
//     so a stored file is never rendered inline by the browser.

// maxAttachmentSize is the per-file upload limit: 20 MB. Inquiry
// attachments are request letters and reference documents; at
// phase-1 LAN scale 20 MB covers scanned PDFs while keeping the
// data directory (and its backups) small.
const maxAttachmentSize = 20 << 20 // 20 MB

var attachmentAllowedExts = map[string]bool{
	".pdf":  true,
	".doc":  true,
	".docx": true,
	".xls":  true,
	".xlsx": true,
	".ppt":  true,
	".pptx": true,
	".odt":  true,
	".ods":  true,
	".odp":  true,
	".txt":  true,
	".csv":  true,
	".png":  true,
	".jpg":  true,
	".jpeg": true,
	".gif":  true,
}

// attachmentView is one row of the detail page's attachment list.
type attachmentView struct {
	model.Attachment
	CanDelete bool
}

// hasDangerousMagic reports whether the leading bytes identify an
// executable format or a script, whatever the filename claims.
func hasDangerousMagic(head []byte) bool {
	switch {
	case len(head) >= 2 && head[0] == 'M' && head[1] == 'Z': // PE / DOS executable
		return true
	case len(head) >= 4 && head[0] == 0x7f && head[1] == 'E' && head[2] == 'L' && head[3] == 'F': // ELF
		return true
	case len(head) >= 4 && (head[0] == 0xfe && head[1] == 0xed && head[2] == 0xfa) || // Mach-O
		len(head) >= 4 && (head[0] == 0xcf && head[1] == 0xfa && head[2] == 0xed && head[3] == 0xfe) ||
		len(head) >= 4 && (head[0] == 0xca && head[1] == 0xfe && head[2] == 0xba && head[3] == 0xbe):
		return true
	case len(head) >= 2 && head[0] == '#' && head[1] == '!': // script shebang
		return true
	}
	return false
}

// uploadAttachment handles POST /cases/{id}/attachments
// (multipart/form-data, file field "file").
func (srv *Server) uploadAttachment(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleSender, model.RoleResponder) {
		return
	}
	caseID, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	user := currentUser(r)
	// Upload is a write: the user's organization must be involved.
	if _, err := srv.store.GetCaseInvolved(caseID, user.OrgID); err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		fail(w, http.StatusBadRequest, "ファイルが選択されていません")
		return
	}
	defer file.Close()
	if header.Size > maxAttachmentSize {
		fail(w, http.StatusBadRequest, "ファイルサイズが上限（20MB）を超えています")
		return
	}
	fileName := filepath.Base(strings.TrimSpace(header.Filename))
	if fileName == "" || fileName == "." {
		fail(w, http.StatusBadRequest, "ファイル名が不正です")
		return
	}
	if !attachmentAllowedExts[strings.ToLower(filepath.Ext(fileName))] {
		fail(w, http.StatusBadRequest, "このファイル形式は添付できません（PDF、Office文書、テキスト、画像のみ）")
		return
	}

	// Sniff the leading bytes before anything reaches disk: the
	// content check (magic) plus the content type we record.
	head := make([]byte, 512)
	n, err := io.ReadFull(file, head)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		fail(w, http.StatusInternalServerError, "ファイルの読み取りに失敗しました")
		return
	}
	head = head[:n]
	if hasDangerousMagic(head) {
		fail(w, http.StatusBadRequest, "実行形式またはスクリプトと思われるファイルは添付できません")
		return
	}
	contentType := http.DetectContentType(head)

	storageName, err := store.NewStorageName()
	if err != nil {
		fail(w, http.StatusInternalServerError, "保存名の生成に失敗しました")
		return
	}
	path := srv.store.AttachmentFilePath(caseID, storageName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		fail(w, http.StatusInternalServerError, "保存先の作成に失敗しました")
		return
	}
	// Write the file outside any DB transaction (architecture doc
	// §2.1), counting bytes so an over-limit stream is cut off even
	// if the multipart header understated the size.
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		fail(w, http.StatusInternalServerError, "ファイルの保存に失敗しました")
		return
	}
	written, err := out.Write(head)
	if err == nil {
		var copied int64
		copied, err = io.Copy(out, io.LimitReader(file, maxAttachmentSize-int64(len(head))+1))
		written += int(copied)
	}
	closeErr := out.Close()
	if err != nil || closeErr != nil {
		_ = os.Remove(path)
		fail(w, http.StatusInternalServerError, "ファイルの保存に失敗しました")
		return
	}
	if int64(written) > maxAttachmentSize {
		_ = os.Remove(path)
		fail(w, http.StatusBadRequest, "ファイルサイズが上限（20MB）を超えています")
		return
	}

	attID, err := srv.store.CreateAttachment(model.Attachment{
		CaseID:      caseID,
		FileName:    fileName,
		ContentType: contentType,
		Size:        int64(written),
		StorageName: storageName,
		UploadedBy:  user.ID,
	})
	if err != nil {
		_ = os.Remove(path)
		fail(w, http.StatusInternalServerError, "添付の登録に失敗しました")
		return
	}
	_ = attID
	_ = srv.store.Audit(user.ID, "attachment.upload", "case", caseID,
		fmt.Sprintf("添付ファイル「%s」を追加", fileName))
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
}

// downloadAttachment handles GET /cases/{id}/attachments/{aid}/download.
// The file is addressed by its metadata row, never by a
// client-supplied path, and visibility (U-03) is checked before the
// file is opened.
func (srv *Server) downloadAttachment(w http.ResponseWriter, r *http.Request) {
	caseID, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	attID, err := pathID(r, "aid")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な添付IDです")
		return
	}
	user := currentUser(r)
	if _, err := srv.store.GetCaseVisible(caseID, user.OrgID, user.ID); err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	att, err := srv.store.GetAttachment(attID)
	if err != nil || att.CaseID != caseID || !att.DeletedAt.IsZero() {
		fail(w, http.StatusNotFound, "添付ファイルが見つかりません")
		return
	}
	f, err := os.Open(srv.store.AttachmentFilePath(caseID, att.StorageName))
	if err != nil {
		fail(w, http.StatusNotFound, "添付ファイルが見つかりません")
		return
	}
	defer f.Close()

	contentType := att.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	// Always an attachment download under the original filename
	// (RFC 5987 encoding for non-ASCII names), never inline
	// rendering; nosniff keeps the browser from second-guessing.
	w.Header().Set("Content-Disposition",
		`attachment; filename="attachment"; filename*=UTF-8''`+url.PathEscape(att.FileName))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if att.Size > 0 {
		w.Header().Set("Content-Length", fmt.Sprint(att.Size))
	}
	_ = srv.store.Audit(user.ID, "attachment.download", "case", caseID,
		fmt.Sprintf("添付ファイル「%s」をダウンロード", att.FileName))
	_, _ = io.Copy(w, f)
}

// deleteAttachment handles POST /cases/{id}/attachments/{aid}/delete:
// the uploader themselves, or a 管理者 of an involved organization.
// The deletion is logical and audit-logged.
func (srv *Server) deleteAttachment(w http.ResponseWriter, r *http.Request) {
	caseID, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	attID, err := pathID(r, "aid")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な添付IDです")
		return
	}
	user := currentUser(r)
	if _, err := srv.store.GetCaseInvolved(caseID, user.OrgID); err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	att, err := srv.store.GetAttachment(attID)
	if err != nil || att.CaseID != caseID || !att.DeletedAt.IsZero() {
		fail(w, http.StatusNotFound, "添付ファイルが見つかりません")
		return
	}
	if att.UploadedBy != user.ID && !hasRole(user, model.RoleAdmin) {
		fail(w, http.StatusForbidden, "この添付ファイルを削除する権限がありません")
		return
	}
	if err := srv.store.DeleteAttachment(attID); err != nil {
		fail(w, http.StatusInternalServerError, "添付の削除に失敗しました")
		return
	}
	_ = srv.store.Audit(user.ID, "attachment.delete", "case", caseID,
		fmt.Sprintf("添付ファイル「%s」を削除", att.FileName))
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
}
