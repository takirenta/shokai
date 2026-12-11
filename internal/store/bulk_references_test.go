package store

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/transform"

	"shokai/internal/model"
)

type bulkWorld struct {
	st    *Store
	org   map[string]int64
	user  map[string]int64
	actor model.User
}

func newBulkWorld(t *testing.T) *bulkWorld {
	t.Helper()
	w := &bulkWorld{st: newTestStore(t), org: map[string]int64{}, user: map[string]int64{}}
	for _, k := range []string{"a", "b", "c", "d", "x", "y"} {
		kind := model.OrgKindInternal
		if k == "x" || k == "y" {
			kind = model.OrgKindExternal
		}
		id, err := w.st.CreateOrganizationFull(model.Organization{
			Name: "部署" + k, Code: k, Kind: kind, Active: true})
		if err != nil {
			t.Fatal(err)
		}
		w.org[k] = id
		if kind == model.OrgKindInternal {
			w.user[k], err = w.st.CreateUser(id, "担当"+k, k+"@x.jp", model.RoleStaff, "x", false)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	w.actor, _ = w.st.GetUser(w.user["a"])
	return w
}

func (w *bulkWorld) mk(t *testing.T, nc NewCase) int64 {
	t.Helper()
	id, err := w.st.CreateCase(nc)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (w *bulkWorld) caseTo(t *testing.T, title string, orgs ...string) int64 {
	t.Helper()
	var ids []int64
	for _, o := range orgs {
		ids = append(ids, w.org[o])
	}
	return w.mk(t, NewCase{Kind: model.CaseKindInternal, Title: title,
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], OwnerUserID: w.user["a"],
		Status: model.CaseSent, ResponseMethod: model.ResponseFile, RecipientOrg: ids})
}

func (w *bulkWorld) uid(id int64) string {
	c, _ := w.st.GetCase(id)
	return c.UID()
}

func (w *bulkWorld) rec(t *testing.T, caseID int64, org string) model.Recipient {
	t.Helper()
	recs, _ := w.st.ListRecipients(caseID)
	for _, r := range recs {
		if r.OrgID == w.org[org] {
			return r
		}
	}
	t.Fatalf("no recipient %s on %d", org, caseID)
	return model.Recipient{}
}

// bulkRow is one clean row; tests mutate fields by column index.
func bulkRow(uid, unit, doc string) []string {
	return []string{uid, unit, "approval_system", doc, "", doc + ".xlsx", "123",
		shaOf(doc), "2026-12-10 09:30", "other", ""}
}

func bulkTable(t *testing.T, comma rune, rows ...[]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	wr := csv.NewWriter(&buf)
	wr.Comma = comma
	if err := wr.Write(bulkReferenceColumns); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if err := wr.Write(r); err != nil {
			t.Fatal(err)
		}
	}
	wr.Flush()
	return buf.Bytes()
}

func TestBulkReferencesCompleteSetsExternalAndIdempotency(t *testing.T) {
	w := newBulkWorld(t)
	id := w.caseTo(t, "売上実績", "b", "c")
	// A legacy external-outgoing record, inserted directly: bulk
	// reference recording must still finish existing records.
	ext := insertLegacyExternalOutgoing(t, w.st, NewCase{Title: "取引先調査",
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], OwnerUserID: w.user["a"],
		Status: model.CaseSent, ResponseMethod: model.ResponseFile,
		RecipientOrg: []int64{w.org["x"]}})
	recB, recC, recX := w.rec(t, id, "b"), w.rec(t, id, "c"), w.rec(t, ext, "x")
	// b already submitted one reference directly: the bulk version
	// is the complete set around it, never a replacement.
	if _, err := w.st.CreateSubmission(recB.ID, w.user["b"], "", false, nil,
		[]model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{
			Route: model.ReferenceEmail, DocumentNumber: "OLD-B", FileName: "old.xlsx"}}}); err != nil {
		t.Fatal(err)
	}
	later := bulkRow(w.uid(id), "b", "B-3")
	later[8] = "2026-12-10 15:00"
	shared := bulkRow(w.uid(id), "b", "")
	shared[2], shared[4], shared[5] = "shared_folder", `\\server\share\b2.xlsx`, "b2.xlsx"
	shared[7] = shaOf("B-2")
	mailC := bulkRow(w.uid(id), "c", "MAIL-C")
	mailC[2], mailC[9] = "email", "mail"
	mailX := bulkRow(w.uid(ext), "x", "MAIL-X")
	mailX[2], mailX[9], mailX[10] = "メール", "メール", "返信メール"
	data := bulkTable(t, ',', bulkRow(w.uid(id), "b", "B-1"), shared, later, mailC, mailX)

	plan, err := w.st.PreviewBulkReferences(data, w.actor)
	if err != nil || plan.HasErrors() {
		t.Fatalf("preview %+v %v", plan, err)
	}
	if len(plan.Groups) != 4 || plan.Count(BulkReferenceNew) != 4 {
		t.Fatalf("groups %+v", plan.Groups)
	}
	if g := plan.Groups[0]; g.Version != 2 || len(g.Lines) != 2 || g.CarriedReferences != 1 {
		t.Fatalf("first b group %+v", g)
	}
	if subs, _ := w.st.ListSubmissionsForRecipient(recB.ID); len(subs) != 1 {
		t.Fatal("preview wrote something")
	}
	if _, err := w.st.ApplyBulkReferences(data, w.actor, plan.Fingerprint()); err != nil {
		t.Fatal(err)
	}
	subs, _ := w.st.ListSubmissionsForRecipient(recB.ID)
	if len(subs) != 3 || len(subs[1].Links) != 3 || len(subs[2].Links) != 4 {
		t.Fatalf("b versions %+v", subs)
	}
	if !subs[1].Links[0].Carried || subs[1].Links[0].DocumentNumber != "OLD-B" ||
		subs[1].Links[1].Carried || !subs[1].Proxy ||
		subs[1].ReceivedAt.UTC().Format("2006-01-02 15:04") != "2026-12-10 00:30" ||
		subs[1].ReceivedMethod != model.ReceivedByOther {
		t.Fatalf("b v2 %+v", subs[1])
	}
	for _, rec := range []model.Recipient{recB, recC, recX} {
		got, _ := w.st.GetRecipient(rec.ID)
		if got.Status != model.RecipientAnswered {
			t.Errorf("recipient %d status %s", rec.ID, got.Status)
		}
	}
	if subs, _ := w.st.ListSubmissionsForRecipient(recX.ID); len(subs) != 1 ||
		subs[0].Links[0].Route != model.ReferenceEmail || subs[0].Links[0].Note != "返信メール" {
		t.Fatalf("external %+v", subs)
	}
	// Audit says the proxy facts and none of the contents; the
	// internal units were told, in the same transaction.
	audit, _ := w.st.ListAuditForCase(id)
	joined := ""
	for _, a := range audit {
		joined += a.Action + " " + a.Detail + "\n"
	}
	if !strings.Contains(joined, "一括参照記録") || !strings.Contains(joined, "2026-12-10 09:30") {
		t.Errorf("audit:\n%s", joined)
	}
	for _, secret := range []string{"B-1", "b2.xlsx", "server", shaOf("B-1"), "MAIL-C"} {
		if strings.Contains(joined, secret) {
			t.Errorf("audit leaked %q:\n%s", secret, joined)
		}
	}
	notesB, _ := w.st.ListNotifications(w.user["b"], 10)
	notesC, _ := w.st.ListNotifications(w.user["c"], 10)
	if len(notesB) != 2 || len(notesC) != 1 || notesB[0].Kind != model.NotifyProxySubmission {
		t.Fatalf("notifications b=%+v c=%+v", notesB, notesC)
	}

	// The same export again: every receipt is already on record,
	// applying writes no version and sends no notification.
	again, err := w.st.PreviewBulkReferences(data, w.actor)
	if err != nil || again.HasErrors() || again.Count(BulkReferenceAlready) != 4 ||
		again.Count(BulkReferenceNew) != 0 {
		t.Fatalf("again %+v %v", again, err)
	}
	if _, err := w.st.ApplyBulkReferences(data, w.actor, again.Fingerprint()); err != nil {
		t.Fatal(err)
	}
	if subs, _ := w.st.ListSubmissionsForRecipient(recB.ID); len(subs) != 3 {
		t.Fatalf("idempotency: %d versions", len(subs))
	}
	if notes, _ := w.st.ListNotifications(w.user["b"], 10); len(notes) != 2 {
		t.Fatalf("idempotency notifications %d", len(notes))
	}
}

func TestBulkReferencesEncodingsAndTSV(t *testing.T) {
	w := newBulkWorld(t)
	mk := func(title, doc string) (int64, []string) {
		id := w.caseTo(t, title, "b")
		row := bulkRow(w.uid(id), "b", doc)
		row[5], row[10] = "実績表.xlsx", "決裁済み"
		return id, row
	}
	_, r1 := mk("BOM", "BOM-1")
	bom := append([]byte{0xEF, 0xBB, 0xBF}, bulkTable(t, ',', r1)...)
	_, r2 := mk("SJIS", "SJIS-1")
	sjis, _, err := transform.Bytes(japanese.ShiftJIS.NewEncoder(), bulkTable(t, ',', r2))
	if err != nil {
		t.Fatal(err)
	}
	id3, r3 := mk("TSV", "TSV-1")
	for name, tc := range map[string]struct {
		data              []byte
		encoding, delimit string
	}{
		"bom":  {bom, "UTF-8（BOM付き）", "CSV"},
		"sjis": {sjis, "Shift_JIS", "CSV"},
		"tsv":  {bulkTable(t, '\t', r3), "UTF-8", "TSV"},
	} {
		plan, err := w.st.PreviewBulkReferences(tc.data, w.actor)
		if err != nil || plan.HasErrors() || plan.Encoding != tc.encoding || plan.Delimiter != tc.delimit {
			t.Fatalf("%s plan %+v %v", name, plan, err)
		}
		if _, err := w.st.ApplyBulkReferences(tc.data, w.actor, plan.Fingerprint()); err != nil {
			t.Fatalf("%s apply %v", name, err)
		}
	}
	subs, _ := w.st.ListSubmissionsForRecipient(w.rec(t, id3, "b").ID)
	if len(subs) != 1 || subs[0].Links[0].FileName != "実績表.xlsx" {
		t.Fatalf("tsv subs %+v", subs)
	}
}

func TestBulkReferencesErrorsPrivacyAndStates(t *testing.T) {
	w := newBulkWorld(t)
	id := w.caseTo(t, "通常", "a", "b", "c")
	hidden := w.mk(t, NewCase{Kind: model.CaseKindInternal, Title: "秘密の案件",
		SenderOrgID: w.org["d"], OwnerOrgID: w.org["d"], Status: model.CaseSent,
		ResponseMethod: model.ResponseFile, RecipientOrg: []int64{w.org["c"]}})
	notOwner := w.mk(t, NewCase{Kind: model.CaseKindInternal, Title: "他部署の取りまとめ",
		SenderOrgID: w.org["b"], OwnerOrgID: w.org["b"], Status: model.CaseSent,
		ResponseMethod: model.ResponseFile, RecipientOrg: []int64{w.org["a"]}})
	form := w.mk(t, NewCase{Kind: model.CaseKindInternal, Title: "画面入力",
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], Status: model.CaseSent,
		ResponseMethod: model.ResponseForm, RecipientOrg: []int64{w.org["b"]},
		Questions: []model.Question{{Label: "数", Type: model.QuestionNumber}}})
	closed := w.caseTo(t, "締切済み", "b")
	_ = w.st.UpdateCaseStatus(closed, model.CaseClosed)
	draft := w.mk(t, NewCase{Kind: model.CaseKindInternal, Title: "下書き",
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], Status: model.CaseDraft,
		ResponseMethod: model.ResponseFile, RecipientOrg: []int64{w.org["b"]}})
	review := w.caseTo(t, "確認中と例外", "b", "c", "d")
	_ = w.st.UpdateRecipientStatus(w.rec(t, review, "b").ID, model.RecipientReviewing)
	_ = w.st.SetRecipientStatusWithReason(w.rec(t, review, "c").ID, model.RecipientExcluded, "対象外", w.user["a"])
	_ = w.st.SetRecipientStatusWithReason(w.rec(t, review, "d").ID, model.RecipientNotApplicable, "該当なし", w.user["a"])

	mutate := func(row []string, i int, v string) []string { row[i] = v; return row }
	rows := [][]string{
		bulkRow(w.uid(hidden), "c", "H-1"),                              // 2 invisible
		bulkRow("SHK-999999", "c", "H-2"),                               // 3 nonexistent
		bulkRow(w.uid(notOwner), "a", "N-1"),                            // 4
		bulkRow(w.uid(form), "b", "F-1"),                                // 5
		bulkRow(w.uid(id), "a", "OWN-1"),                                // 6 own unit
		bulkRow(w.uid(id), "d", "NOTREC-1"),                             // 7 not a recipient
		bulkRow(w.uid(id), "B", "CODE-1"),                               // 8 code is exact
		bulkRow(w.uid(closed), "b", "CL-1"),                             // 9
		bulkRow(w.uid(draft), "b", "DR-1"),                              // 10
		bulkRow(w.uid(review), "b", "RV-1"),                             // 11 reviewing
		bulkRow(w.uid(review), "c", "EX-1"),                             // 12 excluded
		bulkRow(w.uid(review), "d", "NA-1"),                             // 13 not applicable
		mutate(bulkRow(w.uid(id), "b", "R-1"), 2, "carrier-pigeon"),     // 14
		mutate(bulkRow(w.uid(id), "b", "R-2"), 8, "2026-12-10"),         // 15 date only
		mutate(bulkRow(w.uid(id), "b", "R-3"), 8, "2999-12-10 09:30"),   // 16
		mutate(bulkRow(w.uid(id), "b", "R-4"), 7, "xyz"),                // 17
		mutate(mutate(bulkRow(w.uid(id), "b", ""), 5, "x.xlsx"), 7, ""), // 18 no doc/location
		mutate(bulkRow(w.uid(id), "b", "R-5"), 6, "1,234"),              // 19
		bulkRow(w.uid(id), "b", "DUP-1"),                                // 20
		bulkRow(w.uid(id), "b", "DUP-1"),                                // 21 duplicate row
		mutate(bulkRow("123", "b", "U-1"), 0, "123"),                    // 22
	}
	plan, err := w.st.PreviewBulkReferences(bulkTable(t, ',', rows...), w.actor)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.HasErrors() {
		t.Fatal("expected errors")
	}
	byLine := map[int]BulkReferenceRow{}
	for _, r := range plan.Rows {
		byLine[r.Line] = r
	}
	if fmt.Sprint(byLine[2].Errors) != fmt.Sprint(byLine[3].Errors) ||
		byLine[2].CaseTitle != "" || byLine[2].CaseID != 0 {
		t.Fatalf("oracle: invisible %+v nonexistent %+v", byLine[2], byLine[3])
	}
	for line, want := range map[int]string{
		4: "取りまとめ部署の案件ではありません", 5: "画面入力", 6: "自分の部署",
		7: "担当先ではありません", 8: "完全一致", 9: "締切・完了", 10: "下書き",
		11: "確認中", 12: "対象外", 13: "該当なし", 14: "route は", 15: "日付だけ",
		16: "未来", 17: "SHA-256", 18: "少なくとも一方", 19: "size は",
		21: "20行目と重複", 22: "UID全体",
	} {
		if !strings.Contains(strings.Join(byLine[line].Errors, " "), want) {
			t.Errorf("line %d errors %v, want %q", line, byLine[line].Errors, want)
		}
	}
	// One error stops the whole file, including its clean rows.
	if _, err := w.st.ApplyBulkReferences(bulkTable(t, ',', rows...), w.actor, ""); err != ErrImportInvalid {
		t.Fatalf("apply invalid %v", err)
	}
	if subs, _ := w.st.ListSubmissionsForRecipient(w.rec(t, id, "b").ID); len(subs) != 0 {
		t.Fatal("invalid file wrote a version")
	}
}

func TestBulkReferencesRollbackStaleAndMaskedUID(t *testing.T) {
	w := newBulkWorld(t)
	id := w.caseTo(t, "巻き戻し", "b", "c")
	data := bulkTable(t, ',', bulkRow(w.uid(id), "b", "RB-B"), bulkRow(w.uid(id), "c", "RB-C"))
	plan, _ := w.st.PreviewBulkReferences(data, w.actor)
	// A failure part-way through the transaction (c's notification)
	// rolls b's already-written version back with it.
	if _, err := w.st.db.Exec(`CREATE TRIGGER bulk_boom BEFORE INSERT ON notifications
		WHEN NEW.body LIKE '%部署c%' BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.ApplyBulkReferences(data, w.actor, plan.Fingerprint()); err == nil {
		t.Fatal("expected the trigger to fail the apply")
	}
	_, _ = w.st.db.Exec(`DROP TRIGGER bulk_boom`)
	for _, org := range []string{"b", "c"} {
		if subs, _ := w.st.ListSubmissionsForRecipient(w.rec(t, id, org).ID); len(subs) != 0 {
			t.Fatalf("rollback left %s versions", org)
		}
	}
	if audit, _ := w.st.ListAuditForCase(id); len(audit) != 0 {
		t.Fatalf("rollback left audit %+v", audit)
	}
	// The database moving after the preview is stale, not a write.
	_ = w.st.UpdateRecipientStatus(w.rec(t, id, "b").ID, model.RecipientDrafting)
	if _, err := w.st.ApplyBulkReferences(data, w.actor, plan.Fingerprint()); err != ErrImportStale {
		t.Fatalf("stale %v", err)
	}
	if subs, _ := w.st.ListSubmissionsForRecipient(w.rec(t, id, "b").ID); len(subs) != 0 {
		t.Fatal("stale apply wrote")
	}

	// Periodic: the masked export UID works only while the root is
	// invisible to the actor, as in search.
	root := w.mk(t, NewCase{Kind: model.CaseKindInternal, Title: "月次 初回",
		SenderOrgID: w.org["d"], OwnerOrgID: w.org["d"], Status: model.CaseClosed,
		Cadence: model.CadenceMonthly, Deadline: "2026-01-15",
		ResponseMethod: model.ResponseFile, RecipientOrg: []int64{w.org["c"]}})
	_, _ = w.st.db.Exec(`UPDATE cases SET series_id=? WHERE id=?`, root, root)
	edition := w.mk(t, NewCase{Kind: model.CaseKindInternal, Title: "月次 次回",
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], Status: model.CaseSent,
		Cadence: model.CadenceMonthly, Deadline: "2026-02-15",
		PreviousCaseID: root, SeriesID: root, ResponseMethod: model.ResponseFile,
		RecipientOrg: []int64{w.org["b"]}})
	masked := fmt.Sprintf("SHK-P%d-%06d", edition, edition)
	plan, err := w.st.PreviewBulkReferences(
		bulkTable(t, ',', bulkRow(masked, "b", "MASK-1")), w.actor)
	if err != nil || plan.HasErrors() || plan.Rows[0].ResolvedUID != w.uid(edition) {
		t.Fatalf("masked %+v %v", plan, err)
	}
	plan, _ = w.st.PreviewBulkReferences(
		bulkTable(t, ',', bulkRow(strings.ToLower(w.uid(edition)), "b", "MASK-2")), w.actor)
	if plan.HasErrors() {
		t.Fatalf("in-app periodic UID %+v", plan.Rows)
	}
}

func TestBulkReferencesIncomingUploadCarryAndClosedIdempotency(t *testing.T) {
	w := newBulkWorld(t)
	in := w.mk(t, NewCase{Kind: model.CaseKindExternalIncoming, Title: "省照会",
		SenderOrgID: w.org["x"], OwnerOrgID: w.org["a"], OwnerUserID: w.user["a"],
		Status: model.CaseNotStarted, ResponseMethod: model.ResponseFile,
		RecipientOrg: []int64{w.org["b"]}})
	up := w.mk(t, NewCase{Kind: model.CaseKindInternal, Title: "アップロード例外",
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], Status: model.CaseSent,
		ResponseMethod: model.ResponseFile, FileHandoff: model.FileHandoffUpload,
		RecipientOrg: []int64{w.org["b"]}})
	recUp := w.rec(t, up, "b")
	if _, err := w.st.CreateSubmission(recUp.ID, w.user["b"], "", false,
		[]model.SubmissionFile{{FileName: "kept.xlsx", StorageName: "kept", SHA256: shaOf("kept")}},
		nil); err != nil {
		t.Fatal(err)
	}
	slash := bulkRow(w.uid(in), "b", "IN-1")
	slash[8] = "2026/12/10 09:30:05"
	data := bulkTable(t, ',', slash, bulkRow(w.uid(up), "b", "UP-1"))
	plan, _ := w.st.PreviewBulkReferences(data, w.actor)
	if plan.HasErrors() {
		t.Fatalf("plan %+v", plan.Rows)
	}
	if _, err := w.st.ApplyBulkReferences(data, w.actor, plan.Fingerprint()); err != nil {
		t.Fatal(err)
	}
	if c, _ := w.st.GetCase(in); c.Status != model.CaseInProgress {
		t.Errorf("incoming status %s", c.Status)
	}
	subs, _ := w.st.ListSubmissionsForRecipient(recUp.ID)
	if len(subs) != 2 || len(subs[1].Files) != 1 || !subs[1].Files[0].Carried ||
		len(subs[1].Links) != 1 {
		t.Fatalf("upload carry %+v", subs)
	}
	// A reference already in the latest set, at a different receipt,
	// is an error; eleven additions in one receipt are too many.
	dup := bulkRow(w.uid(up), "b", "UP-1")
	dup[8] = "2026-12-10 16:00"
	plan, _ = w.st.PreviewBulkReferences(bulkTable(t, ',', dup), w.actor)
	if !strings.Contains(strings.Join(plan.Rows[0].Errors, " "), "最新版") {
		t.Errorf("duplicate latest %+v", plan.Rows[0])
	}
	var many [][]string
	for i := 0; i < 11; i++ {
		many = append(many, bulkRow(w.uid(up), "b", fmt.Sprintf("M-%d", i)))
	}
	plan, _ = w.st.PreviewBulkReferences(bulkTable(t, ',', many...), w.actor)
	if !strings.Contains(strings.Join(plan.Rows[0].Errors, " "), "10件まで") {
		t.Errorf("too many %+v", plan.Rows[0])
	}
	// The exact table after review starts is still a no-op.
	_ = w.st.UpdateRecipientStatus(recUp.ID, model.RecipientReviewing)
	_ = w.st.UpdateRecipientStatus(w.rec(t, in, "b").ID, model.RecipientReviewing)
	plan, _ = w.st.PreviewBulkReferences(data, w.actor)
	if plan.HasErrors() || plan.Count(BulkReferenceAlready) != 2 {
		t.Fatalf("closed idempotency %+v", plan)
	}
}
