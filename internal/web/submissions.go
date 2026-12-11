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
	"strconv"
	"strings"
	"time"
	"unicode"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Existing-format files are the standard response, but their bytes
// ordinarily stay on the existing route: Shokai records an external
// reference. Upload is an explicit case exception. Submitted
// contents are visible only to the consolidating unit and the
// submitting unit. Watchers and other recipients see status, never
// files, references, notes, or hashes.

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

func validateStorageLocation(raw string) (string, error) {
	return model.ValidateStorageLocation(raw)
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
	// Current is this row's latest version: the set a resubmission
	// starts from, listed with keep / replace / remove per item.
	Current *model.Submission
	// Receipt is the version just fixed (?receipt=N), shown as the
	// receipt at the top of the screen.
	Receipt *model.Submission
	// NowLocal prefills a proxy registration's received date/time
	// (Japanese wall time, datetime-local form).
	NowLocal string
	// Form is the posted form on a validation re-render.
	Form formValues
	// RouteDefault is the remembered route for the paste field —
	// the route alone, never a past number, location or hash
	// (store/route_default.go).
	RouteDefault store.RememberedRoute
}

// PasteRoute is the route select's current value: what was posted
// on a re-render, else the remembered route, else nothing.
func (d submissionData) PasteRoute() string {
	if d.Form.Present() {
		return d.Form.Get("paste_route")
	}
	return d.RouteDefault.Route
}

// RouteDefaultText explains, in the screen's words, where the
// prefilled route came from. Empty when there is no safe default.
func (d submissionData) RouteDefaultText() string {
	if d.Proxy {
		switch d.RouteDefault.Source {
		case "current_row":
			return "この担当先の前回の代理記録と同じ経路"
		case "previous_edition":
			return "前回分でこの部署について代理記録した経路"
		case "series":
			return "このシリーズでこの部署について直近に代理記録した経路"
		case "person_recent":
			return "あなたがこの部署について直近に代理記録した経路"
		case "unit_recent":
			return "この部署について直近に代理記録した経路"
		}
		return ""
	}
	switch d.RouteDefault.Source {
	case "current_row":
		return "この担当先の前版と同じ経路"
	case "previous_edition":
		return "前回分でこの部署が使った経路"
	case "series":
		return "このシリーズでこの部署が直近に使った経路"
	case "person_recent":
		return "あなたがこの部署で直近に使った経路"
	case "unit_recent":
		return "この部署が直近に使った経路"
	}
	return ""
}

// ManualOpen keeps the detailed reference rows unfolded on a
// re-render when anything was typed into them.
func (d submissionData) ManualOpen() bool {
	for name, vs := range d.Form.Values {
		if !strings.HasPrefix(name, "ref_") {
			continue
		}
		for _, v := range vs {
			if strings.TrimSpace(v) != "" {
				return true
			}
		}
	}
	return false
}

// CurrentHasLinks reports a live external reference in the current
// version — the only situation where a pasted reference could be a
// replacement rather than an addition.
func (d submissionData) CurrentHasLinks() bool {
	if d.Current == nil {
		return false
	}
	for _, l := range d.Current.Links {
		if !l.IsHidden() {
			return true
		}
	}
	return false
}

// PasteDisposition is what a pasted reference does to the previous
// version's references. A return asks for a corrected submission,
// so the screen starts on replacement — visibly, as a checked
// radio the person can switch — instead of quietly fixing the old
// and new references into one set. An ordinary self-correction may
// just as well be an addition, so it starts there. The choice has
// no effect at all when the paste field is empty: the keep
// checkboxes govern, exactly as before.
func (d submissionData) PasteDisposition() string {
	if v := d.Form.Get("paste_disposition"); v == "add" || v == "replace_links" {
		return v
	}
	if d.Recipient.Status == model.RecipientReturned {
		return "replace_links"
	}
	return "add"
}

// AutofocusPaste puts the cursor in the one field the ordinary
// submitter needs. Not on a receipt (the receipt is what to read),
// not after an error (the error is), and not for a proxy
// registration, whose received date/time and channel come first
// and must not be scrolled past.
func (d submissionData) AutofocusPaste() bool {
	return d.Editable && d.Receipt == nil && d.Error == "" && !d.Proxy
}

// ReceiptText is the copy-ready completion note for the person's
// usual mail or chat. Shokai sends nothing, and the text carries
// only what a colleague needs to find the record — UID, title,
// unit, version, time, route — never a document number, location,
// filename or hash.
func (d submissionData) ReceiptText() string {
	r := d.Receipt
	if r == nil {
		return ""
	}
	lines := []string{"提出を記録しました。"}
	if r.Proxy {
		lines[0] = "提出を代理記録しました。"
	}
	lines = append(lines,
		d.Case.UID()+" "+d.Case.Title,
		fmt.Sprintf("%s／第%d版／%s", d.Recipient.OrgName, r.Version, r.CreatedAt.In(jst).Format("2006-01-02 15:04")))
	var routes []string
	seen := map[string]bool{}
	refs, files := 0, 0
	for _, l := range r.Links {
		if l.IsHidden() {
			continue
		}
		refs++
		if !seen[l.Route] {
			seen[l.Route] = true
			routes = append(routes, l.RouteLabel())
		}
	}
	for _, f := range r.Files {
		if !f.IsHidden() {
			files++
		}
	}
	var parts []string
	if refs > 0 {
		parts = append(parts, fmt.Sprintf("経路：%s／外部参照%d件", strings.Join(routes, "、"), refs))
	}
	if files > 0 {
		parts = append(parts, fmt.Sprintf("Shokai保存ファイル%d件", files))
	}
	if len(parts) > 0 {
		lines = append(lines, strings.Join(parts, "／"))
	}
	return strings.Join(lines, "\n")
}

func (srv *Server) buildSubmissionData(data answerData, user model.User, receiptVersion int) submissionData {
	out := submissionData{Case: data.Case, Recipient: data.Recipient, Editable: data.Editable, Proxy: data.Proxy}
	out.Attachments, _ = srv.store.ListAttachments(data.Case.ID)
	out.Submissions, _ = srv.store.ListSubmissionsForRecipient(data.Recipient.ID)
	out.Current = latestSubmission(out.Submissions)
	out.NowLocal = time.Now().In(jst).Format("2006-01-02T15:04")
	if out.Editable {
		out.RouteDefault, _ = srv.store.RememberedSubmissionRoute(data.Case, data.Recipient, user, data.Proxy)
	}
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
// External references carry their exact metadata; their bytes
// were never in Shokai. A post without the
// screen's submission_set marker also carries everything, so no
// caller can silently drop half a set by uploading one file.
func (srv *Server) submitFiles(w http.ResponseWriter, r *http.Request, data answerData) {
	user := currentUser(r)
	_ = r.ParseMultipartForm(8 << 20) // link-only posts may be urlencoded
	_ = r.ParseForm()
	// again re-renders the submission screen with the reference
	// fields, receipt and note still in it. A chosen file cannot
	// be put back by any page, and the message says so.
	again := func(status int, msg string) {
		out := srv.buildSubmissionData(data, user, 0)
		out.Form = postedForm(r)
		out.Error = msg
		if data.Case.AllowsFileUpload() {
			out.Error += "。ファイルを選んでいた場合は、ブラウザの仕様で選択を戻せないため、選び直してください"
		}
		srv.renderStatus(w, r, status, "submission.html", "提出を記録", out)
	}

	// Proxy facts first, before any bytes are written: a proxy
	// registration without the actual received date/time and channel
	// is exactly the quiet lie this round exists to stop.
	var receivedAt time.Time
	receivedMethod := ""
	if data.Proxy {
		var err error
		receivedAt, err = parseReceivedAt(r.FormValue("received_at"))
		if err != nil {
			again(http.StatusBadRequest, "代理記録には、実際に受け取った日時が必要です")
			return
		}
		if receivedAt.After(time.Now().Add(5 * time.Minute)) {
			again(http.StatusBadRequest, "受領日時が未来になっています")
			return
		}
		receivedMethod = r.FormValue("received_method")
		if !model.ValidReceivedMethod(receivedMethod) {
			again(http.StatusBadRequest, "代理記録には、受け取った手段（メール・共有フォルダ・紙など）が必要です")
			return
		}
	}

	newRefs, err := parseExternalReferences(r)
	if err != nil {
		again(http.StatusBadRequest, err.Error())
		return
	}
	// The one-field paste, beside the manual rows rather than
	// instead of them: a paste and a different manual reference are
	// two references and both are recorded; the same number or
	// location in both is an error to resolve, never a silent
	// duplicate or a silent drop.
	pasted, err := parsePastedReference(r.FormValue("paste_reference"), r.FormValue("paste_route"))
	if err != nil {
		again(http.StatusBadRequest, err.Error())
		return
	}
	disposition := r.FormValue("paste_disposition")
	if disposition != "" && disposition != "add" && disposition != "replace_links" {
		again(http.StatusBadRequest, "貼り付けた参照の扱い（追加／差し替え）が不正です")
		return
	}
	if pasted != nil {
		for _, ref := range newRefs {
			if sameReferenceIdentity(*pasted, ref) {
				again(http.StatusBadRequest, "貼り付け欄と詳細入力に、同じ文書・受付番号または保存先が入っています。どちらか一方にしてください。何も記録していません")
				return
			}
		}
		if len(newRefs) >= 10 {
			again(http.StatusBadRequest, "1回に記録できる外部ファイル参照は10件までです（貼り付け分を含みます）")
			return
		}
	}
	if !data.Case.AllowsFileUpload() && r.MultipartForm != nil {
		for _, headers := range r.MultipartForm.File {
			if len(presentUploads(headers)) > 0 {
				again(http.StatusBadRequest, "この案件は既存経路で受け渡し、Shokaiには参照だけを記録します。提出ファイルの実体は受け付けません")
				return
			}
		}
	}

	subs, err := srv.store.ListSubmissionsForRecipient(data.Recipient.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "前版の取得に失敗しました。何も記録していません")
		return
	}
	previous := latestSubmission(subs)
	if v := r.FormValue("expected_submission_version"); v != "" {
		exp, e := strconv.Atoi(v)
		cur := 0
		if previous != nil {
			cur = previous.Version
		}
		if e != nil || exp != cur {
			fail(w, http.StatusConflict, "提出状況が変わっています。画面を再読み込みしてください。何も記録していません")
			return
		}
	}
	var carriedFileIDs, carriedLinkIDs []int64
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
	// Replacement is explicit and paste-only: the checked radio on
	// the screen (a return starts there), effective only when the
	// paste field was actually used. An empty paste leaves the keep
	// checkboxes in charge, and stored files are never touched by
	// it — a pasted reference replaces references. In addition
	// mode, pasting what a kept reference already names is an
	// error, not the same document twice in one version.
	replaceLinks := pasted != nil && disposition == "replace_links"
	if pasted != nil && !replaceLinks && previous != nil {
		for _, old := range previous.Links {
			if !old.IsHidden() && (!setPresent || keepLinks[old.ID]) &&
				sameReferenceIdentity(*pasted, old.ExternalFileReference) {
				again(http.StatusBadRequest, "貼り付けた参照は、残す前版の参照と同じ文書・受付番号または保存先です。同じ提出なら貼り付け欄を空に、差し替えなら「前版の外部参照をすべて差し替える」を選んでください。何も記録していません")
				return
			}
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
		again(http.StatusBadRequest, "1回にアップロードできるファイルは10件までです（前版から引き継ぐ分は数えません）")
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
					again(http.StatusBadRequest, err.Error())
					return
				}
				uploaded[len(files)] = true
				files = append(files, f)
			} else if old.IsHidden() {
				// Accident-hidden bytes never carry into a new
				// version, marker or no marker; a replacement
				// upload above is the way back (accident.go).
			} else if !setPresent || keepFiles[old.ID] {
				carriedFileIDs = append(carriedFileIDs, old.ID)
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
			again(http.StatusBadRequest, err.Error())
			return
		}
		uploaded[len(files)] = true
		files = append(files, f)
	}

	var links []model.SubmissionLink
	if previous != nil && !replaceLinks {
		for _, old := range previous.Links {
			if old.IsHidden() {
				continue // hidden reference metadata never carries
			}
			if !setPresent || keepLinks[old.ID] {
				carriedLinkIDs = append(carriedLinkIDs, old.ID)
				carried := old
				carried.ID, carried.SubmissionID, carried.Carried = 0, 0, true
				links = append(links, carried)
			}
		}
	}
	if pasted != nil {
		links = append(links, model.SubmissionLink{ExternalFileReference: *pasted})
	}
	for _, ref := range newRefs {
		links = append(links, model.SubmissionLink{ExternalFileReference: ref})
	}
	if len(files) == 0 && len(links) == 0 {
		cleanup()
		again(http.StatusBadRequest, "提出物が空です。前版の参照・ファイルをすべて外す場合は、代わりの提出参照を入れてください（提出が不要なら該当なし・対象外を使ってください）")
		return
	}
	if warnings := duplicateWarnings(files, uploaded, previous); len(warnings) > 0 && r.FormValue("confirm_duplicates") == "" {
		cleanup()
		again(http.StatusBadRequest, "同じ内容のファイルがあります："+strings.Join(warnings, "。")+
			"。このまま提出してよい場合は、提出画面で「同じ内容の保存ファイルがあっても記録する」にチェックし、ファイルを選直して提出してください")
		return
	}

	expected := 0
	if previous != nil {
		expected = previous.Version
	}
	sub, err := srv.store.CreateSubmissionRecordGuardedAudited(data.Recipient.ID, user.ID,
		strings.TrimSpace(r.FormValue("note")), data.Proxy, receivedAt, receivedMethod, files, links, store.SubmissionGuard{ExpectedVersion: expected, CarriedFileIDs: carriedFileIDs, CarriedLinkIDs: carriedLinkIDs},
		func(sub model.Submission) store.AuditRecord {
			// Audit text is deliberately generic about contents: case
			// activity is visible to watchers and other recipients, submitted
			// filenames/links are not. The proxy facts are in it on purpose.
			text := fmt.Sprintf("%s が提出を記録（第%d版）", data.Recipient.OrgName, sub.Version)
			if data.Recipient.Status == model.RecipientAnswered && previous != nil && !data.Proxy {
				text = fmt.Sprintf("%s が自己訂正として新しい版を提出（第%d版）", data.Recipient.OrgName, sub.Version)
			}
			if data.Proxy {
				text = fmt.Sprintf("取りまとめ部署の担当者が「%s」から受け取った提出を代理記録（第%d版）。%sに%sで受領、登録者：%s",
					data.Recipient.OrgName, sub.Version, receivedAt.In(jst).Format("2006-01-02 15:04"),
					model.ReceivedMethodLabel(receivedMethod), user.Name)
			}
			return store.AuditRecord{ActorID: user.ID, Action: "recipient.submission", EntityType: "case", EntityID: data.Case.ID, Detail: text}
		})
	if err != nil {
		cleanup()
		if err == store.ErrSubmissionStale || err == store.ErrRecipientNotEditable || err == store.ErrCaseArchived {
			fail(w, http.StatusConflict, "提出状況が変わっています。画面を再読み込みしてください。何も記録していません")
		} else if err == store.ErrFileBytesNotAllowed {
			fail(w, http.StatusBadRequest, "この案件は既存経路で受け渡し、Shokaiには参照だけを記録します")
		} else {
			fail(w, http.StatusInternalServerError, "提出記録の保存に失敗しました")
		}
		return
	}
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
	if err := srv.store.Audit(user.ID, "submission.download", "case", caseID,
		fmt.Sprintf("%s の提出ファイル（第%d版）をダウンロード", rec.OrgName, f.Version)); err != nil {
		fail(w, http.StatusInternalServerError, "監査ログを記録できないためダウンロードしません")
		return
	}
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
	release, ok := acquireHeavyExport(w)
	if !ok {
		return
	}
	defer release()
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
	mw := safeCSVWriter{csv.NewWriter(&manifest)}
	_ = mw.Write([]string{"UID", "担当部署・外部組織", "ステータス", "ステータス理由", "最新版", "提出者・登録者", "提出・登録日時", "代理記録", "受領日時", "受領手段", "種別", "前版から引き継ぎ", "ファイル名・保存先", "表示名", "SHA-256", "ZIP内パス", "経路", "文書・受付番号", "保存先", "申告サイズ", "備考", "実体"})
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
			_ = mw.Write(append(head, "", "", "", "", "", "", kind, "", "", "", "", "", "", "", "", "", "", ""))
			continue
		}
		base := append(head, fmt.Sprint(latest.Version), latest.SubmittedByName,
			formatTimeCSV(latest.CreatedAt), map[bool]string{true: "代理記録", false: ""}[latest.Proxy],
			formatTimeCSV(latest.ReceivedAt), latest.ReceivedMethodLabel())
		for _, f := range latest.Files {
			if f.IsHidden() {
				// Tombstone in the manifest, no bytes, no name,
				// no hash — and not a "missing file" failure.
				_ = mw.Write(append(append([]string{}, base...), "ファイル（"+hiddenText(f.AccidentHiding)+"）", "", "", "", "", "", "", "", "", "", "", ""))
				continue
			}
			name := fmt.Sprintf("%s/%d_%s/v%d/%d_%s", c.UID(), rec.ID, safeZIPPart(rec.OrgName), latest.Version, f.ID, safeZIPPart(f.FileName))
			items = append(items, item{name, srv.store.AttachmentFilePath(id, f.StorageName)})
			_ = mw.Write(append(append([]string{}, base...), "ファイル", map[bool]string{true: "引き継ぎ", false: ""}[f.Carried], f.FileName, "", f.SHA256, name, "", "", "", "", "", "Shokaiに保存された例外アップロード"))
		}
		for _, l := range latest.Links {
			if l.IsHidden() {
				_ = mw.Write(append(append([]string{}, base...), "外部ファイル参照（"+hiddenText(l.AccidentHiding)+"）", "", "", "", "", "", "", "", "", "", "", ""))
				continue
			}
			name := l.FileName
			if name == "" {
				name = l.Location
			}
			_ = mw.Write(append(append([]string{}, base...), externalReferenceKind(l.ExternalFileReference), map[bool]string{true: "引き継ぎ", false: ""}[l.Carried], name, l.Label, l.SHA256, "", l.RouteLabel(), l.DocumentNumber, l.Location, fmt.Sprint(l.Size), l.Note, "実体はShokaiにもこのZIPにもありません"))
		}
	}
	mw.Flush()
	for _, it := range items {
		if _, err := os.Stat(it.path); err != nil {
			fail(w, http.StatusInternalServerError, "提出ファイルがサーバ上に見つからないため、ZIPを作成しませんでした（"+it.name+"）。データディレクトリを確認してください")
			return
		}
	}
	if err := srv.store.Audit(user.ID, "submission.zip_download", "case", id, "最新提出記録のZIPをダウンロード（外部参照はマニフェストのみ）"); err != nil {
		fail(w, 500, "監査ログを記録できないためダウンロードしません")
		return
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
}
