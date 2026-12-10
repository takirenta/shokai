package store

import (
	"database/sql"
	"shokai/internal/model"
	"testing"
	"time"
)

func TestAdvanceTitleAndDate(t *testing.T) {
	cases := map[string]string{"令和8年度調査": "令和9年度調査", "令和8年調査": "令和9年調査", "令和元年度": "令和2年度",
		"2026年度 第8回": "2027年度 第8回", "2026年": "2027年", "文書123号 調査": "文書123号 調査", "令和８年度": "令和９年度"}
	for in, want := range cases {
		if got := AdvanceTitleYear(in); got != want {
			t.Errorf("%s=%s want %s", in, got, want)
		}
	}
	if got := AdvanceDateOneYear("2028-02-29"); got != "2029-02-28" {
		t.Fatal(got)
	}
	if got := AdvanceDateOneYear(""); got != "" {
		t.Fatal(got)
	}
}
func TestPeriodicEditionPrivacyAndLink(t *testing.T) {
	st := newTestStore(t)
	f := newFixture(t, st, model.CaseSent)
	// rename/date via DB for deterministic source
	st.db.Exec(`UPDATE cases SET title='令和8年度調査',deadline='2028-02-29' WHERE id=?`, f.caseID)
	st.SaveAnswers(f.recipientRowID, map[int64]string{f.questionID: "submitted"})
	st.SaveDraftAnswers(f.recipientRowID, map[int64]string{f.questionID: "secret-draft"})
	next, err := st.CreateNextEdition(f.caseID, f.senderUser)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := st.GetCase(next)
	if c.Title != "令和9年度調査" || c.Deadline != "2029-02-28" || c.PreviousCaseID != f.caseID || c.SeriesID == 0 || !c.IsPeriodic {
		t.Fatalf("%+v", c)
	}
	if _, err := st.CreateNextEdition(f.caseID, f.senderUser); err == nil {
		t.Fatal("branch allowed")
	}
	prev, vals, err := st.PreviousSubmittedAnswers(c, f.recipientOrg, f.recipientUser)
	if err != nil || prev == nil {
		t.Fatal(err)
	}
	for _, v := range vals {
		if v != "submitted" {
			t.Fatalf("draft leaked %q", v)
		}
	}
	if len(vals) != 1 {
		t.Fatalf("vals %v", vals)
	}
	// Outsider sees no editions/previous answers
	eds, _ := st.VisibleEditions(c, f.outsiderOrg, f.outsiderUser)
	if len(eds) != 0 {
		t.Fatalf("leak %v", eds)
	}
	if p, vals, _ := st.PreviousSubmittedAnswers(c, f.outsiderOrg, f.outsiderUser); p != nil || len(vals) != 0 {
		t.Fatal("previous leak")
	}
	// Manual link validation: same org case links, outsider/invalid does not
	other, _ := st.CreateCase(NewCase{Direction: model.DirectionOutgoing, Title: "old", SenderOrgID: f.senderOrg, OwnerUserID: f.senderUser, Status: model.CaseSent, RecipientOrg: []int64{f.recipientOrg}})
	cur, _ := st.CreateCase(NewCase{Direction: model.DirectionOutgoing, Title: "cur", SenderOrgID: f.senderOrg, OwnerUserID: f.senderUser, Status: model.CaseSent, RecipientOrg: []int64{f.recipientOrg}})
	if err := st.LinkPreviousEdition(cur, other, f.outsiderOrg); err == nil {
		t.Fatal("outsider link")
	}
	if err := st.LinkPreviousEdition(cur, other, f.senderOrg); err != nil {
		t.Fatal(err)
	}
	if err := st.LinkPreviousEdition(other, cur, f.senderOrg); err == nil {
		t.Fatal("cycle")
	}
}
func TestPeriodicDueWindow(t *testing.T) {
	today := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	for _, x := range []struct {
		d  string
		ok bool
	}{{"2026-01-25", true}, {"2026-01-26", false}, {"2025-11-11", true}, {"2025-11-10", false}} {
		_, ok := PeriodicDueWindow(model.Case{Deadline: x.d}, today)
		if ok != x.ok {
			t.Errorf("%s %v", x.d, ok)
		}
	}
	d, ok := PeriodicDueWindow(model.Case{SentDate: "2025-12-20"}, today)
	if !ok || d.Basis != "発出日" {
		t.Fatal(d)
	}
}
func TestMatchQuestionsConservative(t *testing.T) {
	prev := []model.Question{{ID: 1, Position: 1, Label: "a", Type: "number"}, {ID: 2, Position: 2, Label: "b", Type: "text"}}
	cur := []model.Question{{ID: 10, Position: 1, Label: "renamed", Type: "number", PreviousQuestionID: 1}, {ID: 11, Position: 2, Label: "b", Type: "number"}}
	m := MatchQuestions(cur, prev)
	if m[10].ID != 1 || len(m) != 1 {
		t.Fatal(m)
	}
}

func TestMigrateV011Database(t *testing.T) {
	path := t.TempDir() + "/old.db"
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	db.Exec(`CREATE TABLE schema_migrations(version TEXT PRIMARY KEY,applied_at TEXT NOT NULL)`)
	entries, _ := migrationsFS.ReadDir("migrations")
	for _, e := range entries {
		if e.Name() >= "0012" {
			continue
		}
		b, _ := migrationsFS.ReadFile("migrations/" + e.Name())
		if _, err := db.Exec(string(b)); err != nil {
			t.Fatal(e.Name(), err)
		}
		db.Exec(`INSERT INTO schema_migrations VALUES(?,?)`, e.Name(), Now())
	}
	db.Exec(`INSERT INTO organizations(id,name,code) VALUES(1,'a','a')`)
	db.Exec(`INSERT INTO cases(id,direction,title,sender_org_id,status) VALUES(1,'outgoing','old',1,'sent')`)
	db.Close()
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	c, err := st.GetCase(1)
	if err != nil || c.Title != "old" || c.IsPeriodic || c.Cadence != "" {
		t.Fatal(c, err)
	}
	st.Close()
	st, err = Open(path)
	if err != nil {
		t.Fatal("idempotent", err)
	}
	st.Close()
}

func TestSearchCasesByUID(t *testing.T) {
	st := newTestStore(t)
	f := newFixture(t, st, model.CaseSent)
	if _, err := st.db.Exec(`UPDATE cases SET series_id=42,is_periodic=1 WHERE id=?`, f.caseID); err != nil {
		t.Fatal(err)
	}
	c, _ := st.GetCase(f.caseID)
	for _, q := range []string{"p42", "SHK-P42", "000001", "shk-p42-000001", c.Title} {
		got, err := st.SearchCases(CaseFilter{Query: q}, f.senderOrg, f.senderUser)
		if err != nil || len(got) != 1 || got[0].ID != f.caseID {
			t.Errorf("query %q: got %v, err %v", q, got, err)
		}
	}
	got, err := st.SearchCases(CaseFilter{Query: c.UID()}, f.outsiderOrg, f.outsiderUser)
	if err != nil || len(got) != 0 {
		t.Fatalf("invisible UID search leaked %v (%v)", got, err)
	}
}
