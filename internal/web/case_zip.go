package web

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"shokai/internal/model"
)

// Case package ZIP (0022): everything an auditor asks for about one
// case, in one download.
//
// Who: staff/admin of the consolidating unit alone (a bulk export
// of every private thread is work, not a viewer read). That is the whole privacy
// design — the package holds every recipient's submission versions
// and every private Q&A thread, and the consolidating unit is the
// only party that may read all of those. A recipient unit, a watcher
// and a system administrator of another unit get the same 404 as a
// nonexistent case. Drafts are in no package at all: they are the
// answering unit's private working values. Source IPs are not here
// either; they belong to the admin audit screen.
//
// Accident-hidden content is excluded with its tombstone in the
// manifest and JSON (the store masked it before this code saw it).
// Logically deleted attachments keep metadata only. A live file
// missing on disk, or whose bytes no longer match the recorded
// SHA-256, fails the download whole before any header is sent.
// The manifest keeps the hash computed while packaging and the
// hash recorded at registration in separate columns (0023): a
// pre-0023 attachment has no recorded hash, its recorded column
// stays blank, and the computed one must not be read as proof of
// what was uploaded.

type caseZIPJSON struct {
	Format           string                `json:"format"`
	Version          int                   `json:"version"`
	ExportedAt       string                `json:"exported_at"`
	Note             string                `json:"note"`
	Case             caseJSON              `json:"case"`
	Questions        []questionJSON        `json:"questions"`
	Recipients       []recipientJSON       `json:"recipients"`
	Answers          []answerJSON          `json:"answers_latest"`
	FormSubmissions  []formSubmissionJSON  `json:"form_submissions"`
	Submissions      []submissionJSON      `json:"submissions"`
	FinalSubmissions []finalSubmissionJSON `json:"final_submissions"`
	Attachments      []attachmentJSON      `json:"attachments"`
	Comments         []commentJSON         `json:"comments_and_notices"`
	Threads          []commentJSON         `json:"qa_threads"`
	DeadlineChanges  []map[string]any      `json:"deadline_changes"`
	Extensions       []map[string]any      `json:"extension_requests"`
	Watchers         []map[string]any      `json:"watchers"`
	History          []auditJSON           `json:"history"`
	Organizations    []orgJSON             `json:"organizations"`
}

type zipItem struct {
	name string // ZIP path; "" for a tombstone manifest line
	kind string
	disk string // "" for generated content
	body []byte
	sha  string // computed over the bytes packaged
	// recorded is the SHA-256 the row recorded at registration,
	// "" when none was (generated files, pre-0023 attachments,
	// tombstones and external references, whose declared hash stays in the note).
	recorded string
	size     int64
	note     string
}

func csvBytes(rows [][]string) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0xEF, 0xBB, 0xBF})
	w := csv.NewWriter(&buf)
	w.UseCRLF = true
	for _, r := range rows {
		_ = w.Write(safeCSVRow(r))
	}
	w.Flush()
	return buf.Bytes()
}

func (srv *Server) downloadCaseZIP(w http.ResponseWriter, r *http.Request) {
	release, ok := acquireHeavyExport(w)
	if !ok {
		return
	}
	defer release()
	id, _ := pathID(r, "id")
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(id, user.OrgID, user.ID)
	if err != nil || !caseOwnedByOrg(c, nil, user.OrgID) || !hasRole(user, model.RoleAdmin, model.RoleStaff) {
		fail(w, 404, "案件が見つかりません")
		return
	}
	items, problems, err := srv.buildCaseZIPItems(c, user)
	if err != nil {
		fail(w, http.StatusInternalServerError, "JSONの生成に失敗しました")
		return
	}
	if len(problems) > 0 {
		fail(w, http.StatusInternalServerError,
			"案件一式ZIPを作成しませんでした。欠落または不一致のファイルがあります："+strings.Join(problems, "、")+"。データディレクトリと check コマンドを確認してください")
		return
	}

	if err := srv.store.Audit(user.ID, "export.case_zip", "case", id, "案件一式ZIPをダウンロード（取りまとめ部署）"); err != nil {
		fail(w, 500, "監査ログを記録できないためダウンロードしません")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-case-package.zip"`, c.UID()))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	writeZIPItems(w, items)
}

// buildCaseZIPItems is the one case-package builder, shared by the
// single-case ZIP and the annual archive package (retention.go) so
// the two can never drift on privacy, tombstones or hashes. The
// caller has already established that user is staff/admin of the
// consolidating unit. Items with no name are manifest-only lines
// (hidden, deleted and external-reference rows: external bodies are
// in neither Shokai nor any package). problems names live files
// that are missing or no longer match their recorded hash.
func (srv *Server) buildCaseZIPItems(c model.Case, user model.User) ([]zipItem, []string, error) {
	id := c.ID
	questions, _ := srv.store.ListQuestions(id)
	recipients, _ := srv.store.ListRecipients(id)
	answers, _ := srv.store.CaseAnswers(id) // submitted cache, never drafts
	attachments, _ := srv.store.ListAttachmentsAll(id)
	comments, _ := srv.store.ListComments(id)
	threads, _ := srv.store.ListThreadCommentsFor(id, user.OrgID) // owner: every thread
	subs, _ := srv.store.ListSubmissionsForCase(id)
	forms, _ := srv.store.ListFormSubmissionsForCase(id)
	finals, _ := srv.store.ListFinalSubmissions(id)
	logs, _ := srv.store.ListAuditForCase(id)
	logs = srv.sanitizeAuditEntries(logs)
	changes, _ := srv.store.ListDeadlineChanges(id)
	extensions, _ := srv.store.ListExtensionRequests(id)
	watchers, _ := srv.store.ListWatchers(id)

	pkg := caseZIPJSON{Format: "shokai-case-package-zip", Version: exportFormatVersion,
		ExportedAt: time.Now().UTC().Format(time.RFC3339),
		Note: "取りまとめ部署向け案件一式。下書きと送信元IPは含まれません。外部参照の実体はShokaiにもこのZIPにもありません。ハッシュなしは内容未固定、ハッシュは申告値でサーバ未検証です。" +
			"事故対応で非表示の内容は非表示の記録だけです。履歴は案件に記録された監査行です。",
		Case:      toCaseJSON(c),
		Questions: []questionJSON{}, Recipients: []recipientJSON{}, Answers: []answerJSON{},
		Attachments: []attachmentJSON{}, Comments: []commentJSON{}, Threads: []commentJSON{},
		DeadlineChanges: []map[string]any{}, Extensions: []map[string]any{}, Watchers: []map[string]any{},
		History: []auditJSON{}, Organizations: []orgJSON{}}
	for _, q := range questions {
		pkg.Questions = append(pkg.Questions, toQuestionJSON(q))
	}
	recByID := map[int64]model.Recipient{}
	for _, rec := range recipients {
		recByID[rec.ID] = rec
		pkg.Recipients = append(pkg.Recipients, toRecipientJSON(rec))
	}
	for _, a := range answers {
		pkg.Answers = append(pkg.Answers, toAnswerJSON(a))
	}
	pkg.FormSubmissions = formSubmissionJSONs(c, recipients, forms, user)
	pkg.Submissions = submissionJSONs(c, recipients, subs, user)
	pkg.FinalSubmissions = finalSubmissionJSONs(c, finals, user)
	for _, a := range attachments {
		pkg.Attachments = append(pkg.Attachments, toAttachmentJSON(a))
	}
	for _, cm := range comments {
		pkg.Comments = append(pkg.Comments, toCommentJSON(cm))
	}
	for _, cm := range threads {
		pkg.Threads = append(pkg.Threads, toCommentJSON(cm))
	}
	for _, d := range changes {
		pkg.DeadlineChanges = append(pkg.DeadlineChanges, map[string]any{
			"id": d.ID, "old_deadline": model.DeadlineText(d.OldDeadline, d.OldDeadlineTime),
			"new_deadline": model.DeadlineText(d.NewDeadline, d.NewDeadlineTime),
			"changed_by":   d.ChangedByName, "reason": d.Reason, "source": d.Source,
			"created_at": formatTimeJSON(d.CreatedAt)})
	}
	for _, e := range extensions {
		pkg.Extensions = append(pkg.Extensions, map[string]any{
			"id": e.ID, "case_recipient_id": e.CaseRecipientID, "recipient": e.RecipientOrgName,
			"requested_deadline": e.RequestedDeadline, "reason": e.Reason, "status": e.Status,
			"requested_by": e.RequestedByName, "decided_by": e.DecidedByName,
			"decision_note": e.DecisionNote, "created_at": formatTimeJSON(e.CreatedAt)})
	}
	for _, wt := range watchers {
		pkg.Watchers = append(pkg.Watchers, map[string]any{"user_id": wt.UserID,
			"name": wt.UserName, "org": wt.OrgName, "added_by": wt.AddedByName,
			"created_at": formatTimeJSON(wt.CreatedAt)})
	}
	for _, e := range logs {
		pkg.History = append(pkg.History, toAuditJSON(e)) // no source IP
	}
	orgs, _ := srv.store.ListOrganizations()
	histories, _ := srv.store.OrganizationNameHistories()
	want := map[int64]bool{c.SenderOrgID: true, c.OwnerOrgID: true}
	for _, rec := range recipients {
		want[rec.OrgID] = true
	}
	for _, o := range orgs {
		if want[o.ID] {
			pkg.Organizations = append(pkg.Organizations, toOrgJSON(o, histories))
		}
	}
	caseJSONBody, err := json.MarshalIndent(pkg, "", "  ")
	if err != nil {
		return nil, nil, err
	}

	var items []zipItem
	addGenerated := func(name, kind string, body []byte) {
		sum := sha256.Sum256(body)
		items = append(items, zipItem{name: name, kind: kind, body: body,
			sha: hex.EncodeToString(sum[:]), size: int64(len(body))})
	}
	addGenerated("case.json", "案件JSON（全記録）", caseJSONBody)
	addGenerated("case.csv", "案件CSV", csvBytes([][]string{
		{"UID", "種類", "回答方法", "件名", "発出元", "取りまとめ部署", "担当者", "内部期限", "回答・提出期限", "ファイルの受け渡し", "ステータス", "ステータス理由", "文書・依頼番号", "根拠・参考", "発出日"},
		{c.UID(), c.KindLabel(), c.ResponseMethodLabel(), c.Title, c.SenderOrgName, c.OwnerOrgName, c.OwnerName,
			c.InternalDeadlineText(), c.DeadlineText(), c.FileHandoffLabel(),
			model.CaseStatusLabel(c.Direction, c.Status), c.StatusReason, c.DocNumber, c.Basis, c.SentDate}}))

	rows := [][]string{{"担当先ID", "担当部署・外部組織", "担当者", "ステータス", "ステータス理由", "回答日時", "例外期限", "例外期限の理由", "例外期限の記録者"}}
	for _, rec := range recipients {
		rows = append(rows, []string{fmt.Sprint(rec.ID), rec.OrgName, rec.AssignedUserName,
			model.RecipientStatusLabel(rec.Status), rec.StatusReason, rec.RespondedAt,
			model.DeadlineText(rec.DeadlineOverride, rec.DeadlineOverrideTime), rec.DeadlineOverrideReason, rec.DeadlineOverrideByName})
	}
	addGenerated("recipients.csv", "担当先CSV", csvBytes(rows))

	rows = [][]string{{"日時（日本時間）", "操作ユーザー", "操作", "詳細"}}
	for _, e := range logs {
		rows = append(rows, []string{e.CreatedAt.In(jst).Format("2006-01-02 15:04:05"), e.ActorName, e.Action, e.Detail})
	}
	addGenerated("history.csv", "履歴・監査CSV", csvBytes(rows))

	rows = [][]string{{"区分", "担当先", "日時（日本時間）", "投稿者", "本文・非表示の記録"}}
	for _, cm := range comments {
		kind := "コメント"
		if cm.Kind == model.CommentNotice {
			kind = "共通連絡"
		}
		rows = append(rows, []string{kind, "", cm.CreatedAt.In(jst).Format("2006-01-02 15:04"), cm.AuthorName, commentText(cm)})
	}
	for _, cm := range threads {
		rows = append(rows, []string{"質疑", cm.RecipientOrgName, cm.CreatedAt.In(jst).Format("2006-01-02 15:04"), cm.AuthorName, commentText(cm)})
	}
	addGenerated("comments.csv", "コメント・共通連絡・質疑CSV", csvBytes(rows))

	rows = [][]string{{"担当先", "版", "提出者・登録者", "提出・登録日時", "代理入力", "受領日時", "受領手段", "訂正理由", "旧記録", "項目", "値"}}
	for _, v := range forms {
		legacy := ""
		if v.Legacy {
			legacy = "旧記録（移行時点の現在値。提出者・日時・それ以前の版は不明）"
		}
		for _, q := range questions {
			val, ok := v.Values[q.ID]
			if !ok {
				continue
			}
			rows = append(rows, []string{recByID[v.CaseRecipientID].OrgName, fmt.Sprint(v.Version), v.SubmittedByName,
				formatTimeCSV(v.CreatedAt), map[bool]string{true: "代理入力", false: ""}[v.Proxy],
				formatTimeCSV(v.ReceivedAt), v.ReceivedMethodLabel(), v.CorrectionReason, legacy,
				fmt.Sprintf("%d. %s", q.Position, q.Label), val})
		}
	}
	if c.IsForm() {
		addGenerated("form_versions.csv", "画面入力の全版CSV", csvBytes(rows))
	}

	// Files on disk. Every live file is checked and hashed before
	// any header is sent.
	var problems []string
	addDisk := func(name, kind, storage, recorded, note string) {
		path := srv.store.AttachmentFilePath(id, storage)
		f, err := os.Open(path)
		if err != nil {
			problems = append(problems, name+"（サーバ上にありません）")
			return
		}
		h := sha256.New()
		n, err := io.Copy(h, f)
		f.Close()
		if err != nil {
			problems = append(problems, name+"（読めません）")
			return
		}
		sha := hex.EncodeToString(h.Sum(nil))
		if recorded != "" && recorded != sha {
			problems = append(problems, name+"（記録されたSHA-256と一致しません）")
			return
		}
		items = append(items, zipItem{name: name, kind: kind, disk: path, sha: sha, recorded: recorded, size: n, note: note})
	}
	for _, a := range attachments {
		if !a.DeletedAt.IsZero() {
			note := fmt.Sprintf("添付ID %d／削除 %s（削除の記録のみ）", a.ID, formatTimeCSV(a.DeletedAt))
			items = append(items, zipItem{kind: a.KindLabel() + "（削除済み・ZIPに実体なし）", note: note})
			continue
		}
		if a.IsExternal() {
			items = append(items, zipItem{kind: a.KindLabel() + "・" + externalReferenceKind(a.Reference()),
				note: fmt.Sprintf("添付ID %d／%s／実体はこのZIPにありません", a.ID, externalReferenceText(a.Reference()))})
			continue
		}
		dir := "attachments/reference"
		switch {
		case a.IsCurrentTemplate():
			dir = "attachments/template-current"
		case a.IsOldTemplate():
			dir = "attachments/template-old"
		case a.Kind == model.AttachmentOriginal:
			dir = "attachments/original"
		}
		note := a.SupersededReason
		addDisk(fmt.Sprintf("%s/%d_%s", dir, a.ID, safeZIPPart(a.FileName)), a.KindLabel(), a.StorageName, a.SHA256, note)
	}
	for _, v := range subs {
		rec := recByID[v.CaseRecipientID]
		base := fmt.Sprintf("submissions/%d_%s/v%d", rec.ID, safeZIPPart(rec.OrgName), v.Version)
		for _, f := range v.Files {
			if f.IsHidden() {
				items = append(items, zipItem{kind: "提出ファイル（" + hiddenText(f.AccidentHiding) + "）",
					note: fmt.Sprintf("%s 第%d版 提出ファイルID %d", rec.OrgName, v.Version, f.ID)})
				continue
			}
			addDisk(fmt.Sprintf("%s/%d_%s", base, f.ID, safeZIPPart(f.FileName)), "提出ファイル", f.StorageName, f.SHA256,
				fmt.Sprintf("%s 第%d版%s", rec.OrgName, v.Version, map[bool]string{true: "／前版から引き継ぎ", false: ""}[f.Carried]))
		}
		for _, l := range v.Links {
			if l.IsHidden() {
				items = append(items, zipItem{kind: "提出外部参照（" + hiddenText(l.AccidentHiding) + "）",
					note: fmt.Sprintf("%s 第%d版 提出外部参照ID %d", rec.OrgName, v.Version, l.ID)})
				continue
			}
			items = append(items, zipItem{kind: "提出・" + externalReferenceKind(l.ExternalFileReference),
				note: fmt.Sprintf("%s 第%d版 提出外部参照ID %d%s／%s／実体はこのZIPにありません", rec.OrgName, v.Version, l.ID, map[bool]string{true: "／前版から引き継ぎ", false: ""}[l.Carried], externalReferenceText(l.ExternalFileReference))})
		}
	}
	for _, v := range finals {
		for _, f := range v.Files {
			if f.IsHidden() {
				items = append(items, zipItem{kind: "最終提出ファイル（" + hiddenText(f.AccidentHiding) + "）",
					note: fmt.Sprintf("第%d版 最終提出ファイルID %d", v.Version, f.ID)})
				continue
			}
			addDisk(fmt.Sprintf("final-submission/v%d/%d_%s", v.Version, f.ID, safeZIPPart(f.FileName)),
				"最終提出ファイル", f.StorageName, f.SHA256,
				fmt.Sprintf("%sに%sで提出／文書・依頼番号 %s", formatTimeCSV(v.SubmittedAt), v.MethodLabel(), v.DocNumber))
		}
		for _, l := range v.Links {
			if l.IsHidden() {
				items = append(items, zipItem{kind: "最終提出外部参照（" + hiddenText(l.AccidentHiding) + "）",
					note: fmt.Sprintf("第%d版 最終提出外部参照ID %d", v.Version, l.ID)})
				continue
			}
			items = append(items, zipItem{kind: "最終提出・" + externalReferenceKind(l.ExternalFileReference),
				note: fmt.Sprintf("第%d版 最終提出外部参照ID %d／%s／実体はこのZIPにありません", v.Version, l.ID, externalReferenceText(l.ExternalFileReference))})
		}
	}
	return items, problems, nil
}

// zipManifestRows is the shared manifest: one line per item, the
// computed and recorded hashes in separate columns, plus the
// manifest itself (which cannot carry its own hash).
func zipManifestRows(items []zipItem) [][]string {
	manifest := [][]string{{"ZIP内パス", "種別", "SHA-256（ZIP作成時に計算）", "記録されたSHA-256（登録時。空欄は未記録で、計算値が登録時の中身を証明するものではありません）", "サイズ", "備考"}}
	for _, it := range items {
		size := ""
		if it.name != "" {
			size = fmt.Sprint(it.size)
		}
		manifest = append(manifest, []string{it.name, it.kind, it.sha, it.recorded, size, it.note})
	}
	return append(manifest, []string{"manifest.csv", "この一覧（自身のハッシュは含みません）", "", "", "", ""})
}

// writeZIPItems streams manifest.csv and every named item.
func writeZIPItems(w http.ResponseWriter, items []zipItem) {
	zw := zip.NewWriter(w)
	if f, err := zw.Create("manifest.csv"); err == nil {
		_, _ = f.Write(csvBytes(zipManifestRows(items)))
	}
	for _, it := range items {
		if it.name == "" {
			continue
		}
		out, err := zw.Create(it.name)
		if err != nil {
			continue
		}
		if it.disk == "" {
			_, _ = out.Write(it.body)
			continue
		}
		body, err := os.Open(it.disk)
		if err != nil {
			continue // checked above; a race here cannot be reported mid-stream
		}
		_, _ = io.Copy(out, body)
		body.Close()
	}
	_ = zw.Close()
}
