package store

import (
	"database/sql"
	"strings"
	"testing"

	"shokai/internal/model"
)

// legacyDB is the shared old-database fixture: the schema as of the
// named migration (testdb_test.go) plus a few rows that exist at
// every version the migration tests start from. Seeding is fixture
// work, so it runs in one unsynced transaction; the production Open
// the caller then migrates with is untouched.
func legacyDB(t *testing.T, through string) string {
	t.Helper()
	path := legacySchemaDB(t, through)
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA synchronous=OFF`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stmts := []string{
		`INSERT INTO organizations(id,name,code) VALUES(1,'企画係','own'),(2,'旧回答組織','legacy'),(3,'環境省','moe'),(4,'市','city')`,
		`INSERT INTO users(id,org_id,name,email,role,password_hash) VALUES(1,1,'職員','a@x','sender','x'),(2,2,'旧','b@x','member','x')`,
		`INSERT INTO cases(id,direction,title,sender_org_id,owner_user_id,status) VALUES(1,'outgoing','internal',1,1,'sent'),(2,'outgoing','external',1,1,'sent'),(3,'incoming','incoming',3,1,'in_progress')`,
		`INSERT INTO case_recipients(case_id,org_id,status) VALUES(1,2,'sent'),(2,4,'sent'),(3,1,'sent')`,
	}
	for _, q := range stmts {
		if _, err := tx.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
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
	st := newTestStore(t)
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
	// External origin continues into a next edition like internal
	// origin; a legacy external-outgoing source is refused
	// (legacy_case_test.go). The legacy party shape above still
	// validates, so existing records stay editable.
	cid, _ := st.CreateCase(NewCase{Kind: "external_incoming", Title: "令和8年度", SenderOrgID: ext, OwnerOrgID: kei, OwnerUserID: uid, Status: "in_progress", Deadline: "2026-12-20", InternalDeadline: "2026-12-15", RecipientOrg: []int64{other}})
	nid, err := st.CreateNextEdition(cid, uid)
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := st.GetCase(nid); c.Kind != "external_incoming" || c.OwnerOrgID != kei || c.InternalDeadline != "2027-12-15" {
		t.Fatalf("%+v", c)
	}
	if n, err := st.ImportInternalUnits([]InternalUnitImport{{Code: "child", Name: "子", ParentCode: "parent", Active: true}, {Code: "parent", Name: "親", Active: true}}); err != nil || n != 2 {
		t.Fatalf("csv import %d %v", n, err)
	}
}

func TestMixedLegacyMigrationPreservesExternalRows(t *testing.T) {
	path := legacyDB(t, "0012_periodic_cases.sql")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO cases(id,direction,title,sender_org_id,owner_user_id,status) VALUES(4,'outgoing','mixed outgoing',1,1,'sent'),(5,'incoming','mixed incoming',3,1,'in_progress')`,
		`INSERT INTO case_recipients(case_id,org_id,status) VALUES(4,2,'sent'),(4,4,'sent'),(5,1,'sent'),(5,4,'done')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for id, kind := range map[int64]string{4: model.CaseKindInternal, 5: model.CaseKindExternalIncoming} {
		c, err := st.GetCase(id)
		if err != nil || c.Kind != kind {
			t.Fatalf("case %d = %+v %v", id, c, err)
		}
		recs, err := st.ListRecipients(id)
		if err != nil || len(recs) != 2 {
			t.Fatalf("case %d recipients %+v %v", id, recs, err)
		}
		kinds := map[string]bool{}
		for _, r := range recs {
			kinds[r.OrgKind] = true
		}
		if !kinds[model.OrgKindInternal] || !kinds[model.OrgKindExternal] {
			t.Errorf("case %d recipient kinds %+v", id, recs)
		}
	}
}
