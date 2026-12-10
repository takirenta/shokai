package web

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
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

type savedUpload struct {
	FileName, ContentType, StorageName, SHA256, Path string
	Size                                             int64
}

// maxUploadFilesPerRequest bounds one multi-file request (template
// files at case creation, and one submission version) alike.
const maxUploadFilesPerRequest = 10

// uploadedFileName checks the declared size and the filename part of
// the shared upload policy (see saveUploadedFile) and returns the
// bare filename that will be stored.
func uploadedFileName(header *multipart.FileHeader) (string, error) {
	if header.Size > maxAttachmentSize {
		return "", errors.New("ファイルサイズが上限（20MB）を超えています")
	}
	name := strings.ReplaceAll(strings.TrimSpace(header.Filename), "\\", "/")
	fileName := filepath.Base(name)
	if fileName == "" || fileName == "." || fileName == "/" {
		return "", errors.New("ファイル名が不正です")
	}
	if !attachmentAllowedExts[strings.ToLower(filepath.Ext(fileName))] {
		return "", errors.New("このファイル形式は登録できません（PDF、Office文書、テキスト、画像のみ）")
	}
	return fileName, nil
}

// readUploadHead reads the leading bytes used for the
// dangerous-magic check and content-type sniffing.
func readUploadHead(file io.Reader) ([]byte, error) {
	head := make([]byte, 512)
	n, err := io.ReadFull(file, head)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, errors.New("ファイルの読み取りに失敗しました")
	}
	head = head[:n]
	if hasDangerousMagic(head) {
		return nil, errors.New("実行形式またはスクリプトと思われるファイルは登録できません")
	}
	return head, nil
}

// validateUploadedFile runs the whole upload policy that does not
// need a destination — size, filename, extension allowlist and the
// dangerous-magic check on the actual leading bytes — without
// writing anything. Case creation uses it to reject a bad template
// file before the case (or any file) exists; saveUploadedFile
// re-checks everything when it writes, so this is an early gate,
// not a substitute.
func validateUploadedFile(header *multipart.FileHeader) error {
	if _, err := uploadedFileName(header); err != nil {
		return err
	}
	file, err := header.Open()
	if err != nil {
		return errors.New("ファイルの読み取りに失敗しました")
	}
	defer file.Close()
	_, err = readUploadHead(file)
	return err
}

// presentUploads drops the empty parts a browser sends for an
// untouched file input.
func presentUploads(headers []*multipart.FileHeader) []*multipart.FileHeader {
	var out []*multipart.FileHeader
	for _, h := range headers {
		if h.Filename != "" {
			out = append(out, h)
		}
	}
	return out
}

// saveUploadedFile applies the one upload policy shared by case-level
// attachments and recipient submissions: extension allowlist,
// dangerous-magic check, 20 MB per file, server-generated storage
// name, and a SHA-256 of the bytes actually written.
func (srv *Server) saveUploadedFile(caseID int64, header *multipart.FileHeader) (savedUpload, error) {
	fileName, err := uploadedFileName(header)
	if err != nil {
		return savedUpload{}, err
	}
	file, err := header.Open()
	if err != nil {
		return savedUpload{}, errors.New("ファイルの読み取りに失敗しました")
	}
	defer file.Close()
	head, err := readUploadHead(file)
	if err != nil {
		return savedUpload{}, err
	}
	storageName, err := store.NewStorageName()
	if err != nil {
		return savedUpload{}, errors.New("保存名の生成に失敗しました")
	}
	path := srv.store.AttachmentFilePath(caseID, storageName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return savedUpload{}, errors.New("保存先の作成に失敗しました")
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return savedUpload{}, errors.New("ファイルの保存に失敗しました")
	}
	h := sha256.New()
	w := io.MultiWriter(out, h)
	written, err := w.Write(head)
	if err == nil {
		var copied int64
		copied, err = io.Copy(w, io.LimitReader(file, maxAttachmentSize-int64(len(head))+1))
		written += int(copied)
	}
	closeErr := out.Close()
	if err != nil || closeErr != nil {
		_ = os.Remove(path)
		return savedUpload{}, errors.New("ファイルの保存に失敗しました")
	}
	if int64(written) > maxAttachmentSize {
		_ = os.Remove(path)
		return savedUpload{}, errors.New("ファイルサイズが上限（20MB）を超えています")
	}
	return savedUpload{FileName: fileName, ContentType: http.DetectContentType(head), StorageName: storageName,
		SHA256: hex.EncodeToString(h.Sum(nil)), Path: path, Size: int64(written)}, nil
}

// uploadAttachment handles POST /cases/{id}/attachments
// (multipart/form-data, file field "file").
func (srv *Server) uploadAttachment(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	caseID, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseInvolved(caseID, user.OrgID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	if c.Status == model.CaseCancelled {
		fail(w, http.StatusBadRequest, "中止・無効の案件には添付できません")
		return
	}
	_, header, err := r.FormFile("file")
	if err != nil {
		fail(w, http.StatusBadRequest, "ファイルが選択されていません")
		return
	}
	saved, err := srv.saveUploadedFile(caseID, header)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := srv.store.CreateAttachment(model.Attachment{CaseID: caseID, FileName: saved.FileName,
		ContentType: saved.ContentType, Size: saved.Size, StorageName: saved.StorageName, UploadedBy: user.ID}); err != nil {
		_ = os.Remove(saved.Path)
		fail(w, http.StatusInternalServerError, "添付の登録に失敗しました")
		return
	}
	_ = srv.store.Audit(user.ID, "attachment.upload", "case", caseID, fmt.Sprintf("添付ファイル「%s」を追加", saved.FileName))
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

// attachCreatedCaseFiles stores and registers the template/original
// files that rode along with case creation, after the case row
// exists (files are stored under the case ID). The headers were
// already policy-checked by validateUploadedFile before the case
// was created, so a failure here is a disk or database failure, not
// bad input. Attachments are all-or-nothing as far as practical:
// every file is written first, and on any failure the written files
// are removed and any rows already registered are logically
// deleted, leaving the case itself — which the caller reports —
// with no half-attached set. (A logical delete that itself fails
// can leave a row pointing at a removed file; that needs the
// database to fail twice, and the download handler answers 404
// for a missing file.)
func (srv *Server) attachCreatedCaseFiles(caseID, userID int64, headers []*multipart.FileHeader) error {
	var saved []savedUpload
	cleanup := func() {
		for _, s := range saved {
			_ = os.Remove(s.Path)
		}
	}
	for _, h := range headers {
		s, err := srv.saveUploadedFile(caseID, h)
		if err != nil {
			cleanup()
			return fmt.Errorf("「%s」：%s", h.Filename, err.Error())
		}
		saved = append(saved, s)
	}
	var registered []int64
	for _, s := range saved {
		id, err := srv.store.CreateAttachment(model.Attachment{CaseID: caseID, FileName: s.FileName,
			ContentType: s.ContentType, Size: s.Size, StorageName: s.StorageName, UploadedBy: userID})
		if err != nil {
			for _, rid := range registered {
				_ = srv.store.DeleteAttachment(rid)
			}
			cleanup()
			return fmt.Errorf("「%s」の登録に失敗しました", s.FileName)
		}
		registered = append(registered, id)
	}
	for _, s := range saved {
		_ = srv.store.Audit(userID, "attachment.upload", "case", caseID,
			fmt.Sprintf("添付ファイル「%s」を追加（案件作成時）", s.FileName))
	}
	return nil
}
