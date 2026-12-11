package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shokai/internal/model"
)

func TestNextEditionPreviewAndCarryOver(t *testing.T) {
	st := newTestStore(t)
	a := mkOrg(t, st, "取りまとめ", "a", "internal", 0)
	b := mkOrg(t, st, "回答課", "b", "internal", 0)
	c := mkOrg(t, st, "廃止課", "c", "internal", 0)
	d := mkOrg(t, st, "後継課", "d", "internal", 0)
	e := mkOrg(t, st, "後継なし課", "e", "internal", 0)
	f := mkOrg(t, st, "新設課", "f", "internal", 0)
	g := mkOrg(t, st, "前からある課", "g", "internal", 0)
	h := mkOrg(t, st, "復活課", "h", "internal", 0)
	creator := mkUser(t, st, a, "作成者", "creator@x", "staff")
	oldOwner := mkUser(t, st, a, "前担当", "old@x", "staff")
	approver := mkUser(t, st, a, "前承認者", "ap@x", "staff")
	bUser := mkUser(t, st, b, "B担当", "b@x", "staff")
	cUser := mkUser(t, st, c, "C担当", "c@x", "staff")
	watcher := mkUser(t, st, g, "関係者", "watch@x", "viewer")
	deadWatcher := mkUser(t, st, g, "退職関係者", "dw@x", "staff")
	goneWatcher := mkUser(t, st, e, "廃止部署関係者", "gw@x", "staff")

	id, err := st.CreateCase(NewCase{Kind: "internal", Title: "令和8年度調査", SenderOrgID: a, OwnerOrgID: a,
		OwnerUserID: oldOwner, ApproverUserID: approver, Status: "sent", Deadline: "2026-12-20",
		RecipientOrg: []int64{b, c, e}, ResponseMethod: model.ResponseForm,
		Questions: []model.Question{{Label: "数", Type: "number"}}})
	if err != nil {
		t.Fatal(err)
	}
	// The previous edition is old; F is new since, H reactivated
	// since, G existed and was not asked.
	_, _ = st.db.Exec(`UPDATE cases SET created_at='2026-01-01T00:00:00Z' WHERE id=?`, id)
	_, _ = st.db.Exec(`UPDATE organizations SET created_at='2025-01-01T00:00:00Z', activated_at='2025-01-01T00:00:00Z'`)
	_, _ = st.db.Exec(`UPDATE organizations SET created_at='2026-06-01T00:00:00Z', activated_at='2026-06-01T00:00:00Z' WHERE id=?`, f)
	_, _ = st.db.Exec(`UPDATE organizations SET activated_at='2026-06-01T00:00:00Z' WHERE id=?`, h)
	recs, _ := st.ListRecipients(id)
	_ = st.AssignRecipientUser(recs[0].ID, bUser)
	_ = st.AssignRecipientUser(recs[1].ID, cUser)
	// What must never cross.
	qs, _ := st.ListQuestions(id)
	_ = st.SaveAnswers(recs[0].ID, map[int64]string{qs[0].ID: "42"})
	_, _ = st.CreateSubmission(recs[0].ID, bUser, "提出", false, nil, []model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{Location: "https://example.jp/x"}}})
	_, _ = st.AddComment(id, creator, "コメント")
	_, _ = st.AddNotice(id, creator, "共通連絡")
	_, _ = st.AddAssignmentComment(id, recs[0].ID, bUser, "質疑")
	if _, err := st.RecordReminders(id, []int64{recs[1].ID}, creator, model.ReminderMail, ""); err != nil {
		t.Fatal(err)
	}
	_ = st.Audit(creator, "case.test", "case", id, "前回の履歴")
	for _, uid := range []int64{watcher, deadWatcher, goneWatcher} {
		_, _ = st.AddWatcher(id, uid, creator)
	}
	// Templates: one current with bytes, one missing, and every
	// kind that must stay behind.
	write := func(name, body string) string {
		p := st.AttachmentFilePath(id, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return name
	}
	current, _ := st.CreateAttachment(model.Attachment{CaseID: id, FileName: "様式.csv", StorageName: write("cur", "form-bytes"), Size: 10, Kind: model.AttachmentTemplate, TemplateState: model.TemplateCurrent, UploadedBy: oldOwner})
	missing, _ := st.CreateAttachment(model.Attachment{CaseID: id, FileName: "欠落.csv", StorageName: "missing", Size: 3, Kind: model.AttachmentTemplate, TemplateState: model.TemplateCurrent})
	_, _ = st.CreateAttachment(model.Attachment{CaseID: id, FileName: "旧.csv", StorageName: write("old", "old"), Size: 3, Kind: model.AttachmentTemplate, TemplateState: model.TemplateOld, SupersededReason: "差し替え"})
	_, _ = st.CreateAttachment(model.Attachment{CaseID: id, FileName: "原本.pdf", StorageName: write("orig", "orig"), Size: 4, Kind: model.AttachmentOriginal})
	_, _ = st.CreateAttachment(model.Attachment{CaseID: id, FileName: "参考.pdf", StorageName: write("ref", "ref"), Size: 3, Kind: model.AttachmentReference})
	deleted, _ := st.CreateAttachment(model.Attachment{CaseID: id, FileName: "削除.csv", StorageName: write("del", "del"), Size: 3, Kind: model.AttachmentTemplate, TemplateState: model.TemplateCurrent})
	_, _ = st.db.Exec(`UPDATE attachments SET deleted_at=? WHERE id=?`, Now(), deleted)

	// The world moves: B renamed, C abolished into D with its person,
	// E abolished with nobody, owner/approver/watcher disabled.
	bo, _ := st.GetOrganization(b)
	bo.Name = "回答政策課"
	_ = st.UpdateOrganizationFullBy(creator, bo)
	_, _ = st.db.Exec(`UPDATE users SET org_id=? WHERE id=?`, d, cUser)
	_, _ = st.db.Exec(`UPDATE organizations SET active=0, successor_org_id=? WHERE id=?`, d, c)
	_, _ = st.db.Exec(`UPDATE organizations SET active=0 WHERE id=?`, e)
	for _, uid := range []int64{oldOwner, approver, deadWatcher} {
		_ = st.SetUserDisabled(uid, true)
	}

	p, err := st.PlanNextEdition(id, creator)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(p.Warnings, "\n")
	if !strings.Contains(joined, "前担当") || !strings.Contains(joined, "前承認者") || p.DefaultOwnerID != creator || p.ApproverID != 0 {
		t.Fatalf("owner warnings %+v", p)
	}
	if len(p.Recipients) != 3 || p.Recipients[0].DefaultAction != NextKeep ||
		!strings.Contains(strings.Join(p.Recipients[0].Warnings, ""), "回答課") ||
		p.Recipients[1].DefaultAction != NextSuccessor || p.Recipients[1].Successor.ID != d ||
		!p.Recipients[1].AssigneeValidSuccessor || p.Recipients[2].DefaultAction != "" {
		t.Fatalf("recipient plan %+v", p.Recipients)
	}
	var newIDs []int64
	for _, o := range p.NewUnits {
		newIDs = append(newIDs, o.ID)
	}
	if len(newIDs) != 2 || newIDs[0] != f && newIDs[1] != f {
		t.Fatalf("new units %v (G=%d must not nag)", newIDs, g)
	}
	for _, o := range p.NewUnits {
		if o.ID == g || o.ID == d {
			t.Fatalf("new units include %d", o.ID)
		}
	}
	if len(p.Templates) != 2 || p.Templates[0].Missing || !p.Templates[1].Missing {
		t.Fatalf("templates %+v", p.Templates)
	}
	valid := 0
	for _, w := range p.Watchers {
		if w.Valid {
			valid++
		}
	}
	if len(p.Watchers) != 3 || valid != 1 {
		t.Fatalf("watchers %+v", p.Watchers)
	}

	choices := NextEditionChoices{OwnerUserID: creator, ExpectedPrint: p.Fingerprint(),
		RecipientActions: map[int64]string{recs[0].ID: NextKeep, recs[1].ID: NextSuccessor, recs[2].ID: NextDrop},
		AddOrgIDs:        []int64{f}, WatcherUserIDs: []int64{watcher}, TemplateIDs: []int64{current}}
	// Invalid people and files cannot be chosen, even by hand.
	bad := choices
	bad.WatcherUserIDs = []int64{deadWatcher}
	if _, err := st.CreateNextEditionWithChoices(id, creator, bad); !errors.Is(err, ErrNextEditionChoice) {
		t.Fatalf("disabled watcher %v", err)
	}
	bad = choices
	bad.TemplateIDs = []int64{missing}
	if _, err := st.CreateNextEditionWithChoices(id, creator, bad); !errors.Is(err, ErrNextEditionChoice) {
		t.Fatalf("missing template %v", err)
	}
	bad = choices
	bad.RecipientActions = map[int64]string{recs[0].ID: NextKeep}
	if _, err := st.CreateNextEditionWithChoices(id, creator, bad); !errors.Is(err, ErrNextEditionChoice) {
		t.Fatalf("undecided recipient %v", err)
	}
	bad = choices
	bad.OwnerUserID = oldOwner
	if _, err := st.CreateNextEditionWithChoices(id, creator, bad); !errors.Is(err, ErrNextEditionChoice) {
		t.Fatalf("disabled owner %v", err)
	}
	// Stale preview: a recipient is renamed again.
	bo, _ = st.GetOrganization(b)
	bo.Name = "回答総合課"
	_ = st.UpdateOrganizationFullBy(creator, bo)
	if _, err := st.CreateNextEditionWithChoices(id, creator, choices); !errors.Is(err, ErrNextEditionStale) {
		t.Fatalf("stale %v", err)
	}
	p, _ = st.PlanNextEdition(id, creator)
	choices.ExpectedPrint = p.Fingerprint()
	next, err := st.CreateNextEditionWithChoices(id, creator, choices)
	if err != nil {
		t.Fatal(err)
	}
	nc, _ := st.GetCase(next)
	if nc.OwnerUserID != creator || nc.ApproverUserID != 0 || nc.PreviousCaseID != id || nc.Status != model.CaseDraft {
		t.Fatalf("next %+v", nc)
	}
	nr, _ := st.ListRecipients(next)
	if len(nr) != 3 || nr[0].OrgID != b || nr[0].AssignedUserID != bUser ||
		nr[1].OrgID != d || nr[1].AssignedUserID != cUser || nr[2].OrgID != f || nr[2].AssignedUserID != 0 {
		t.Fatalf("next recipients %+v", nr)
	}
	if w, _ := st.ListWatchers(next); len(w) != 1 || w[0].UserID != watcher {
		t.Fatalf("next watchers %+v", w)
	}
	atts, _ := st.ListAttachments(next)
	if len(atts) != 1 || !atts[0].IsCurrentTemplate() || atts[0].StorageName == "cur" || atts[0].ReplacesAttachmentID != 0 {
		t.Fatalf("next attachments %+v", atts)
	}
	if body, err := os.ReadFile(st.AttachmentFilePath(next, atts[0].StorageName)); err != nil || string(body) != "form-bytes" {
		t.Fatalf("copied bytes %q %v", body, err)
	}
	// One row owns one file: deleting the new edition's form leaves
	// the previous edition's untouched.
	_, _ = st.db.Exec(`UPDATE attachments SET deleted_at=? WHERE id=?`, Now(), atts[0].ID)
	if cur, _ := st.ListCurrentTemplates(id); len(cur) != 2 {
		t.Fatalf("source templates touched %+v", cur)
	}
	if subs, _ := st.ListSubmissionsForCase(next); len(subs) != 0 {
		t.Fatalf("submissions copied %+v", subs)
	}
	if comments, _ := st.ListComments(next); len(comments) != 0 {
		t.Fatalf("comments copied %+v", comments)
	}
	if answers, _ := st.CaseAnswers(next); len(answers) != 0 {
		t.Fatalf("answers copied %+v", answers)
	}
	var reminders, threads int
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM reminders r JOIN case_recipients cr ON cr.id=r.assignment_id WHERE cr.case_id=?`, next).Scan(&reminders)
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM comments WHERE case_id=?`, next).Scan(&threads)
	if reminders != 0 || threads != 0 {
		t.Fatalf("reminders/threads copied %d %d", reminders, threads)
	}
	logs, _ := st.ListAuditForCase(next)
	if len(logs) != 1 || logs[0].Action != "case.next_edition_carry" || !strings.Contains(logs[0].Detail, "後継課") {
		t.Fatalf("next history %+v", logs)
	}
	// Ordinary duplication still carries no template or watcher.
	dup, err := st.DuplicateCase(id, creator)
	if err != nil {
		t.Fatal(err)
	}
	if atts, _ := st.ListAttachments(dup); len(atts) != 0 {
		t.Fatalf("duplicate templates %+v", atts)
	}
	if w, _ := st.ListWatchers(dup); len(w) != 0 {
		t.Fatalf("duplicate watchers %+v", w)
	}
}

func TestNextEditionKeepAbolishedAndValidOwner(t *testing.T) {
	st := newTestStore(t)
	a := mkOrg(t, st, "A", "a", "internal", 0)
	b := mkOrg(t, st, "B", "b", "internal", 0)
	owner := mkUser(t, st, a, "担当", "o@x", "staff")
	creator := mkUser(t, st, a, "作成者", "c@x", "staff")
	id, _ := st.CreateCase(NewCase{Kind: "internal", Title: "令和8年度", SenderOrgID: a, OwnerOrgID: a,
		OwnerUserID: owner, Status: "closed", RecipientOrg: []int64{b}})
	_, _ = st.db.Exec(`UPDATE organizations SET active=0 WHERE id=?`, b)
	p, err := st.PlanNextEdition(id, creator)
	if err != nil || p.DefaultOwnerID != owner || p.Recipients[0].DefaultAction != "" {
		t.Fatalf("plan %+v %v", p, err)
	}
	recs, _ := st.ListRecipients(id)
	next, err := st.CreateNextEditionWithChoices(id, creator, NextEditionChoices{
		OwnerUserID: owner, ExpectedPrint: p.Fingerprint(),
		RecipientActions: map[int64]string{recs[0].ID: NextKeep}})
	if err != nil {
		t.Fatal(err)
	}
	if nr, _ := st.ListRecipients(next); len(nr) != 1 || nr[0].OrgID != b || nr[0].OrgActive {
		t.Fatalf("explicit keep %+v", nr)
	}
	if _, err := st.PlanNextEdition(id, creator); !errors.Is(err, ErrNextEditionExists) {
		t.Fatalf("second plan %v", err)
	}
}
