package store

import (
	"database/sql"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"shokai/internal/model"
)

func legacyDB(t *testing.T, through string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE schema_migrations(version TEXT PRIMARY KEY,applied_at TEXT NOT NULL)`)
	entries, _ := migrationsFS.ReadDir("migrations")
	var names []string
	for _, e := range entries {
		if e.Name() <= through {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, n := range names {
		b, _ := migrationsFS.ReadFile("migrations/" + n)
		if _, err := db.Exec(string(b)); err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		_, _ = db.Exec(`INSERT INTO schema_migrations VALUES(?,datetime('now'))`, n)
	}
	stmts := []string{
		`INSERT INTO organizations(id,name,code) VALUES(1,'企画係','own'),(2,'旧回答組織','legacy'),(3,'環境省','moe'),(4,'市','city')`,
		`INSERT INTO users(id,org_id,name,email,role,password_hash) VALUES(1,1,'職員','a@x','sender','x'),(2,2,'旧','b@x','member','x')`,
		`INSERT INTO cases(id,direction,title,sender_org_id,owner_user_id,status) VALUES(1,'outgoing','internal',1,1,'sent'),(2,'outgoing','external',1,1,'sent'),(3,'incoming','incoming',3,1,'in_progress')`,
		`INSERT INTO case_recipients(case_id,org_id,status) VALUES(1,2,'sent'),(2,4,'sent'),(3,1,'sent')`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestInternalMigrationV011AndCurrent(t *testing.T) {
	for _, through := range []string{"0011_question_types.sql", "0012_periodic_cases.sql"} {
		st, err := Open(legacyDB(t, through))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		for id, kind := range map[int64]string{1: "internal", 2: "external_outgoing", 3: "external_incoming"} {
			c, _ := st.GetCase(id)
			if c.Kind != kind || c.OwnerOrgID != 1 {
				t.Errorf("%s case %d = %+v", through, id, c)
			}
		}
		legacy, _ := st.GetOrganization(2)
		moe, _ := st.GetOrganization(3)
		if legacy.Kind != "internal" || moe.Kind != "external" {
			t.Errorf("orgs %+v %+v", legacy, moe)
		}
		if model.EffectiveRole("sender") != "staff" || model.EffectiveRole("member") != "staff" {
			t.Fatal("legacy roles")
		}
	}
}

func TestHierarchyPartiesIssuePeriodicVisibility(t *testing.T) {
	st, _ := Open(filepath.Join(t.TempDir(), "x.db"))
	defer st.Close()
	mk := func(name, code, kind string, parent int64) int64 {
		id, err := st.CreateOrganizationFull(model.Organization{Name: name, Code: code, Kind: kind, ParentID: parent, Active: true})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	bu := mk("環境部", "bu", "internal", 0)
	ka := mk("環境政策課", "ka", "internal", bu)
	kei := mk("企画係", "kei", "internal", ka)
	other := mk("廃棄物対策課", "w", "internal", bu)
	ext := mk("環境省", "e", "external", 0)
	o, _ := st.GetOrganization(kei)
	if o.Path != "環境部／環境政策課／企画係" {
		t.Fatal(o.Path)
	}
	b, _ := st.GetOrganization(bu)
	b.ParentID = kei
	if st.UpdateOrganizationFull(b) == nil {
		t.Fatal("cycle accepted")
	}
	if st.ValidateCaseParties("internal", kei, kei, []int64{other}, nil) != nil ||
		st.ValidateCaseParties("internal", kei, kei, []int64{ext}, nil) == nil ||
		st.ValidateCaseParties("external_incoming", ext, kei, []int64{kei, other}, nil) != nil ||
		st.ValidateCaseParties("external_incoming", kei, kei, []int64{other}, nil) == nil ||
		st.ValidateCaseParties("external_outgoing", kei, kei, []int64{ext}, nil) != nil ||
		st.ValidateCaseParties("external_outgoing", kei, kei, []int64{other}, nil) == nil {
		t.Fatal("party validation")
	}
	uid, _ := st.CreateUser(kei, "職員", "u@x", "responder", "x", false)
	id, _ := st.CreateCase(NewCase{Kind: "internal", Title: "令和8年度調査", SenderOrgID: kei, OwnerOrgID: kei, OwnerUserID: uid, Status: "draft", Deadline: "2026-12-20", RecipientOrg: []int64{other}, Questions: []model.Question{{Label: "q", Type: "text"}}})
	if _, err := st.GetCaseVisible(id, bu, 999); err == nil {
		t.Fatal("parent unit silently sees case")
	}
	_ = st.IssueCase(id)
	recs, _ := st.ListRecipients(id)
	if recs[0].Status != "sent" {
		t.Fatal("not auto sent")
	}
	// Inactive: rejected for new, retained visibly in next edition.
	oo, _ := st.GetOrganization(other)
	oo.Active = false
	_ = st.UpdateOrganizationFull(oo)
	if st.ValidateCaseParties("internal", kei, kei, []int64{other}, nil) == nil {
		t.Fatal("inactive new assignment")
	}
	next, err := st.CreateNextEdition(id, uid)
	if err != nil {
		t.Fatal(err)
	}
	nc, _ := st.GetCase(next)
	nr, _ := st.ListRecipients(next)
	if nc.Kind != "internal" || !strings.Contains(nc.UID(), "-P") || len(nr) != 1 || nr[0].OrgActive {
		t.Fatalf("next %+v %+v", nc, nr)
	}
	for _, kind := range []string{"external_incoming", "external_outgoing"} {
		sender, rec := ext, other
		status := "in_progress"
		if kind == "external_outgoing" {
			sender, rec, status = kei, ext, "sent"
		}
		cid, _ := st.CreateCase(NewCase{Kind: kind, Title: "令和8年度", SenderOrgID: sender, OwnerOrgID: kei, OwnerUserID: uid, Status: status, Deadline: "2026-12-20", InternalDeadline: "2026-12-15", RecipientOrg: []int64{rec}})
		nid, err := st.CreateNextEdition(cid, uid)
		if err != nil {
			t.Fatal(err)
		}
		c, _ := st.GetCase(nid)
		if c.Kind != kind || c.OwnerOrgID != kei || c.InternalDeadline != "2027-12-15" {
			t.Fatalf("%+v", c)
		}
	}
	if n, err := st.ImportInternalUnits([]InternalUnitImport{{Code: "child", Name: "子", ParentCode: "parent", Active: true}, {Code: "parent", Name: "親", Active: true}}); err != nil || n != 2 {
		t.Fatalf("csv import %d %v", n, err)
	}
}
