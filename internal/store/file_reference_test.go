package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shokai/internal/model"
)

func TestExternalReferenceLedgerStore(t *testing.T) {
	// Ends in check and backup assertions: production settings
	// throughout (testdb_test.go).
	st := newProductionTestStore(t)
	org := map[string]int64{}
	user := map[string]int64{}
	for _, k := range []string{"a", "b", "c", "w", "x"} {
		kind := model.OrgKindInternal
		if k == "x" {
			kind = model.OrgKindExternal
		}
		id, err := st.CreateOrganizationFull(model.Organization{Name: "部署" + k, Code: k, Kind: kind, Active: true})
		if err != nil {
			t.Fatal(err)
		}
		org[k] = id
		if k != "x" {
			user[k], _ = st.CreateUser(id, "担当"+k, k+"@x.jp", model.RoleStaff, "x", false)
		}
	}
	mk := func(nc NewCase) int64 {
		t.Helper()
		id, err := st.CreateCase(nc)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := mk(NewCase{Kind: model.CaseKindInternal, Title: "参照台帳", SenderOrgID: org["a"], OwnerOrgID: org["a"],
		OwnerUserID: user["a"], Status: model.CaseSent, ResponseMethod: model.ResponseFile,
		Cadence: model.CadenceAnnual, Deadline: "2027-01-31", RecipientOrg: []int64{org["b"], org["c"]}})
	if c, _ := st.GetCase(id); c.FileHandoff != model.FileHandoffReference {
		t.Fatalf("default policy %s", c.FileHandoff)
	}
	_, _ = st.AddWatcher(id, user["w"], user["a"])
	recs, _ := st.ListRecipients(id)
	var recB, recC model.Recipient
	for _, r := range recs {
		if r.OrgID == org["b"] {
			recB = r
		} else {
			recC = r
		}
	}
	hash := shaOf("external answer")
	ref := model.ExternalFileReference{Route: model.ReferenceApprovalSystem, DocumentNumber: "SECRET-DOC",
		FileName: "SECRETREF.xlsx", Size: 15, SHA256: strings.ToUpper(hash), Note: "SECRET-NOTE"}
	if _, err := st.CreateSubmission(recB.ID, user["b"], "", false,
		[]model.SubmissionFile{{FileName: "x.csv", StorageName: "bytes", SHA256: hash}}, nil); err != ErrFileBytesNotAllowed {
		t.Fatalf("reference bytes err %v", err)
	}
	v1, err := st.CreateSubmission(recB.ID, user["b"], "", false, nil,
		[]model.SubmissionLink{{ExternalFileReference: ref}})
	if err != nil || v1.Links[0].SHA256 != hash {
		t.Fatalf("v1 %+v %v", v1, err)
	}
	carried := v1.Links[0]
	carried.ID, carried.SubmissionID, carried.Carried = 0, 0, true
	if _, err := st.CreateSubmission(recB.ID, user["b"], "v2", false, nil, []model.SubmissionLink{carried}); err != nil {
		t.Fatal(err)
	}
	// Proxy email reference and an exception coexist with versions.
	if _, err := st.CreateSubmissionRecord(recC.ID, user["a"], "", true,
		time.Date(2026, 12, 10, 0, 30, 0, 0, time.UTC), model.ReceivedByMail, nil,
		[]model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{
			Route: model.ReferenceEmail, DocumentNumber: "MAIL-1", FileName: "c.xlsx", SHA256: shaOf("c")}}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRecipientStatusWithReason(recC.ID, model.RecipientNotApplicable, "該当なし", user["a"]); err != nil {
		t.Fatal(err)
	}

	search := func(q string, orgID, userID int64) int {
		p, err := st.SearchCasesPage(CaseFilter{Query: q}, orgID, userID, 1, 50)
		if err != nil {
			t.Fatal(err)
		}
		return p.Total
	}
	if search("SECRETREF", org["a"], user["a"]) != 1 || search("SECRETREF", org["b"], user["b"]) != 1 ||
		search("SECRETREF", org["c"], user["c"]) != 0 || search("SECRETREF", org["w"], user["w"]) != 0 {
		t.Fatal("reference filename search privacy")
	}
	for _, q := range []string{"SECRET-DOC", "SECRET-NOTE", hash} {
		if search(q, org["a"], user["a"]) != 0 {
			t.Errorf("%q must not be searchable", q)
		}
	}

	// External and uploaded current templates; replacement, logical
	// deletion/restore, and next-edition metadata/byte carry-over.
	extID, err := st.CreateAttachment(model.Attachment{CaseID: id, FileName: "外部様式.xlsx", Size: 3,
		SHA256: shaOf("old"), UploadedBy: user["a"], Kind: model.AttachmentTemplate,
		TemplateState: model.TemplateCurrent, Route: model.ReferenceSharedFolder,
		Location: `\\server\share\old.xlsx`, Label: "旧"})
	if err != nil {
		t.Fatal(err)
	}
	newExtID, _, err := st.CreateTemplateReplacement(model.Attachment{CaseID: id, FileName: "外部様式2.xlsx",
		Size: 3, SHA256: shaOf("new"), UploadedBy: user["a"], Route: model.ReferenceApprovalSystem,
		DocumentNumber: "TMPL-2", Label: "現行"}, extID, "改訂")
	if err != nil {
		t.Fatal(err)
	}
	writeStored(t, st, id, "uploaded-template", "bytes")
	if _, err := st.CreateAttachment(model.Attachment{CaseID: id, FileName: "保存様式.csv", Size: 5,
		StorageName: "uploaded-template", SHA256: shaOf("bytes"), UploadedBy: user["a"],
		Kind: model.AttachmentTemplate, TemplateState: model.TemplateCurrent}); err != nil {
		t.Fatal(err)
	}
	if search("外部様式2", org["c"], user["c"]) != 1 {
		t.Fatal("external template search")
	}
	_ = st.DeleteAttachment(newExtID)
	if search("外部様式2", org["a"], user["a"]) != 0 {
		t.Fatal("deleted external template in search")
	}
	if ok, _ := st.RestoreAttachment(newExtID); !ok {
		t.Fatal("restore external template")
	}
	dup, err := st.DuplicateCase(id, user["a"])
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := st.GetCase(dup); c.FileHandoff != model.FileHandoffReference {
		t.Fatal("duplicate policy")
	}
	next, err := st.CreateNextEdition(id, user["a"])
	if err != nil {
		t.Fatal(err)
	}
	atts, _ := st.ListAttachments(next)
	var sawExt, sawBytes bool
	for _, a := range atts {
		sawExt = sawExt || (a.IsExternal() && a.DocumentNumber == "TMPL-2" && a.Label == "現行")
		sawBytes = sawBytes || (!a.IsExternal() && a.FileName == "保存様式.csv")
	}
	if !sawExt || !sawBytes {
		t.Fatalf("next templates %+v", atts)
	}
	if c, _ := st.GetCase(next); c.FileHandoff != model.FileHandoffReference {
		t.Fatal("next policy")
	}

	// Upload exception accepts bytes and references, and cannot be
	// switched back while bytes remain.
	up := mk(NewCase{Kind: model.CaseKindInternal, Title: "例外", SenderOrgID: org["a"], OwnerOrgID: org["a"],
		OwnerUserID: user["a"], Status: model.CaseSent, ResponseMethod: model.ResponseFile,
		FileHandoff: model.FileHandoffUpload, RecipientOrg: []int64{org["b"]}})
	urecs, _ := st.ListRecipients(up)
	writeStored(t, st, up, "x", "x")
	if _, err := st.CreateSubmission(urecs[0].ID, user["b"], "", false,
		[]model.SubmissionFile{{FileName: "x.csv", Size: 1, StorageName: "x", SHA256: shaOf("x")}},
		[]model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{Route: model.ReferenceEmail, DocumentNumber: "M1"}}}); err != nil {
		t.Fatal(err)
	}
	c, _ := st.GetCase(up)
	if err := st.UpdateCaseBasics(up, CaseBasics{Title: c.Title, OwnerUserID: c.OwnerUserID,
		ResponseMethod: c.ResponseMethod, FileHandoff: model.FileHandoffReference}); err != ErrStoredFileBytes {
		t.Fatalf("switch with bytes err %v", err)
	}

	// Form response unchanged; final reference is consolidator-only
	// in search and final bytes obey the case policy.
	in := mk(NewCase{Kind: model.CaseKindExternalIncoming, Title: "省照会", SenderOrgID: org["x"], OwnerOrgID: org["a"],
		OwnerUserID: user["a"], Status: model.CaseInProgress, ResponseMethod: model.ResponseForm,
		Questions:    []model.Question{{Label: "件数", Type: model.QuestionNumber, Required: true}},
		RecipientOrg: []int64{org["b"], org["c"]}})
	qs, _ := st.ListQuestions(in)
	irecs, _ := st.ListRecipients(in)
	if _, err := st.SubmitFormAnswers(irecs[0].ID, map[int64]string{qs[0].ID: "3"},
		FormSubmissionMeta{ActorID: user["b"]}); err != nil {
		t.Fatal(err)
	}
	when := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)
	if _, err := st.CreateFinalSubmission(in, user["a"], when, "external_system", "環1", "",
		[]model.FinalSubmissionFile{{FileName: "f.csv", StorageName: "f", SHA256: shaOf("f")}}, nil); err != ErrFileBytesNotAllowed {
		t.Fatalf("final bytes err %v", err)
	}
	fin, err := st.CreateFinalSubmission(in, user["a"], when, "external_system", "環1", "", nil,
		[]model.FinalSubmissionLink{{ExternalFileReference: model.ExternalFileReference{Route: model.ReferenceNationalSystem,
			DocumentNumber: "NAT-1", FileName: "FINALREF.xlsx", SHA256: hash}}})
	if err != nil {
		t.Fatal(err)
	}
	if search("FINALREF", org["a"], user["a"]) != 1 || search("FINALREF", org["b"], user["b"]) != 0 {
		t.Fatal("final reference search privacy")
	}

	// Same declared hash hides carried submitted rows and the final
	// row in their own cases only when reported in that case. Here
	// the submitted report must not touch another case.
	item, err := st.LookupAccidentItem(AccidentSubmissionRef, v1.Links[0].ID, id)
	if err != nil || item.AffectedRows != 2 {
		t.Fatalf("lookup %+v %v", item, err)
	}
	if n, err := st.HideAccidentItem(user["a"], AccidentSubmissionRef, v1.Links[0].ID, id, model.HidePersonalData); err != nil || n != 2 {
		t.Fatalf("hide %d %v", n, err)
	}
	subs, _ := st.ListSubmissionsForRecipient(recB.ID)
	for _, v := range subs {
		if !v.Links[0].IsHidden() || v.Links[0].ExternalFileReference != (model.ExternalFileReference{}) {
			t.Fatalf("unmasked %+v", v.Links[0])
		}
	}
	if search("SECRETREF", org["a"], user["a"]) != 0 {
		t.Fatal("hidden reference in search")
	}
	if _, err := st.HideAccidentItem(user["a"], AccidentFinalRef, fin.Links[0].ID, in, model.HideConfidential); err != nil {
		t.Fatal(err)
	}
	rep, err := st.PurgeHiddenItems()
	if err != nil || rep.ReferenceRowsPurged != 3 {
		t.Fatalf("purge %+v %v", rep, err)
	}
	var left int
	_ = st.db.QueryRow(`SELECT (SELECT COUNT(*) FROM submission_links WHERE document_number='SECRET-DOC') +
		(SELECT COUNT(*) FROM final_submission_links WHERE document_number='NAT-1')`).Scan(&left)
	if left != 0 {
		t.Fatal("purged reference metadata remains")
	}
	if report, err := Check(st.path, CheckOptions{}); err != nil || report.ExternalReferences == 0 {
		t.Fatalf("check external %+v %v", report, err)
	}
	result, err := Backup(st.path, filepath.Join(t.TempDir(), "backups"), BackupOptions{Now: time.Date(2026, 12, 11, 9, 0, 0, 0, time.Local)})
	if err != nil || result.Manifest.ExternalReferences == 0 {
		t.Fatalf("backup external %+v %v", result, err)
	}
}

func TestExternalReferenceMigration0011And0023(t *testing.T) {
	st, err := Open(legacyDB(t, "0011_question_types.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := st.GetCase(1); c.FileHandoff != model.FileHandoffReference {
		t.Fatalf("0011 policy %s", c.FileHandoff)
	}
	st.Close()

	path := legacyDB(t, "0023_attachment_sha256.sql")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`INSERT INTO cases(id,direction,kind,owner_org_id,title,sender_org_id,owner_user_id,status,response_method,links_allowed) VALUES
		 (10,'outgoing','internal',1,'ref',1,1,'sent','file',1),
		 (11,'outgoing','internal',1,'sub bytes',1,1,'sent','file',1),
		 (12,'incoming','external_incoming',1,'final bytes',3,1,'in_progress','file',1),
		 (13,'outgoing','internal',1,'files only',1,1,'sent','file',0),
		 (14,'outgoing','internal',1,'form',1,1,'sent','form',1),
		 (15,'incoming','external_incoming',1,'form final bytes',3,1,'in_progress','form',1),
		 (16,'outgoing','internal',1,'purged only',1,1,'sent','file',1)`,
		`INSERT INTO case_recipients(id,case_id,org_id,status) VALUES (10,10,2,'sent'),(11,11,2,'sent'),(16,16,2,'sent')`,
		`INSERT INTO submissions(id,case_recipient_id,version) VALUES (10,10,1),(11,11,1),(16,16,1)`,
		`INSERT INTO submission_files(submission_id,file_name,storage_name,sha256) VALUES (11,'a.csv','stored','h'),(16,'','', '')`,
		`INSERT INTO submission_links(submission_id,location,label) VALUES (10,'\\server\share\a.xlsx','共有'),(10,'https://example.jp/a.xlsx','web')`,
		`INSERT INTO final_submissions(id,case_id,version,submitted_at,method) VALUES (12,12,1,'2026-12-10T00:00:00Z','mail'),(15,15,1,'2026-12-10T00:00:00Z','mail')`,
		`INSERT INTO final_submission_files(final_submission_id,file_name,storage_name,sha256) VALUES (12,'f.csv','stored','h'),(15,'f.csv','stored2','h')`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[int64]string{10: "reference", 11: "upload", 12: "upload", 13: "upload", 14: "reference", 15: "upload", 16: "reference"}
	for id, policy := range want {
		if c, _ := st.GetCase(id); c.FileHandoff != policy {
			t.Errorf("case %d policy %s want %s", id, c.FileHandoff, policy)
		}
	}
	subs, _ := st.ListSubmissionsForCase(10)
	if len(subs) != 1 || len(subs[0].Links) != 2 || subs[0].Links[0].Route != model.ReferenceSharedFolder ||
		subs[0].Links[1].Route != model.ReferenceOther || subs[0].Links[0].SHA256 != "" {
		t.Fatalf("legacy links %+v", subs)
	}
	st.Close()
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
}
