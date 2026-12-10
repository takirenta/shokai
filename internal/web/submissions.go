package web

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"unicode"

	"shokai/internal/model"
)

// File/link submissions are the standard response method. Shokai is
// the case and submission-status ledger; Excel/Word/PDF work stays
// in those files. Submitted contents are visible only to the
// consolidating unit and the submitting unit. Watchers and other
// recipients see status, never files, links, notes, or hashes.

func canSeeSubmission(c model.Case, rec model.Recipient, user model.User) bool {
	return caseOwnedByOrg(c, nil, user.OrgID) || rec.OrgID == user.OrgID
}

func visibleSubmissions(c model.Case, recipients []model.Recipient, all []model.Submission, user model.User) map[int64][]model.Submission {
	allowed := map[int64]bool{}
	for _, r := range recipients {
		allowed[r.ID] = canSeeSubmission(c, r, user)
	}
	out := map[int64][]model.Submission{}
	for _, s := range all {
		if allowed[s.CaseRecipientID] {
			out[s.CaseRecipientID] = append(out[s.CaseRecipientID], s)
		}
	}
	return out
}

func latestSubmission(v []model.Submission) *model.Submission {
	if len(v) == 0 {
		return nil
	}
	return &v[len(v)-1]
}

var uncPathRe = regexp.MustCompile(`^\\\\[^\\/:*?"<>|]+\\[^\\/:*?"<>|]+(?:\\[^\\/:*?"<>|]*)*$`)

// validateStorageLocation accepts the locations used inside offices:
// http(s), UNC shared-folder paths, and file URLs. It does not fetch
// or otherwise verify the target; the server may have no access to it.
func validateStorageLocation(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 2048 {
		return "", fmt.Errorf("保存先が不正です")
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("保存先が不正です")
		}
	}
	if uncPathRe.MatchString(s) {
		return s, nil
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return "", fmt.Errorf("保存先URLに空白は使えません")
	}
	u, err := url.Parse(s)
	if err != nil || u.User != nil {
		return "", fmt.Errorf("保存先が不正です（認証情報を含むURLは登録できません）")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host == "" {
			return "", fmt.Errorf("保存先URLが不正です")
		}
	case "file":
		if u.Host == "" && !strings.HasPrefix(u.Path, "/") {
			return "", fmt.Errorf("保存先URLが不正です")
		}
	default:
		return "", fmt.Errorf("保存先は http(s) URL、UNCパス（\\\\サーバ\\共有\\…）、file URLのいずれかにしてください")
	}
	return s, nil
}

type submissionData struct {
	Case               model.Case
	Recipient          model.Recipient
	Editable           bool
	Proxy              bool
	Attachments        []model.Attachment
	Submissions        []model.Submission
	Previous           *model.Case
	PreviousRecipient  *model.Recipient
	PreviousSubmission *model.Submission
	Error              string
	LinkRows           []int
}

func (srv *Server) buildSubmissionData(data answerData, user model.User) submissionData {
	out := submissionData{Case: data.Case, Recipient: data.Recipient, Editable: data.Editable, Proxy: data.Proxy, LinkRows: []int{1, 2, 3}}
	out.Attachments, _ = srv.store.ListAttachments(data.Case.ID)
	out.Submissions, _ = srv.store.ListSubmissionsForRecipient(data.Recipient.ID)
	if prev, _ := srv.store.PreviousVisible(data.Case, user.OrgID, user.ID); prev != nil && !prev.IsForm() {
		recs, _ := srv.store.ListRecipients(prev.ID)
		for i := range recs {
			if recs[i].OrgID == data.Recipient.OrgID && canSeeSubmission(*prev, recs[i], user) {
				subs, _ := srv.store.ListSubmissionsForRecipient(recs[i].ID)
				if latest := latestSubmission(subs); latest != nil {
					out.Previous, out.PreviousRecipient, out.PreviousSubmission = prev, &recs[i], latest
				}
			}
		}
	}
	return out
}

func (srv *Server) submitFiles(w http.ResponseWriter, r *http.Request, data answerData) {
	user := currentUser(r)
	_ = r.ParseMultipartForm(8 << 20) // link-only posts may be urlencoded
	_ = r.ParseForm()
	var files []model.SubmissionFile
	var savedPaths []string
	cleanup := func() {
		for _, p := range savedPaths {
			_ = os.Remove(p)
		}
	}
	if r.MultipartForm != nil {
		hs := r.MultipartForm.File["files"]
		hs = append(hs, r.MultipartForm.File["file"]...)
		var present int
		for _, h := range hs {
			if h.Filename != "" {
				present++
			}
		}
		if present > maxUploadFilesPerRequest {
			fail(w, http.StatusBadRequest, "1回に提出できるファイルは10件までです")
			return
		}
		for _, h := range hs {
			if h.Filename == "" {
				continue
			}
			saved, err := srv.saveUploadedFile(data.Case.ID, h)
			if err != nil {
				cleanup()
				fail(w, http.StatusBadRequest, err.Error())
				return
			}
			savedPaths = append(savedPaths, saved.Path)
			files = append(files, model.SubmissionFile{FileName: saved.FileName, ContentType: saved.ContentType,
				Size: saved.Size, StorageName: saved.StorageName, SHA256: saved.SHA256})
		}
	}
	var links []model.SubmissionLink
	locs := r.Form["link_location"]
	labels := r.Form["link_label"]
	for i, raw := range locs {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		loc, err := validateStorageLocation(raw)
		if err != nil {
			cleanup()
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		label := ""
		if i < len(labels) {
			label = strings.TrimSpace(labels[i])
		}
		links = append(links, model.SubmissionLink{Location: loc, Label: label})
	}
	if len(files) == 0 && len(links) == 0 {
		fail(w, http.StatusBadRequest, "ファイルか保存先リンクを1つ以上提出してください")
		return
	}
	sub, err := srv.store.CreateSubmission(data.Recipient.ID, user.ID, strings.TrimSpace(r.FormValue("note")), data.Proxy, files, links)
	if err != nil {
		cleanup()
		fail(w, http.StatusInternalServerError, "提出の保存に失敗しました")
		return
	}
	if data.Case.Direction == model.DirectionIncoming && data.Case.Status == model.CaseNotStarted {
		_ = srv.store.UpdateCaseStatus(data.Case.ID, model.CaseInProgress)
	}
	// Audit text is deliberately generic: case activity is visible to
	// watchers and other recipients, submitted filenames/links are not.
	text := fmt.Sprintf("%s がファイル・リンクを提出（第%d版）", data.Recipient.OrgName, sub.Version)
	if data.Proxy {
		text = fmt.Sprintf("担当者が外部組織「%s」から受け取ったファイル・リンクを代理登録（第%d版）", data.Recipient.OrgName, sub.Version)
	}
	_ = srv.store.Audit(user.ID, "recipient.submission", "case", data.Case.ID, text)
	if !data.Proxy {
		srv.notifyAnswerSubmitted(data.Case, data.Recipient, user.ID)
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", data.Case.ID), http.StatusSeeOther)
}

func (srv *Server) downloadSubmissionFile(w http.ResponseWriter, r *http.Request) {
	caseID, _ := pathID(r, "id")
	rid, _ := pathID(r, "rid")
	fid, _ := pathID(r, "fid")
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(caseID, user.OrgID, user.ID)
	if err != nil {
		fail(w, 404, "案件が見つかりません")
		return
	}
	rec, err := srv.store.GetRecipient(rid)
	if err != nil || rec.CaseID != caseID || !canSeeSubmission(c, rec, user) {
		fail(w, 404, "提出ファイルが見つかりません")
		return
	}
	f, err := srv.store.GetSubmissionFile(fid)
	if err != nil || f.CaseID != caseID || f.CaseRecipientID != rid {
		fail(w, 404, "提出ファイルが見つかりません")
		return
	}
	body, err := os.Open(srv.store.AttachmentFilePath(caseID, f.StorageName))
	if err != nil {
		fail(w, 404, "提出ファイルが見つかりません")
		return
	}
	defer body.Close()
	ct := f.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", `attachment; filename="submission"; filename*=UTF-8''`+url.PathEscape(f.FileName))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_ = srv.store.Audit(user.ID, "submission.download", "case", caseID,
		fmt.Sprintf("%s の提出ファイル（第%d版）をダウンロード", rec.OrgName, f.Version))
	_, _ = io.Copy(w, body)
}

func safeZIPPart(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`/\:*?"<>|`, r) {
			return '_'
		}
		return r
	}, s)
	s = strings.Trim(s, ". ")
	if s == "" {
		return "_"
	}
	if len([]rune(s)) > 100 {
		s = string([]rune(s)[:100])
	}
	return s
}

// ZIP is consolidating-unit only and contains each recipient's latest
// files plus a manifest (the only place links can appear in a ZIP).
func (srv *Server) downloadSubmissionsZIP(w http.ResponseWriter, r *http.Request) {
	id, _ := pathID(r, "id")
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(id, user.OrgID, user.ID)
	if err != nil || c.IsForm() || !caseOwnedByOrg(c, nil, user.OrgID) {
		fail(w, 404, "案件が見つかりません")
		return
	}
	recipients, _ := srv.store.ListRecipients(id)
	all, _ := srv.store.ListSubmissionsForCase(id)
	byRec := visibleSubmissions(c, recipients, all, user)
	var manifest bytes.Buffer
	mw := csv.NewWriter(&manifest)
	_ = mw.Write([]string{"UID", "担当部署・外部組織", "ステータス", "最新版", "提出者", "提出日時", "代理登録", "種別", "ファイル名・保存先", "表示名", "SHA-256", "ZIP内パス"})
	type item struct{ name, path string }
	var items []item
	for _, rec := range recipients {
		latest := latestSubmission(byRec[rec.ID])
		if latest == nil {
			_ = mw.Write([]string{c.UID(), rec.OrgName, model.RecipientStatusLabel(rec.Status), "", "", "", "", "未提出", "", "", "", ""})
			continue
		}
		base := []string{c.UID(), rec.OrgName, model.RecipientStatusLabel(rec.Status), fmt.Sprint(latest.Version), latest.SubmittedByName,
			formatTimeCSV(latest.CreatedAt), map[bool]string{true: "代理登録", false: ""}[latest.Proxy]}
		for _, f := range latest.Files {
			name := fmt.Sprintf("%s/%d_%s/v%d/%d_%s", c.UID(), rec.ID, safeZIPPart(rec.OrgName), latest.Version, f.ID, safeZIPPart(f.FileName))
			items = append(items, item{name, srv.store.AttachmentFilePath(id, f.StorageName)})
			_ = mw.Write(append(append([]string{}, base...), "ファイル", f.FileName, "", f.SHA256, name))
		}
		for _, l := range latest.Links {
			_ = mw.Write(append(append([]string{}, base...), "保存先リンク（内容は固定されません）", l.Location, l.Label, "", ""))
		}
	}
	mw.Flush()
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-submissions.zip"`, c.UID()))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	zw := zip.NewWriter(w)
	if f, err := zw.Create("manifest.csv"); err == nil {
		_, _ = f.Write(append([]byte("\xef\xbb\xbf"), manifest.Bytes()...))
	}
	for _, it := range items {
		body, err := os.Open(it.path)
		if err != nil {
			continue
		}
		if f, err := zw.Create(it.name); err == nil {
			_, _ = io.Copy(f, body)
		}
		body.Close()
	}
	_ = zw.Close()
	_ = srv.store.Audit(user.ID, "submission.zip_download", "case", id, "最新提出ファイルのZIPをダウンロード")
}
