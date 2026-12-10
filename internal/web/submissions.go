package web

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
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
	// Current is this row's latest version: the set a resubmission
	// starts from, listed with keep / replace / remove per item.
	Current *model.Submission
	// Receipt is the version just fixed (?receipt=N), shown as the
	// receipt at the top of the screen.
	Receipt *model.Submission
	// NowLocal prefills a proxy registration's received date/time
	// (Japanese wall time, datetime-local form).
	NowLocal string
}

func (srv *Server) buildSubmissionData(data answerData, user model.User, receiptVersion int) submissionData {
	out := submissionData{Case: data.Case, Recipient: data.Recipient, Editable: data.Editable, Proxy: data.Proxy, LinkRows: []int{1, 2, 3}}
	out.Attachments, _ = srv.store.ListAttachments(data.Case.ID)
	out.Submissions, _ = srv.store.ListSubmissionsForRecipient(data.Recipient.ID)
	out.Current = latestSubmission(out.Submissions)
	out.NowLocal = time.Now().In(jst).Format("2006-01-02T15:04")
	for i := range out.Submissions {
		if receiptVersion > 0 && out.Submissions[i].Version == receiptVersion {
			out.Receipt = &out.Submissions[i]
		}
	}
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

// parseReceivedAt reads a proxy registration's actual received
// date/time. The form's datetime-local value is Japanese wall time
// (the office this runs in), stored as UTC like every timestamp.
func parseReceivedAt(raw string) (time.Time, error) {
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, strings.TrimSpace(raw), jst); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("受領日時を入力してください")
}

// duplicateWarnings names every uploaded file whose SHA-256 is
// already in the previous version or in another file of the set
// being fixed. Carried files are never warned about — being the
// same file is what carrying means — and a warning is not a ban:
// resubmitting identical bytes is sometimes the truth (a form
// re-sent unchanged), it just has to be said out loud.
func duplicateWarnings(final []model.SubmissionFile, uploaded map[int]bool, previous *model.Submission) []string {
	var out []string
	for i, f := range final {
		if !uploaded[i] {
			continue
		}
		if previous != nil {
			for _, old := range previous.Files {
				if old.SHA256 == f.SHA256 {
					out = append(out, fmt.Sprintf("「%s」は前版（第%d版）の「%s」と同じ内容です（SHA-256一致）", f.FileName, previous.Version, old.FileName))
					break
				}
			}
		}
		for j, other := range final {
			if j != i && other.SHA256 == f.SHA256 {
				out = append(out, fmt.Sprintf("「%s」は今回の提出物「%s」と同じ内容です（SHA-256一致）", f.FileName, other.FileName))
				break
			}
		}
	}
	return out
}

// submitFiles fixes one complete, immutable version. When a
// previous version exists the screen lists its files and links:
// kept files carry forward by default (same storage name and hash,
// no bytes copied), a replacement upload takes a file's place, an
// unchecked item is removed, and new files and links are added.
// Links carry the same way, but only their locations do — the
// contents behind them were never frozen. A post without the
// screen's submission_set marker also carries everything, so no
// caller can silently drop half a set by uploading one file.
func (srv *Server) submitFiles(w http.ResponseWriter, r *http.Request, data answerData) {
	user := currentUser(r)
	_ = r.ParseMultipartForm(8 << 20) // link-only posts may be urlencoded
	_ = r.ParseForm()

	// Proxy facts first, before any bytes are written: a proxy
	// registration without the actual received date/time and channel
	// is exactly the quiet lie this round exists to stop.
	var receivedAt time.Time
	receivedMethod := ""
	if data.Proxy {
		var err error
		receivedAt, err = parseReceivedAt(r.FormValue("received_at"))
		if err != nil {
			fail(w, http.StatusBadRequest, "代理登録には、実際に受け取った日時が必要です")
			return
		}
		if receivedAt.After(time.Now().Add(5 * time.Minute)) {
			fail(w, http.StatusBadRequest, "受領日時が未来になっています")
			return
		}
		receivedMethod = r.FormValue("received_method")
		if !model.ValidReceivedMethod(receivedMethod) {
			fail(w, http.StatusBadRequest, "代理登録には、受け取った手段（メール・共有フォルダ・紙など）が必要です")
			return
		}
	}

	subs, _ := srv.store.ListSubmissionsForRecipient(data.Recipient.ID)
	previous := latestSubmission(subs)
	setPresent := r.FormValue("submission_set") != ""
	keepFiles, keepLinks := map[int64]bool{}, map[int64]bool{}
	for _, v := range r.Form["keep_file_id"] {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil {
			keepFiles[id] = true
		}
	}
	for _, v := range r.Form["keep_link_id"] {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil {
			keepLinks[id] = true
		}
	}

	var savedPaths []string
	cleanup := func() {
		for _, p := range savedPaths {
			_ = os.Remove(p)
		}
	}
	save := func(h *multipart.FileHeader) (model.SubmissionFile, error) {
		saved, err := srv.saveUploadedFile(data.Case.ID, h)
		if err != nil {
			return model.SubmissionFile{}, err
		}
		savedPaths = append(savedPaths, saved.Path)
		return model.SubmissionFile{FileName: saved.FileName, ContentType: saved.ContentType,
			Size: saved.Size, StorageName: saved.StorageName, SHA256: saved.SHA256}, nil
	}

	// Collect the uploads: one optional replacement per previous
	// file, plus the additions. The per-request cap counts uploads,
	// not carried files.
	replacements := map[int64]*multipart.FileHeader{}
	var additions []*multipart.FileHeader
	if r.MultipartForm != nil {
		if previous != nil {
			for _, f := range previous.Files {
				if hs := presentUploads(r.MultipartForm.File[fmt.Sprintf("replace_file_%d", f.ID)]); len(hs) > 0 {
					replacements[f.ID] = hs[0]
				}
			}
		}
		additions = presentUploads(r.MultipartForm.File["files"])
		additions = append(additions, presentUploads(r.MultipartForm.File["file"])...)
	}
	if len(replacements)+len(additions) > maxUploadFilesPerRequest {
		fail(w, http.StatusBadRequest, "1回にアップロードできるファイルは10件までです（前版から引き継ぐ分は数えません）")
		return
	}

	var files []model.SubmissionFile
	uploaded := map[int]bool{}
	if previous != nil {
		for _, old := range previous.Files {
			if h, ok := replacements[old.ID]; ok {
				f, err := save(h)
				if err != nil {
					cleanup()
					fail(w, http.StatusBadRequest, err.Error())
					return
				}
				uploaded[len(files)] = true
				files = append(files, f)
			} else if old.IsHidden() {
				// Accident-hidden bytes never carry into a new
				// version, marker or no marker; a replacement
				// upload above is the way back (accident.go).
			} else if !setPresent || keepFiles[old.ID] {
				carried := old
				carried.ID, carried.SubmissionID, carried.Carried = 0, 0, true
				files = append(files, carried)
			}
		}
	}
	for _, h := range additions {
		f, err := save(h)
		if err != nil {
			cleanup()
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		uploaded[len(files)] = true
		files = append(files, f)
	}

	var links []model.SubmissionLink
	if previous != nil {
		for _, old := range previous.Links {
			if !setPresent || keepLinks[old.ID] {
				carried := old
				carried.ID, carried.SubmissionID, carried.Carried = 0, 0, true
				links = append(links, carried)
			}
		}
	}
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
	if !data.Case.LinksAllowed && len(links) > 0 {
		cleanup()
		fail(w, http.StatusBadRequest, "この案件は保存先リンクでの提出を受け付けていません（内容未固定のため）。ファイルを提出してください。前版のリンクがある場合は外してください")
		return
	}
	if len(files) == 0 && len(links) == 0 {
		cleanup()
		fail(w, http.StatusBadRequest, "提出物が空です。前版のファイル・リンクをすべて外す場合は、代わりの提出物を入れてください（提出が不要なら該当なし・対象外を使ってください）")
		return
	}
	if warnings := duplicateWarnings(files, uploaded, previous); len(warnings) > 0 && r.FormValue("confirm_duplicates") == "" {
		cleanup()
		fail(w, http.StatusBadRequest, "同じ内容のファイルがあります："+strings.Join(warnings, "。")+
			"。このまま提出してよい場合は、提出画面で「同じ内容のファイルがあっても提出する」にチェックし、ファイルを選直して提出してください")
		return
	}

	sub, err := srv.store.CreateSubmissionRecord(data.Recipient.ID, user.ID,
		strings.TrimSpace(r.FormValue("note")), data.Proxy, receivedAt, receivedMethod, files, links)
	if err != nil {
		cleanup()
		fail(w, http.StatusInternalServerError, "提出の保存に失敗しました")
		return
	}
	if data.Case.Direction == model.DirectionIncoming && data.Case.Status == model.CaseNotStarted {
		_ = srv.store.UpdateCaseStatus(data.Case.ID, model.CaseInProgress)
	}
	// Audit text is deliberately generic about contents: case
	// activity is visible to watchers and other recipients, submitted
	// filenames/links are not. The proxy facts are in it on purpose.
	text := fmt.Sprintf("%s がファイル・リンクを提出（第%d版）", data.Recipient.OrgName, sub.Version)
	if data.Recipient.Status == model.RecipientAnswered && previous != nil && !data.Proxy {
		text = fmt.Sprintf("%s が自己訂正として新しい版を提出（第%d版）", data.Recipient.OrgName, sub.Version)
	}
	if data.Proxy {
		text = fmt.Sprintf("取りまとめ部署の担当者が「%s」から受け取ったファイル・リンクを代理登録（第%d版）。%sに%sで受領、登録者：%s",
			data.Recipient.OrgName, sub.Version, receivedAt.In(jst).Format("2006-01-02 15:04"),
			model.ReceivedMethodLabel(receivedMethod), user.Name)
	}
	_ = srv.store.Audit(user.ID, "recipient.submission", "case", data.Case.ID, text)
	switch {
	case !data.Proxy:
		srv.notifyAnswerSubmitted(data.Case, data.Recipient, user.ID)
	case data.Recipient.OrgKind == model.OrgKindInternal:
		srv.notifyProxySubmission(data.Case, data.Recipient, sub.Version,
			receivedAt.In(jst).Format("2006-01-02 15:04"), receivedMethod, user.ID)
	}
	// The receipt: back to the submission screen, which shows exactly
	// what was fixed — version, time, the complete set, proxy facts.
	target := fmt.Sprintf("/cases/%d/recipients/%d/answer?receipt=%d", data.Case.ID, data.Recipient.ID, sub.Version)
	if data.Proxy {
		target += "&proxy=1"
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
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
	if err != nil || f.CaseID != caseID || f.CaseRecipientID != rid || f.IsHidden() {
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

// ZIP is consolidating-unit only and contains each applicable
// recipient's complete latest set — carried files included, because
// a version is the whole set — plus a manifest (the only place links
// can appear in a ZIP). 該当なし・対象外 rows contribute a manifest
// line with their reason and no files, even when an excluded row had
// submitted earlier: the collection is the applicable rows, and the
// earlier version stays readable on the case. A missing file on
// disk fails the download whole, before any header is sent — a ZIP
// that silently lacks a submission is worse than no ZIP.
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
	_ = mw.Write([]string{"UID", "担当部署・外部組織", "ステータス", "ステータス理由", "最新版", "提出者・登録者", "提出・登録日時", "代理登録", "受領日時", "受領手段", "種別", "前版から引き継ぎ", "ファイル名・保存先", "表示名", "SHA-256", "ZIP内パス"})
	type item struct{ name, path string }
	var items []item
	for _, rec := range recipients {
		head := []string{c.UID(), rec.OrgName, model.RecipientStatusLabel(rec.Status), rec.StatusReason}
		latest := latestSubmission(byRec[rec.ID])
		if model.RecipientIsException(rec.Status) || latest == nil {
			kind := "未提出"
			switch {
			case model.RecipientIsException(rec.Status):
				kind = model.RecipientStatusLabel(rec.Status) + "（集約対象外）"
			case rec.Status == model.RecipientDone:
				kind = "提出物なしで完了"
			}
			_ = mw.Write(append(head, "", "", "", "", "", "", kind, "", "", "", "", ""))
			continue
		}
		base := append(head, fmt.Sprint(latest.Version), latest.SubmittedByName,
			formatTimeCSV(latest.CreatedAt), map[bool]string{true: "代理登録", false: ""}[latest.Proxy],
			formatTimeCSV(latest.ReceivedAt), latest.ReceivedMethodLabel())
		for _, f := range latest.Files {
			if f.IsHidden() {
				// Tombstone in the manifest, no bytes, no name,
				// no hash — and not a "missing file" failure.
				_ = mw.Write(append(append([]string{}, base...), "ファイル（"+hiddenText(f.AccidentHiding)+"）", "", "", "", "", ""))
				continue
			}
			name := fmt.Sprintf("%s/%d_%s/v%d/%d_%s", c.UID(), rec.ID, safeZIPPart(rec.OrgName), latest.Version, f.ID, safeZIPPart(f.FileName))
			items = append(items, item{name, srv.store.AttachmentFilePath(id, f.StorageName)})
			_ = mw.Write(append(append([]string{}, base...), "ファイル", map[bool]string{true: "引き継ぎ", false: ""}[f.Carried], f.FileName, "", f.SHA256, name))
		}
		for _, l := range latest.Links {
			_ = mw.Write(append(append([]string{}, base...), "保存先リンク（内容未固定：内容は固定されません）", map[bool]string{true: "引き継ぎ", false: ""}[l.Carried], l.Location, l.Label, "", ""))
		}
	}
	mw.Flush()
	for _, it := range items {
		if _, err := os.Stat(it.path); err != nil {
			fail(w, http.StatusInternalServerError, "提出ファイルがサーバ上に見つからないため、ZIPを作成しませんでした（"+it.name+"）。データディレクトリを確認してください")
			return
		}
	}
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
			continue // checked above; a race here cannot be reported mid-stream
		}
		if f, err := zw.Create(it.name); err == nil {
			_, _ = io.Copy(f, body)
		}
		body.Close()
	}
	_ = zw.Close()
	_ = srv.store.Audit(user.ID, "submission.zip_download", "case", id, "最新提出ファイルのZIPをダウンロード")
}
