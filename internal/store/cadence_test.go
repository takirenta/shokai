package store

import (
	"database/sql"
	"fmt"
	"shokai/internal/model"
	"testing"
	"time"
)

func TestCadenceDateArithmetic(t *testing.T) {
	for _, x := range []struct {
		in, cadence string
		anchor      int
		want        string
	}{
		{"2027-01-31", model.CadenceMonthly, 31, "2027-02-28"},
		{"2027-02-28", model.CadenceMonthly, 31, "2027-03-31"}, // anchor: no drift
		{"2028-01-31", model.CadenceMonthly, 31, "2028-02-29"}, // leap
		{"2028-02-29", model.CadenceMonthly, 31, "2028-03-31"},
		{"2026-12-05", model.CadenceMonthly, 5, "2027-01-05"},
		{"2026-11-30", model.CadenceQuarterly, 30, "2027-02-28"},
		{"2027-02-28", model.CadenceQuarterly, 30, "2027-05-30"},
		{"2028-02-29", model.CadenceAnnual, 29, "2029-02-28"},
		{"2031-02-28", model.CadenceAnnual, 29, "2032-02-29"},
		{"", model.CadenceMonthly, 0, ""},
		{"2027-01-31", "", 31, "2027-01-31"},
	} {
		if got := AdvanceDateByCadence(x.in, x.cadence, x.anchor); got != x.want {
			t.Errorf("%s %s anchor %d = %s, want %s", x.in, x.cadence, x.anchor, got, x.want)
		}
	}
}

func TestCadenceTitleMarkers(t *testing.T) {
	for _, x := range []struct{ in, cadence, want string }{
		{"2026年12月 支店報告", model.CadenceMonthly, "2027年1月 支店報告"},
		{"2026年12月分 月次報告", model.CadenceMonthly, "2027年1月分 月次報告"},
		{"2026年09月分", model.CadenceMonthly, "2026年10月分"},
		{"令和8年12月 調査", model.CadenceMonthly, "令和9年1月 調査"},
		{"令和元年12月", model.CadenceMonthly, "令和2年1月"},
		{"２０２６年１２月分", model.CadenceMonthly, "２０２７年１月分"},
		{"12月分 月次報告", model.CadenceMonthly, "12月分 月次報告"},       // no year: ambiguous
		{"2026年度12月 調査", model.CadenceMonthly, "2026年度12月 調査"}, // fiscal month
		{"2026年13月", model.CadenceMonthly, "2026年13月"},
		{"第8回 2026年12月 文書123号", model.CadenceMonthly, "第8回 2027年1月 文書123号"},
		{"2026年度第3四半期 点検", model.CadenceQuarterly, "2026年度第4四半期 点検"},
		{"2026年度第4四半期 点検", model.CadenceQuarterly, "2027年度第1四半期 点検"},
		{"令和8年度第4四半期", model.CadenceQuarterly, "令和9年度第1四半期"},
		{"2026年Q3 電力", model.CadenceQuarterly, "2026年Q4 電力"},
		{"2026Q4 電力", model.CadenceQuarterly, "2027Q1 電力"},
		{"2026 Q3", model.CadenceQuarterly, "2026 Q4"},
		{"2026年10月 四半期報告", model.CadenceQuarterly, "2027年1月 四半期報告"},
		{"Q3 報告", model.CadenceQuarterly, "Q3 報告"}, // no year
		{"2026Q3 電力", model.CadenceAnnual, "2027Q3 電力"},
		{"2026年12月分", model.CadenceAnnual, "2027年12月分"},
		{"2026年度第3四半期", model.CadenceMonthly, "2026年度第3四半期"},
	} {
		if got := AdvanceTitle(x.in, x.cadence); got != x.want {
			t.Errorf("%q %s = %q, want %q", x.in, x.cadence, got, x.want)
		}
	}
}

func TestPeriodicDueWindowsByCadence(t *testing.T) {
	today := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	for _, x := range []struct {
		d, cadence string
		ok         bool
	}{
		{"2026-11-21", model.CadenceMonthly, true},  // next Dec 21, +10
		{"2026-11-22", model.CadenceMonthly, false}, // +11
		{"2026-11-01", model.CadenceMonthly, true},  // Dec 1, -10
		{"2026-10-31", model.CadenceMonthly, false}, // missed, rolls to Dec 31
		{"2026-10-01", model.CadenceQuarterly, true},
		{"2026-10-02", model.CadenceQuarterly, false},
		{"2026-08-20", model.CadenceQuarterly, true},
		{"2026-08-19", model.CadenceQuarterly, false},
		{"2026-01-25", model.CadenceAnnual, true},
		{"2026-01-26", model.CadenceAnnual, false},
	} {
		_, ok := PeriodicDueWindow(model.Case{Deadline: x.d, Cadence: x.cadence, IsPeriodic: true}, today)
		if ok != x.ok {
			t.Errorf("%s %s due=%v, want %v", x.d, x.cadence, ok, x.ok)
		}
	}
}

func TestMonthlyNextEditionFileAndQuarterlyForm(t *testing.T) {
	st := newTestStore(t)
	f := newFixture(t, st, model.CaseSent)
	id, err := st.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "2027年1月分 支店報告",
		SenderOrgID: f.senderOrg, OwnerOrgID: f.senderOrg, OwnerUserID: f.senderUser,
		Deadline: "2027-01-31", InternalDeadline: "2027-01-30", Status: model.CaseSent,
		ResponseMethod: model.ResponseFile, FileHandoff: model.FileHandoffUpload, Cadence: model.CadenceMonthly, RecipientOrg: []int64{f.recipientOrg}})
	if err != nil {
		t.Fatal(err)
	}
	recs, _ := st.ListRecipients(id)
	if _, err := st.CreateSubmission(recs[0].ID, f.recipientUser, "", false,
		[]model.SubmissionFile{{FileName: "a.csv", StorageName: "x", SHA256: "abc"}}, nil); err != nil {
		t.Fatal(err)
	}
	next, err := st.CreateNextEdition(id, f.senderUser)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := st.GetCase(next)
	if c.Title != "2027年2月分 支店報告" || c.Deadline != "2027-02-28" || c.InternalDeadline != "2027-02-28" ||
		c.Cadence != model.CadenceMonthly || c.PreviousCaseID != id || c.SeriesID != id || !c.IsPeriodic {
		t.Fatalf("monthly next = %+v", c)
	}
	if subs, _ := st.ListSubmissionsForCase(next); len(subs) != 0 {
		t.Fatal("submissions copied")
	}
	// Previous submission stays reachable through the visible chain.
	prev, _ := st.PreviousVisible(c, f.recipientOrg, f.recipientUser)
	if prev == nil || prev.ID != id {
		t.Fatalf("previous = %+v", prev)
	}
	if subs, _ := st.ListSubmissionsForCase(prev.ID); len(subs) != 1 {
		t.Fatalf("previous submissions = %v", subs)
	}
	if eds, _ := st.VisibleEditions(c, f.senderOrg, f.senderUser); len(eds) != 2 {
		t.Fatalf("editions = %v", eds)
	}
	// The edition after that returns to month-end.
	third, err := st.CreateNextEdition(next, f.senderUser)
	if err != nil {
		t.Fatal(err)
	}
	if c3, _ := st.GetCase(third); c3.Deadline != "2027-03-31" || c3.InternalDeadline != "2027-03-30" || c3.Title != "2027年3月分 支店報告" {
		t.Fatalf("third = %+v", c3)
	}
	// UID does not encode cadence.
	if c.UID() != fmt.Sprintf("SHK-P%d-%06d", id, next) {
		t.Fatalf("UID = %s", c.UID())
	}

	qid, err := st.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "2026年度第4四半期 電力",
		SenderOrgID: f.senderOrg, OwnerOrgID: f.senderOrg, OwnerUserID: f.senderUser, Deadline: "2027-01-15",
		Status: model.CaseSent, ResponseMethod: model.ResponseForm, Cadence: model.CadenceQuarterly,
		Questions: []model.Question{{Label: "kWh", Type: model.QuestionNumber}}, RecipientOrg: []int64{f.recipientOrg}})
	if err != nil {
		t.Fatal(err)
	}
	qrecs, _ := st.ListRecipients(qid)
	qs, _ := st.ListQuestions(qid)
	_ = st.SaveAnswers(qrecs[0].ID, map[int64]string{qs[0].ID: "100"})
	qnext, err := st.CreateNextEdition(qid, f.senderUser)
	if err != nil {
		t.Fatal(err)
	}
	qc, _ := st.GetCase(qnext)
	if qc.Title != "2027年度第1四半期 電力" || qc.Deadline != "2027-04-15" || qc.Cadence != model.CadenceQuarterly || !qc.IsForm() {
		t.Fatalf("quarterly next = %+v", qc)
	}
	if _, vals, _ := st.PreviousSubmittedAnswers(qc, f.recipientOrg, f.recipientUser); len(vals) != 1 {
		t.Fatalf("previous answers = %v", vals)
	}
}

func TestCadenceValidationEditingAndLinking(t *testing.T) {
	st := newTestStore(t)
	f := newFixture(t, st, model.CaseSent)
	mk := func(title, cadence string) int64 {
		id, err := st.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: title, SenderOrgID: f.senderOrg,
			OwnerOrgID: f.senderOrg, OwnerUserID: f.senderUser, Status: model.CaseSent,
			ResponseMethod: model.ResponseFile, Cadence: cadence, RecipientOrg: []int64{f.recipientOrg}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if _, err := st.CreateCase(NewCase{Title: "x", SenderOrgID: f.senderOrg, Status: model.CaseSent, Cadence: "weekly"}); err == nil {
		t.Fatal("weekly accepted")
	}
	monthly := mk("monthly", model.CadenceMonthly)
	quarterly := mk("quarterly", model.CadenceQuarterly)
	if err := st.LinkPreviousEdition(quarterly, monthly, f.senderOrg); err == nil {
		t.Fatal("monthly/quarterly link accepted")
	}
	qc, _ := st.GetCase(quarterly)
	for _, cand := range mustCandidates(t, st, qc, f.senderOrg) {
		if cand.ID == monthly {
			t.Fatal("incompatible candidate offered")
		}
	}
	// A one-off joins a monthly series and adopts its cadence.
	oneOff := mk("one-off", "")
	if err := st.LinkPreviousEdition(oneOff, monthly, f.senderOrg); err != nil {
		t.Fatal(err)
	}
	if c, _ := st.GetCase(oneOff); c.Cadence != model.CadenceMonthly || !c.IsPeriodic {
		t.Fatalf("adopted = %+v", c)
	}
	// Linked cases cannot become one-off; a rhythm change hits the series.
	if err := st.SetCadence(oneOff, ""); err == nil {
		t.Fatal("linked case became one-off")
	}
	if err := st.SetCadence(oneOff, model.CadenceQuarterly); err != nil {
		t.Fatal(err)
	}
	if c, _ := st.GetCase(monthly); c.Cadence != model.CadenceQuarterly {
		t.Fatalf("series cadence = %+v", c)
	}
	if err := st.SetCadence(quarterly, "daily"); err == nil {
		t.Fatal("daily accepted")
	}
	// Unlinked editing is free, including back to one-off.
	if err := st.SetCadence(quarterly, ""); err != nil {
		t.Fatal(err)
	}
	if c, _ := st.GetCase(quarterly); c.Cadence != "" || c.IsPeriodic {
		t.Fatalf("one-off = %+v", c)
	}
}

func mustCandidates(t *testing.T, st *Store, c model.Case, org int64) []model.Case {
	t.Helper()
	out, err := st.LinkCandidates(c, org)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A database at the previous master (0014): periodic cases were
// annual by definition and must migrate to annual with anchors.
func TestMigrateCadenceFrom0014(t *testing.T) {
	path := t.TempDir() + "/old.db"
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	db.Exec(`CREATE TABLE schema_migrations(version TEXT PRIMARY KEY,applied_at TEXT NOT NULL)`)
	entries, _ := migrationsFS.ReadDir("migrations")
	for _, e := range entries {
		if e.Name() >= "0015" {
			continue
		}
		b, _ := migrationsFS.ReadFile("migrations/" + e.Name())
		if _, err := db.Exec(string(b)); err != nil {
			t.Fatal(e.Name(), err)
		}
		db.Exec(`INSERT INTO schema_migrations VALUES(?,?)`, e.Name(), Now())
	}
	db.Exec(`INSERT INTO organizations(id,name,code) VALUES(1,'a','a')`)
	db.Exec(`INSERT INTO cases(id,direction,kind,title,sender_org_id,owner_org_id,status,deadline,is_periodic,series_id) VALUES(1,'outgoing','internal','annual',1,1,'sent','2027-01-31',1,1)`)
	db.Exec(`INSERT INTO cases(id,direction,kind,title,sender_org_id,owner_org_id,status,previous_case_id,series_id) VALUES(2,'outgoing','internal','linked flag off',1,1,'sent',1,1)`)
	db.Exec(`INSERT INTO cases(id,direction,kind,title,sender_org_id,owner_org_id,status) VALUES(3,'outgoing','internal','one-off',1,1,'sent')`)
	db.Close()
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	c, _ := st.GetCase(1)
	if c.Cadence != model.CadenceAnnual || c.DeadlineAnchorDay != 31 || !c.IsPeriodic {
		t.Fatalf("migrated annual = %+v", c)
	}
	if c, _ := st.GetCase(2); c.Cadence != model.CadenceAnnual || !c.IsPeriodic {
		t.Fatalf("migrated linked = %+v", c)
	}
	if c, _ := st.GetCase(3); c.Cadence != "" || c.IsPeriodic {
		t.Fatalf("migrated one-off = %+v", c)
	}
}
