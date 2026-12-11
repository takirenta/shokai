package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	"shokai/internal/model"
)

func TestFileSubmissionMigrationAndDefaults(t *testing.T) {
	for _, through := range []string{"0011_question_types.sql", "0013_internal_organization.sql"} {
		path := legacyDB(t, through)
		db, _ := sql.Open("sqlite", "file:"+path)
		if _, err := db.Exec(`INSERT INTO questions(case_id,position,label,type) VALUES(1,1,'q','text')`); err != nil {
			t.Fatal(err)
		}
		db.Close()
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		c1, _ := st.GetCase(1)
		c2, _ := st.GetCase(2)
		if !c1.IsForm() || c2.ResponseMethod != model.ResponseFile {
			t.Fatalf("%s methods %s %s", through, c1.ResponseMethod, c2.ResponseMethod)
		}
		st.Close()
	}
	st, _ := Open(filepath.Join(t.TempDir(), "x.db"))
	defer st.Close()
	a, _ := st.CreateOrganization("A", "a")
	b, _ := st.CreateOrganization("B", "b")
	u, _ := st.CreateUser(a, "u", "u@x", "staff", "x", false)
	id, _ := st.CreateCase(NewCase{Kind: "internal", Title: "令和8年度", SenderOrgID: a, OwnerOrgID: a, OwnerUserID: u, Status: "sent", RecipientOrg: []int64{b}})
	c, _ := st.GetCase(id)
	if c.ResponseMethod != model.ResponseFile || c.FileHandoff != model.FileHandoffReference {
		t.Fatal("default not reference file case")
	}
	next, _ := st.CreateNextEdition(id, u)
	nc, _ := st.GetCase(next)
	dup, _ := st.DuplicateCase(id, u)
	dc, _ := st.GetCase(dup)
	if nc.ResponseMethod != model.ResponseFile || dc.ResponseMethod != model.ResponseFile {
		t.Fatal("method not preserved")
	}
	recs, _ := st.ListRecipients(id)
	if _, err := st.CreateSubmission(recs[0].ID, u, "", false, nil, nil); err == nil {
		t.Fatal("empty submission")
	}
	v1, err := st.CreateSubmission(recs[0].ID, u, "one", false, nil, []model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{Location: `\\s\share\a.xlsx`}}})
	if err != nil || v1.Version != 1 {
		t.Fatalf("v1 %+v %v", v1, err)
	}
	_ = st.UpdateRecipientStatus(recs[0].ID, model.RecipientReturned)
	if _, err := st.CreateSubmission(recs[0].ID, u, "bytes", false, []model.SubmissionFile{{FileName: "a.csv", StorageName: "x", SHA256: "abc"}}, nil); err != ErrFileBytesNotAllowed {
		t.Fatalf("reference bytes err=%v", err)
	}
	v2, _ := st.CreateSubmission(recs[0].ID, u, "two", false, nil, []model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{Route: model.ReferenceApprovalSystem, DocumentNumber: "決裁-2", FileName: "a.csv"}}})
	subs, _ := st.ListSubmissionsForRecipient(recs[0].ID)
	if v2.Version != 2 || len(subs) != 2 || subs[0].Note != "one" {
		t.Fatalf("versions %+v", subs)
	}
	if has, _ := st.CaseHasResponses(id); !has {
		t.Fatal("responses")
	}
}
