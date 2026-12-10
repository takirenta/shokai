package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"shokai/internal/model"
)

func mkOrg(t *testing.T, st *Store, name, code, kind string, parent int64) int64 {
	t.Helper()
	id, err := st.CreateOrganizationFull(model.Organization{Name: name, Code: code, Kind: kind, ParentID: parent, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func mkUser(t *testing.T, st *Store, org int64, name, login, role string) int64 {
	t.Helper()
	id, err := st.CreateUser(org, name, login, role, "x", false)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRestructuringTransferHistoryAndPrivacy(t *testing.T) {
	st := newTestStore(t)
	parent := mkOrg(t, st, "部", "p", "internal", 0)
	old := mkOrg(t, st, "旧課", "old", "internal", parent)
	child := mkOrg(t, st, "係", "child", "internal", old)
	succ := mkOrg(t, st, "新課", "succ", "internal", parent)
	other := mkOrg(t, st, "他課", "other", "internal", parent)
	ext := mkOrg(t, st, "省", "ext", "external", 0)
	admin := mkUser(t, st, other, "管理者", "admin@x", "admin")
	worker := mkUser(t, st, old, "担当", "w@x", "staff")
	disabled := mkUser(t, st, old, "退職", "d@x", "staff")
	_ = st.SetUserDisabled(disabled, true)
	otherUser := mkUser(t, st, other, "他担当", "o@x", "staff")

	mk := func(nc NewCase) int64 {
		id, err := st.CreateCase(nc)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	open := mk(NewCase{Kind: "internal", Title: "秘密の件名", SenderOrgID: old, OwnerOrgID: old, OwnerUserID: worker, Status: "sent", RecipientOrg: []int64{other}})
	draft := mk(NewCase{Kind: "internal", Title: "下書き", SenderOrgID: old, OwnerOrgID: old, OwnerUserID: disabled, Status: "draft", RecipientOrg: []int64{other}})
	closed := mk(NewCase{Kind: "internal", Title: "終了", SenderOrgID: old, OwnerOrgID: old, OwnerUserID: worker, Status: "closed", RecipientOrg: []int64{other}})
	incoming := mk(NewCase{Kind: "external_incoming", Title: "受照会", SenderOrgID: ext, OwnerOrgID: old, OwnerUserID: worker, Status: "in_progress", RecipientOrg: []int64{old, other}})
	blockedOwned := mk(NewCase{Kind: "internal", Title: "衝突", SenderOrgID: old, OwnerOrgID: old, Status: "sent", RecipientOrg: []int64{succ}})
	recOpen := mk(NewCase{Kind: "internal", Title: "担当先", SenderOrgID: other, OwnerOrgID: other, OwnerUserID: otherUser, Status: "sent", RecipientOrg: []int64{old}})
	recDone := mk(NewCase{Kind: "internal", Title: "完了行", SenderOrgID: other, OwnerOrgID: other, Status: "sent", RecipientOrg: []int64{old}})
	recBlocked := mk(NewCase{Kind: "internal", Title: "行衝突", SenderOrgID: other, OwnerOrgID: other, Status: "sent", RecipientOrg: []int64{old, succ}})
	recClosed := mk(NewCase{Kind: "internal", Title: "閉じた担当先", SenderOrgID: other, OwnerOrgID: other, Status: "closed", RecipientOrg: []int64{old}})
	senderOnly := mk(NewCase{Kind: "internal", Title: "旧データ", SenderOrgID: old, OwnerOrgID: other, Status: "sent", RecipientOrg: []int64{succ}})
	recs, _ := st.ListRecipients(recOpen)
	_ = st.AssignRecipientUser(recs[0].ID, worker)
	doneRecs, _ := st.ListRecipients(recDone)
	_ = st.UpdateRecipientStatus(doneRecs[0].ID, model.RecipientDone)
	_, _ = st.AddWatcher(recOpen, worker, admin)
	_, _ = st.db.Exec(`INSERT INTO sessions(id,user_id,csrf_token) VALUES('s1',?,'c')`, worker)

	// Successor validation: self, descendant, external, inactive.
	for _, bad := range []int64{old, child, ext} {
		if _, err := st.PreviewRestructuring(old, RestructuringOptions{SuccessorID: bad}); !errors.Is(err, ErrInvalidSuccessor) {
			t.Fatalf("successor %d: %v", bad, err)
		}
	}
	inactive := mkOrg(t, st, "廃止済", "gone", "internal", parent)
	_, _ = st.db.Exec(`UPDATE organizations SET active=0 WHERE id=?`, inactive)
	if _, err := st.PreviewRestructuring(old, RestructuringOptions{SuccessorID: inactive}); !errors.Is(err, ErrInvalidSuccessor) {
		t.Fatalf("inactive successor %v", err)
	}
	if _, err := st.PreviewRestructuring(old, RestructuringOptions{SuccessorID: parent}); err != nil {
		t.Fatalf("ancestor successor refused: %v", err)
	}

	opts := RestructuringOptions{SuccessorID: succ, TransferUsers: true, TransferOwned: true,
		TransferRecipients: true, ChildMode: "successor"}
	p, err := st.PreviewRestructuring(old, opts)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprintf("%+v", p), "秘密の件名") {
		t.Fatal("preview carries a case title")
	}
	if p.EnabledUsers != 1 || p.DisabledUsers != 1 || p.WatcherCount != 1 ||
		p.OpenOwned != 4 || p.OwnedBlocked != 1 || p.OpenSenderOnly != 1 ||
		p.OpenRecipients != 3 || p.RecipientsBlocked != 1 || p.TerminalOwned != 1 || p.PastRecipientRows != 2 {
		t.Fatalf("preview counts %+v", p)
	}
	// No watcher decision, and blocked rows without leave-blocked: no write.
	opts.ExpectedFingerprint = p.Fingerprint()
	if _, err := st.ApplyRestructuring(admin, old, opts); !errors.Is(err, ErrRestructuringChoice) {
		t.Fatalf("missing choices %v", err)
	}
	opts.WatcherAction = "keep"
	if _, err := st.ApplyRestructuring(admin, old, opts); !errors.Is(err, ErrRestructuringStale) {
		t.Fatalf("changed choices should be a new preview: %v", err)
	}
	p, _ = st.PreviewRestructuring(old, opts)
	opts.ExpectedFingerprint = p.Fingerprint()
	if _, err := st.ApplyRestructuring(admin, old, opts); !errors.Is(err, ErrRestructuringChoice) {
		t.Fatalf("blocked not decided %v", err)
	}
	// Stale: a case closes after the preview.
	_ = st.UpdateCaseStatus(draft, model.CaseCancelled)
	opts.LeaveBlocked = true
	if _, err := st.ApplyRestructuring(admin, old, opts); !errors.Is(err, ErrRestructuringStale) {
		t.Fatalf("stale %v", err)
	}
	_ = st.UpdateCaseStatus(draft, model.CaseDraft)
	p, _ = st.PreviewRestructuring(old, opts)
	opts.ExpectedFingerprint = p.Fingerprint()
	if _, err := st.ApplyRestructuring(admin, old, opts); err != nil {
		t.Fatal(err)
	}

	unit, _ := st.GetOrganization(old)
	if unit.Active || unit.SuccessorOrgID != succ || unit.SuccessorName == "" || unit.DeactivatedAt.IsZero() {
		t.Fatalf("unit %+v", unit)
	}
	if c, _ := st.GetOrganization(child); c.ParentID != succ || !strings.Contains(c.Path, "新課／係") {
		t.Fatalf("child %+v", c)
	}
	if u, _ := st.GetUser(worker); u.OrgID != succ {
		t.Fatalf("worker %+v", u)
	}
	if u, _ := st.GetUser(disabled); u.OrgID != old {
		t.Fatalf("disabled moved %+v", u)
	}
	var sessions int
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE user_id=?`, worker).Scan(&sessions)
	if sessions != 0 {
		t.Fatal("transferred user's session kept")
	}
	if w, _ := st.ListWatchers(recOpen); len(w) != 1 {
		t.Fatalf("explicit keep dropped watcher %+v", w)
	}
	for id, want := range map[int64][2]int64{
		open: {succ, succ}, draft: {succ, succ}, closed: {old, old},
		incoming: {ext, succ}, blockedOwned: {old, old}, senderOnly: {old, other},
	} {
		c, _ := st.GetCase(id)
		if c.SenderOrgID != want[0] || c.OwnerOrgID != want[1] {
			t.Errorf("case %d sender/owner %d/%d want %v", id, c.SenderOrgID, c.OwnerOrgID, want)
		}
	}
	if c, _ := st.GetCase(open); c.OwnerUserID != worker {
		t.Fatalf("moved owner lost %+v", c)
	}
	if c, _ := st.GetCase(draft); c.OwnerUserID != 0 {
		t.Fatalf("disabled owner kept %+v", c)
	}
	if c, _ := st.GetCase(closed); c.OwnerUserID != worker {
		t.Fatalf("closed history rewritten %+v", c)
	}
	rowOrg := func(caseID int64) []model.Recipient { r, _ := st.ListRecipients(caseID); return r }
	if r := rowOrg(recOpen); r[0].OrgID != succ || r[0].AssignedUserID != worker {
		t.Fatalf("recipient row %+v", r)
	}
	if r := rowOrg(recDone); r[0].OrgID != old {
		t.Fatalf("done row rewritten %+v", r)
	}
	if r := rowOrg(recClosed); r[0].OrgID != old {
		t.Fatalf("terminal row rewritten %+v", r)
	}
	if r := rowOrg(recBlocked); r[0].OrgID != old {
		t.Fatalf("blocked row merged %+v", r)
	}
	if r := rowOrg(incoming); r[0].OrgID != succ {
		t.Fatalf("incoming own row %+v", r)
	}
	// Visibility follows the transfer, not the successor pointer.
	if _, err := st.GetCaseVisible(open, succ, worker); err != nil {
		t.Fatalf("successor cannot read transferred case: %v", err)
	}
	if _, err := st.GetCaseVisible(closed, succ, worker); err == nil {
		t.Fatal("successor inherited a closed case")
	}
	logs, _ := st.ListAuditForCase(open)
	if len(logs) != 1 || !strings.Contains(logs[0].Detail, "旧課") || !strings.Contains(logs[0].Detail, "新課") {
		t.Fatalf("case history %+v", logs)
	}
}

func TestRestructuringRollbackAndNoSuccessor(t *testing.T) {
	st := newTestStore(t)
	old := mkOrg(t, st, "旧", "old", "internal", 0)
	succ := mkOrg(t, st, "新", "succ", "internal", 0)
	other := mkOrg(t, st, "他", "other", "internal", 0)
	worker := mkUser(t, st, old, "担当", "w@x", "staff")
	id, _ := st.CreateCase(NewCase{Kind: "internal", Title: "x", SenderOrgID: old, OwnerOrgID: old,
		OwnerUserID: worker, Status: "sent", RecipientOrg: []int64{other}})
	// Fail the final audit row: the whole transaction, user and
	// case included, must roll back.
	if _, err := st.db.Exec(`CREATE TRIGGER fail_restructure BEFORE INSERT ON audit_log
		WHEN NEW.action='admin.org_restructure' BEGIN SELECT RAISE(ABORT,'no'); END`); err != nil {
		t.Fatal(err)
	}
	opts := RestructuringOptions{SuccessorID: succ, TransferUsers: true, TransferOwned: true}
	if _, err := st.ApplyRestructuring(0, old, opts); err == nil {
		t.Fatal("trigger did not fail")
	}
	if o, _ := st.GetOrganization(old); !o.Active || o.SuccessorOrgID != 0 {
		t.Fatalf("org written on rollback %+v", o)
	}
	if u, _ := st.GetUser(worker); u.OrgID != old {
		t.Fatalf("user written on rollback %+v", u)
	}
	if c, _ := st.GetCase(id); c.OwnerOrgID != old {
		t.Fatalf("case written on rollback %+v", c)
	}
	_, _ = st.db.Exec(`DROP TRIGGER fail_restructure`)
	// No successor: deactivation only, transfers refused.
	if _, err := st.ApplyRestructuring(0, old, RestructuringOptions{TransferOwned: true}); !errors.Is(err, ErrRestructuringChoice) {
		t.Fatalf("transfer without successor %v", err)
	}
	if _, err := st.ApplyRestructuring(0, old, RestructuringOptions{}); err != nil {
		t.Fatal(err)
	}
	if c, _ := st.GetCase(id); c.OwnerOrgID != old {
		t.Fatalf("no-successor moved a case %+v", c)
	}
}

func TestOrganizationFormerNames(t *testing.T) {
	st := newTestStore(t)
	parent := mkOrg(t, st, "環境部", "p", "internal", 0)
	unit := mkOrg(t, st, "企画係", "u", "internal", parent)
	ext := mkOrg(t, st, "旧省名", "e", "external", 0)
	actor := mkUser(t, st, unit, "管理者", "a@x", "admin")
	o, _ := st.GetOrganization(unit)
	o.Name = "政策係"
	if err := st.UpdateOrganizationFullBy(actor, o); err != nil {
		t.Fatal(err)
	}
	o, _ = st.GetOrganization(unit)
	o.Name = "総合政策係"
	if err := st.UpdateOrganizationFullBy(actor, o); err != nil {
		t.Fatal(err)
	}
	// A re-save with no rename adds nothing.
	o, _ = st.GetOrganization(unit)
	_ = st.UpdateOrganizationFullBy(actor, o)
	h, _ := st.ListOrganizationNameHistory(unit)
	if len(h) != 2 || h[0].OldName != "企画係" || h[0].OldPath != "環境部／企画係" ||
		h[0].NewName != "政策係" || h[0].ChangedBy != actor || h[0].ChangedByName != "管理者" ||
		h[0].ChangedAt.IsZero() || h[1].OldName != "政策係" {
		t.Fatalf("history %+v", h)
	}
	e, _ := st.GetOrganization(ext)
	e.Name = "新省名"
	if err := st.UpdateOrganizationFullBy(actor, e); err != nil {
		t.Fatal(err)
	}
	if h, _ := st.ListOrganizationNameHistory(ext); len(h) != 1 || h[0].OldName != "旧省名" {
		t.Fatalf("external history %+v", h)
	}
	// The unit CSV renames with history, and refuses deactivation.
	if _, err := st.ImportInternalUnitsBy(actor, []InternalUnitImport{{Code: "u", Name: "CSV係", ParentCode: "p", Active: true}}); err != nil {
		t.Fatal(err)
	}
	if h, _ := st.ListOrganizationNameHistory(unit); len(h) != 3 || h[2].OldName != "総合政策係" {
		t.Fatalf("csv history %+v", h)
	}
	if _, err := st.ImportInternalUnitsBy(actor, []InternalUnitImport{{Code: "u", Name: "CSV係", ParentCode: "p", Active: false}}); err == nil {
		t.Fatal("csv deactivated a unit")
	}
	if o, _ := st.GetOrganization(unit); !o.Active {
		t.Fatal("refused csv wrote")
	}
}

func TestRestructuringMigration(t *testing.T) {
	for _, through := range []string{"0011_question_types.sql", "0019_bulk_notices_templates.sql"} {
		st, err := Open(legacyDB(t, through))
		if err != nil {
			t.Fatalf("%s: %v", through, err)
		}
		o, err := st.GetOrganization(1)
		if err != nil || o.SuccessorOrgID != 0 || (o.Active && o.ActivatedAt.IsZero()) {
			t.Fatalf("%s org %+v %v", through, o, err)
		}
		o.Name = "改名後"
		if err := st.UpdateOrganizationFullBy(1, o); err != nil {
			t.Fatalf("%s rename: %v", through, err)
		}
		if h, _ := st.ListOrganizationNameHistory(1); len(h) != 1 || h[0].OldName != "企画係" {
			t.Fatalf("%s history %+v", through, h)
		}
		if _, err := st.PreviewRestructuring(1, RestructuringOptions{}); err != nil {
			t.Fatalf("%s preview: %v", through, err)
		}
		st.Close()
		// Idempotent reopen.
		st2, err := Open(st.DBPath())
		if err != nil {
			t.Fatal(err)
		}
		st2.Close()
	}
}

func TestRestructuringWatcherRemoveClearedAssigneeAndChildren(t *testing.T) {
	st := newTestStore(t)
	parent := mkOrg(t, st, "部", "p", "internal", 0)
	old := mkOrg(t, st, "旧", "old", "internal", parent)
	child := mkOrg(t, st, "係", "child", "internal", old)
	succ := mkOrg(t, st, "新", "succ", "internal", parent)
	other := mkOrg(t, st, "他", "other", "internal", parent)
	worker := mkUser(t, st, old, "担当", "w@x", "staff")
	id, _ := st.CreateCase(NewCase{Kind: "internal", Title: "x", SenderOrgID: other, OwnerOrgID: other,
		Status: "sent", RecipientOrg: []int64{old}})
	recs, _ := st.ListRecipients(id)
	_ = st.AssignRecipientUser(recs[0].ID, worker)
	_, _ = st.AddWatcher(id, worker, 0)
	// Users move and watchers are removed, but the row is not chosen:
	// it stays, assignee and all, as the old unit's open row.
	// A second unit covers a row moved without its people.
	if _, err := st.ApplyRestructuring(0, old, RestructuringOptions{SuccessorID: succ,
		TransferUsers: true, WatcherAction: "remove", ChildMode: "parent"}); err != nil {
		t.Fatal(err)
	}
	if w, _ := st.ListWatchers(id); len(w) != 0 {
		t.Fatalf("watcher kept %+v", w)
	}
	if c, _ := st.GetOrganization(child); c.ParentID != parent {
		t.Fatalf("child %+v", c)
	}
	old2 := mkOrg(t, st, "旧2", "old2", "internal", parent)
	worker2 := mkUser(t, st, old2, "担当2", "w2@x", "staff")
	id2, _ := st.CreateCase(NewCase{Kind: "internal", Title: "y", SenderOrgID: other, OwnerOrgID: other,
		Status: "sent", RecipientOrg: []int64{old2}})
	recs2, _ := st.ListRecipients(id2)
	_ = st.AssignRecipientUser(recs2[0].ID, worker2)
	if _, err := st.ApplyRestructuring(0, old2, RestructuringOptions{SuccessorID: succ,
		TransferRecipients: true}); err != nil {
		t.Fatal(err)
	}
	if r, _ := st.GetRecipient(recs2[0].ID); r.OrgID != succ || r.AssignedUserID != 0 {
		t.Fatalf("stale assignee kept %+v", r)
	}
	// Reactivation clears the successor pointer.
	o, _ := st.GetOrganization(old2)
	o.Active = true
	if err := st.UpdateOrganizationFull(o); err != nil {
		t.Fatal(err)
	}
	if o, _ := st.GetOrganization(old2); !o.Active || o.SuccessorOrgID != 0 || o.ActivatedAt.IsZero() {
		t.Fatalf("reactivated %+v", o)
	}
}
