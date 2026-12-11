package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shokai/internal/model"
)

// Migration 0025's derived index: it follows the ledger through
// every write path, it never widens what a keyword may see, short
// and literal keywords keep the exact old semantics, and check /
// rebuild / backup treat it as what it is — derived.

func TestSearchIndexFollowsLedger(t *testing.T) {
	w := newSearchWorld(t)
	id := w.mk(t, NewCase{Kind: "internal", Title: "旧件名マーカー",
		Description: "旧説明マーカー", Basis: "旧根拠マーカー", DocNumber: "旧番号マーカー",
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], OwnerUserID: w.user["a"],
		Status: "sent", FileHandoff: model.FileHandoffUpload,
		RecipientOrg: []int64{w.org["b"]}})
	if _, err := w.st.AddWatcher(id, w.user["w"], w.user["a"]); err != nil {
		t.Fatal(err)
	}

	// A case edit: the new text is findable, the old text is gone,
	// in the same transaction as the edit.
	c, _ := w.st.GetCase(id)
	if err := w.st.UpdateCaseBasics(id, CaseBasics{Title: "新件名シグマ",
		Description: "新説明シグマ", Basis: "新根拠シグマ", DocNumber: "新番号シグマ",
		OwnerUserID: w.user["a"], ResponseMethod: c.ResponseMethod}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"旧件名", "旧説明", "旧根拠", "旧番号"} {
		w.want(t, "a", q)
	}
	for _, q := range []string{"新件名", "新説明", "新根拠", "新番号"} {
		w.want(t, "a", q, id)
	}

	// Becoming periodic changes the UID, and a series link changes
	// it again; each time only the current UID is in the index.
	plain := fmt.Sprintf("SHK-%06d", id)
	w.want(t, "a", plain, id)
	if err := w.st.UpdateCaseBasics(id, CaseBasics{Title: "新件名シグマ",
		Description: "新説明シグマ", Basis: "新根拠シグマ", DocNumber: "新番号シグマ",
		OwnerUserID: w.user["a"], ResponseMethod: c.ResponseMethod,
		Cadence: model.CadenceAnnual}); err != nil {
		t.Fatal(err)
	}
	w.want(t, "a", plain)
	w.want(t, "a", fmt.Sprintf("SHK-P%d-%06d", id, id), id)
	root := w.mk(t, NewCase{Kind: "internal", Title: "シリーズの根",
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], Status: "closed",
		Cadence: model.CadenceAnnual, RecipientOrg: []int64{w.org["b"]}})
	if _, err := w.st.db.Exec(`UPDATE cases SET series_id = ?, previous_case_id = ?
		WHERE id = ?`, root, root, id); err != nil {
		t.Fatal(err)
	}
	w.want(t, "a", fmt.Sprintf("SHK-P%d-%06d", root, id), id)
	// The masked candidate is indexed but the root is visible to a,
	// so the exact re-check still refuses it.
	w.want(t, "a", fmt.Sprintf("SHK-P%d-%06d", id, id))

	// A recipient added now is mapped now: recipients are read at
	// query time, never copied into the index.
	w.want(t, "a", "他担当課")
	if _, err := w.st.AddRecipients(id, []int64{w.org["c"]}); err != nil {
		t.Fatal(err)
	}
	w.want(t, "a", "他担当課", id)

	// Renames: the unit's new name, its former name through the
	// history row, and a renamed parent through the descendant's
	// rewritten path.
	o, _ := w.st.GetOrganization(w.org["b"])
	o.Name = "改名後タウ"
	if err := w.st.UpdateOrganizationFullBy(w.user["a"], o); err != nil {
		t.Fatal(err)
	}
	parent, _ := w.st.GetOrganization(w.org["parent"])
	parent.Name = "新親部ユプシロン"
	if err := w.st.UpdateOrganizationFullBy(w.user["a"], parent); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"改名後タウ", "提出課ベータ", "旧係アルファ", "ユプシロン"} {
		got := w.ids(t, "a", CaseFilter{Query: q})
		found := false
		for _, g := range got {
			found = found || g == id
		}
		if !found {
			t.Errorf("rename %q did not find case %d: %v", q, id, got)
		}
	}

	// An attachment leaves on logical deletion and returns on
	// restore.
	att, err := w.st.CreateAttachment(model.Attachment{CaseID: id,
		FileName: "添付ファイ.xlsx", StorageName: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	w.want(t, "w", "添付ファイ", id)
	if err := w.st.DeleteAttachment(att); err != nil {
		t.Fatal(err)
	}
	w.want(t, "a", "添付ファイ")
	if ok, err := w.st.RestoreAttachment(att); err != nil || !ok {
		t.Fatalf("restore %v %v", ok, err)
	}
	w.want(t, "w", "添付ファイ", id)

	// Submitted file and reference: consolidating and submitting
	// units only, and accident hiding removes each from search for
	// everyone, the consolidating unit included.
	recs, _ := w.st.ListRecipients(id)
	var bRow int64
	for _, r := range recs {
		if r.OrgID == w.org["b"] {
			bRow = r.ID
		}
	}
	sub, err := w.st.CreateSubmission(bRow, w.user["b"], "", false,
		[]model.SubmissionFile{{FileName: "提出カイ.xlsx", StorageName: "s2", SHA256: "h1"}},
		[]model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{
			Route: model.ReferenceApprovalSystem, DocumentNumber: "決裁1",
			FileName: "参照プサイ.xlsx"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"提出カイ", "参照プサイ"} {
		w.want(t, "a", q, id)
		w.want(t, "b", q, id)
		w.want(t, "c", q) // another recipient
		w.want(t, "w", q) // watcher
		w.want(t, "x", q)
	}
	if _, err := w.st.HideAccidentItem(w.user["a"], AccidentSubmissionFile,
		sub.Files[0].ID, id, model.HidePersonalData); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.HideAccidentItem(w.user["a"], AccidentSubmissionRef,
		sub.Links[0].ID, id, model.HideConfidential); err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"a", "b", "c", "w", "x"} {
		w.want(t, who, "提出カイ")
		w.want(t, who, "参照プサイ")
	}
}

func TestSearchIndexFinalReferencePrivacy(t *testing.T) {
	w := newSearchWorld(t)
	id := w.mk(t, NewCase{Kind: "external_incoming", Title: "受照会オメガ案件",
		SenderOrgID: w.org["e"], OwnerOrgID: w.org["a"], Status: "in_progress",
		FileHandoff: model.FileHandoffUpload, RecipientOrg: []int64{w.org["b"]}})
	if _, err := w.st.AddWatcher(id, w.user["w"], w.user["a"]); err != nil {
		t.Fatal(err)
	}
	fin, err := w.st.CreateFinalSubmission(id, w.user["a"],
		time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), model.FinalByExternalSystem,
		"環1", "",
		[]model.FinalSubmissionFile{{FileName: "最終実体ロー.xlsx", StorageName: "f1", SHA256: "h9"}},
		[]model.FinalSubmissionLink{{ExternalFileReference: model.ExternalFileReference{
			Route: model.ReferenceApprovalSystem, DocumentNumber: "決裁9",
			FileName: "最終参照ミュー.xlsx"}}})
	if err != nil {
		t.Fatal(err)
	}
	// The final reference name is the consolidating unit's alone —
	// not the recipient's, not a watcher's — in rows and in count.
	w.want(t, "a", "最終参照ミュー", id)
	for _, who := range []string{"b", "c", "w", "x"} {
		w.want(t, who, "最終参照ミュー")
		page, err := w.st.SearchCasesPage(CaseFilter{Query: "最終参照ミュー"},
			w.org[who], w.user[who], 1, 50)
		if err != nil || page.Total != 0 {
			t.Fatalf("final reference count for %s: %+v %v", who, page, err)
		}
	}
	// A final uploaded file was never searched and is not indexed.
	w.want(t, "a", "最終実体ロー")
	if _, err := w.st.HideAccidentItem(w.user["a"], AccidentFinalRef,
		fin.Links[0].ID, id, model.HideConfidential); err != nil {
		t.Fatal(err)
	}
	w.want(t, "a", "最終参照ミュー")
}

func TestSearchShortAndLiteralKeywords(t *testing.T) {
	w := newSearchWorld(t)
	mk := func(title, desc string) int64 {
		return w.mk(t, NewCase{Kind: "internal", Title: title, Description: desc,
			SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], Status: "sent",
			RecipientOrg: []int64{w.org["b"]}})
	}
	quoted := mk(`引用"符"案件`, "")
	stars := mk("abc*def (ghi)", "AND OR NEAR の語")
	accent := mk("ÉCLAIR 案件", "")
	span := mk("環境調", "査案件の説明")
	short := mk("短い語の案件", "")
	if _, err := w.st.CreateAttachment(model.Attachment{CaseID: short,
		FileName: "短語.xlsx", StorageName: "s1"}); err != nil {
		t.Fatal(err)
	}

	// Literal text, never FTS5 syntax: quotes, star, parentheses
	// and the operator words are ordinary characters.
	w.want(t, "a", `"符"`, quoted)
	w.want(t, "a", `用"符`, quoted)
	w.want(t, "a", "bc*d", stars)
	w.want(t, "a", "(gh", stars)
	w.want(t, "a", "AND", stars)
	w.want(t, "a", "NEAR", stars)
	// The trigram folding is wider than LIKE's ASCII-only folding,
	// and the exact re-check is what decides: É is not é, exactly
	// as before the index.
	w.want(t, "a", "ÉCL", accent)
	w.want(t, "a", "éclair")
	w.want(t, "a", "eclair")
	// No keyword spans two fields.
	w.want(t, "a", "環境調査")
	w.want(t, "a", "環境調", span)
	// One and two characters take the scanning legs, filenames
	// and their privacy included.
	w.want(t, "a", "短語", short)
	w.want(t, "b", "短語", short)
	w.want(t, "x", "短語")
	w.want(t, "a", "符", quoted)
	w.want(t, "a", "短 短語", short)
	w.want(t, "a", "短語 存在しない語")
}

func TestSearchIndexCheckRebuildAndBackup(t *testing.T) {
	w := newSearchWorldOn(t, newProductionTestStore(t)) // check/backup subject: see testdb_test.go
	id := w.mk(t, NewCase{Kind: "internal", Title: "索引検査カッパ",
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], Status: "sent",
		RecipientOrg: []int64{w.org["b"]}})
	report, err := Check(w.st.path, CheckOptions{})
	if err != nil || !report.OK() || len(report.SearchIndex) != len(searchIndexSources) {
		t.Fatalf("clean check %+v %v", report, err)
	}
	for _, c := range report.SearchIndex {
		if c.Source != c.Index {
			t.Fatalf("clean counts %+v", c)
		}
	}

	// Damage the index around the triggers: drop the case's row and
	// invent one. The invented row can expose nothing (the re-check
	// joins the ledger), the dropped row loses the indexed keyword
	// while the scanning short keyword still finds the case, and
	// check says so with the remedy.
	if _, err := w.st.db.Exec(`DELETE FROM search_case_fts WHERE rowid = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.db.Exec(`INSERT INTO search_case_fts (rowid, text)
		VALUES (99999, '偽物マーカー')`); err != nil {
		t.Fatal(err)
	}
	w.want(t, "a", "偽物マーカー")
	w.want(t, "a", "索引検査カッパ")
	w.want(t, "a", "カッ", id)
	// One dropped and one invented cancel in the case count, which
	// is the stated limit of counting: check alone cannot see it,
	// and only the rebuild below proves the text. Drop an
	// organization row too, so a count really disagrees.
	if report, err = Check(w.st.path, CheckOptions{}); err != nil || !report.OK() {
		t.Fatalf("cancelled-out damage %+v %v", report, err)
	}
	if _, err := w.st.db.Exec(`DELETE FROM search_organization_fts
		WHERE rowid = ?`, w.org["b"]); err != nil {
		t.Fatal(err)
	}
	report, err = Check(w.st.path, CheckOptions{})
	if err != nil || report.OK() ||
		!strings.Contains(strings.Join(report.Problems, "\n"), "rebuild-search") {
		t.Fatalf("damaged check %+v %v", report.Problems, err)
	}

	counts, err := w.st.RebuildSearchIndex()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range counts {
		if c.Source != c.Index {
			t.Fatalf("rebuilt counts %+v", c)
		}
	}
	w.want(t, "a", "索引検査カッパ", id)
	w.want(t, "a", "偽物マーカー")
	if report, err = Check(w.st.path, CheckOptions{}); err != nil || !report.OK() {
		t.Fatalf("check after rebuild %+v %v", report, err)
	}
	// Rebuilding a sound index is a no-op in effect.
	if _, err := w.st.RebuildSearchIndex(); err != nil {
		t.Fatal(err)
	}
	w.want(t, "a", "索引検査カッパ", id)

	// The snapshot carries the index with the database (VACUUM INTO
	// copies the trigram tables like any other), and it searches
	// and checks as it stands, with no rebuild on open.
	result, err := Backup(w.st.path, filepath.Join(t.TempDir(), "backups"), BackupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(result.Dir, "shokai.db")
	if report, err = Check(snap, CheckOptions{}); err != nil || !report.OK() ||
		len(report.SearchIndex) != len(searchIndexSources) {
		t.Fatalf("snapshot check %+v %v", report, err)
	}
	st, err := Open(snap)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p, err := st.SearchCasesPage(CaseFilter{Query: "索引検査カッパ"}, w.org["a"], w.user["a"], 1, 50)
	if err != nil || p.Total != 1 || p.Cases[0].ID != id {
		t.Fatalf("snapshot search %+v %v", p, err)
	}
}

func TestSearchIndexMigration0025(t *testing.T) {
	// From 0024, with a row of every searched kind already in the
	// ledger, hidden and deleted ones included.
	path := legacyDB(t, "0024_external_file_references.sql")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO attachments (id, case_id, file_name, storage_name)
			VALUES (1, 1, '移行様式デルタ.xlsx', '')`,
		`INSERT INTO attachments (id, case_id, file_name, storage_name, deleted_at)
			VALUES (2, 1, '削除済みデルタ.xlsx', '', '2026-01-01T00:00:00Z')`,
		`INSERT INTO submissions (id, case_recipient_id, version) VALUES (1, 1, 1)`,
		`INSERT INTO submission_files (id, submission_id, file_name, storage_name, sha256)
			VALUES (1, 1, '移行提出デルタ.xlsx', '', 'h')`,
		`INSERT INTO submission_links (id, submission_id, location, file_name)
			VALUES (1, 1, '', '移行参照デルタ.xlsx')`,
		`INSERT INTO submission_links (id, submission_id, location, file_name, hidden_at)
			VALUES (2, 1, '', '非表示デルタ.xlsx', '2026-01-01T00:00:00Z')`,
		`INSERT INTO organization_name_history (org_id, old_name, old_path, new_name)
			VALUES (2, '旧名デルタ', '旧名デルタ', '旧回答組織')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	db.Close()

	// Before the migration check skips the index — pending is a
	// warning, not an index problem — and applies nothing.
	report, err := Check(path, CheckOptions{})
	if err != nil || report.SearchIndex != nil || len(report.Migrations.Pending) == 0 {
		t.Fatalf("pre-migration check %+v %v", report, err)
	}
	for _, p := range report.Problems {
		if strings.Contains(p, "検索索引") {
			t.Fatalf("pending index reported as a problem: %s", p)
		}
	}

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	search := func(q string) int {
		t.Helper()
		p, err := st.SearchCasesPage(CaseFilter{Query: q}, 1, 1, 1, 50)
		if err != nil {
			t.Fatal(err)
		}
		return p.Total
	}
	for _, q := range []string{"internal", "移行様式デルタ", "移行提出デルタ",
		"移行参照デルタ", "旧名デルタ", "SHK-000001"} {
		if search(q) != 1 {
			t.Errorf("after 0025, %q = %d, want 1", q, search(q))
		}
	}
	for _, q := range []string{"削除済みデルタ", "非表示デルタ"} {
		if search(q) != 0 {
			t.Errorf("after 0025, %q = %d, want 0", q, search(q))
		}
	}
	counts, err := searchIndexCounts(st.db)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range counts {
		if c.Source != c.Index {
			t.Errorf("populated counts %+v", c)
		}
	}
	st.Close()
	st2, err := Open(path) // idempotent reopen
	if err != nil {
		t.Fatal(err)
	}
	st2.Close()

	// And from 0011, the long way: the index is populated by the
	// time the ledger is current.
	st, err = Open(legacyDB(t, "0011_question_types.sql"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if p, err := st.SearchCasesPage(CaseFilter{Query: "internal"}, 1, 1, 1, 50); err != nil ||
		p.Total != 1 || p.Cases[0].ID != 1 {
		t.Fatalf("0011 search after migration %+v %v", p, err)
	}
	if counts, err := searchIndexCounts(st.db); err != nil {
		t.Fatal(err)
	} else {
		for _, c := range counts {
			if c.Source != c.Index {
				t.Errorf("0011 counts %+v", c)
			}
		}
	}
}
