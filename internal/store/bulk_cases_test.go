package store

import (
	"bytes"
	"encoding/csv"
	"errors"
	"strings"
	"testing"

	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/transform"

	"shokai/internal/model"
)

func bulkCaseRow() []string {
	return []string{"internal", "売上実績の照会", "2026-12-20", "", "", "b;c", "", "", "", ""}
}

func bulkCaseTable(t *testing.T, comma rune, rows ...[]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	wr := csv.NewWriter(&buf)
	wr.Comma = comma
	if err := wr.Write(bulkCaseColumns); err != nil {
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

func countRows(t *testing.T, st *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := st.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestBulkCasesDraftsExternalAndAudit(t *testing.T) {
	w := newBulkWorld(t)
	colleague, err := w.st.CreateUser(w.org["a"], "同僚", "a2@x.jp", model.RoleStaff, "x", false)
	if err != nil {
		t.Fatal(err)
	}
	internal := bulkCaseRow()
	internal[2], internal[3] = "2026/12/20", "9:30"
	internal[6], internal[7], internal[8], internal[9] = "A2@x.jp", "依頼文です", "企第1号", "社内規程"
	external := []string{"外部への発照会（記録）", "取引先調査", "2027-01-15", "15:00",
		"upload", "x; y", "", "", "", ""}
	data := bulkCaseTable(t, ',', internal, external)

	plan, err := w.st.PreviewBulkCases(data, w.actor)
	if err != nil || plan.HasErrors() {
		t.Fatalf("preview %v %+v", err, plan)
	}
	if countRows(t, w.st, `SELECT COUNT(*) FROM cases`) != 0 {
		t.Fatal("preview wrote a case")
	}
	if plan.Rows[0].Deadline != "2026-12-20" || plan.Rows[0].DeadlineTime != "09:30" ||
		plan.Rows[0].OwnerUserID != colleague || plan.Rows[0].FileHandoff != model.FileHandoffReference {
		t.Fatalf("normalized row %+v", plan.Rows[0])
	}
	applied, err := w.st.ApplyBulkCases(data, w.actor, plan.Fingerprint())
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range applied.Rows {
		c, err := w.st.GetCase(r.CaseID)
		if err != nil {
			t.Fatal(err)
		}
		if c.Status != model.CaseDraft || c.ResponseMethod != model.ResponseFile ||
			c.SenderOrgID != w.org["a"] || c.OwnerOrgID != w.org["a"] || c.SentDate != "" ||
			r.UID != c.UID() {
			t.Errorf("row %d case %+v", i, c)
		}
		recs, _ := w.st.ListRecipients(c.ID)
		if len(recs) != 2 {
			t.Fatalf("row %d recipients %+v", i, recs)
		}
		for _, rec := range recs {
			if rec.Status != model.RecipientNotSent {
				t.Errorf("draft recipient not not_sent: %+v", rec)
			}
		}
	}
	c, _ := w.st.GetCase(applied.Rows[1].CaseID)
	if c.Kind != model.CaseKindExternalOutgoing || c.FileHandoff != model.FileHandoffUpload ||
		c.OwnerUserID != w.actor.ID {
		t.Errorf("external draft %+v", c)
	}
	if n := countRows(t, w.st, `SELECT COUNT(*) FROM notifications`); n != 0 {
		t.Errorf("drafts notified %d people", n)
	}
	if n := countRows(t, w.st, `SELECT COUNT(*) FROM audit_log WHERE action='case.create'`); n != 2 {
		t.Errorf("case.create audits %d", n)
	}
	if n := countRows(t, w.st, `SELECT COUNT(*) FROM audit_log WHERE action='case.bulk_create'`); n != 1 {
		t.Errorf("bulk audit %d", n)
	}
	// A re-upload is a new decision, and its preview says what it
	// would duplicate instead of skipping silently.
	again, err := w.st.PreviewBulkCases(data, w.actor)
	if err != nil || again.HasErrors() {
		t.Fatalf("re-upload preview %v %+v", err, again)
	}
	for _, r := range again.Rows {
		if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "既に1件") {
			t.Errorf("re-upload warnings %+v", r.Warnings)
		}
	}
}

func TestBulkCasesValidationAndNoPartialSuccess(t *testing.T) {
	w := newBulkWorld(t)
	if _, err := w.st.CreateOrganizationFull(model.Organization{
		Name: "廃止課", Code: "i", Kind: model.OrgKindInternal, Active: false}); err != nil {
		t.Fatal(err)
	}
	viewer, _ := w.st.CreateUser(w.org["a"], "閲覧", "v@x.jp", model.RoleViewer, "x", false)
	disabled, _ := w.st.CreateUser(w.org["a"], "退職", "gone@x.jp", model.RoleStaff, "x", false)
	_ = w.st.SetUserDisabled(disabled, true)

	mutate := func(f func([]string)) []string { r := bulkCaseRow(); f(r); return r }
	cases := map[string][]string{
		"incoming":        mutate(func(r []string) { r[0] = "external_incoming" }),
		"form":            mutate(func(r []string) { r[0] = "form" }),
		"unknown kind":    mutate(func(r []string) { r[0] = "memo" }),
		"empty title":     mutate(func(r []string) { r[1] = "" }),
		"bad date":        mutate(func(r []string) { r[2] = "2026-02-30" }),
		"time only":       mutate(func(r []string) { r[2], r[3] = "", "15:00" }),
		"bad time":        mutate(func(r []string) { r[3] = "25:00" }),
		"bad handoff":     mutate(func(r []string) { r[4] = "mail" }),
		"no recipients":   mutate(func(r []string) { r[5] = "" }),
		"unknown code":    mutate(func(r []string) { r[5] = "b;zz" }),
		"inactive":        mutate(func(r []string) { r[5] = "i" }),
		"external inside": mutate(func(r []string) { r[5] = "x" }),
		"own unit":        mutate(func(r []string) { r[5] = "a" }),
		"duplicate code":  mutate(func(r []string) { r[5] = "b;b" }),
		"empty code":      mutate(func(r []string) { r[5] = "b;" }),
		"internal outside": mutate(func(r []string) {
			r[0], r[5] = "external_outgoing", "b"
		}),
		"owner elsewhere": mutate(func(r []string) { r[6] = "b@x.jp" }),
		"owner viewer":    mutate(func(r []string) { r[6] = "v@x.jp" }),
		"owner disabled":  mutate(func(r []string) { r[6] = "gone@x.jp" }),
		"owner unknown":   mutate(func(r []string) { r[6] = "nobody@x.jp" }),
	}
	for name, row := range cases {
		// One clean row beside the bad one: the whole table stops.
		data := bulkCaseTable(t, ',', bulkCaseRow(), row)
		plan, err := w.st.PreviewBulkCases(data, w.actor)
		if err != nil || !plan.HasErrors() || len(plan.Rows[1].Errors) == 0 {
			t.Errorf("%s: preview %v %+v", name, err, plan.Rows)
			continue
		}
		if _, err := w.st.ApplyBulkCases(data, w.actor, plan.Fingerprint()); !errors.Is(err, ErrImportInvalid) {
			t.Errorf("%s: apply err %v", name, err)
		}
		if n := countRows(t, w.st, `SELECT COUNT(*) FROM cases`); n != 0 {
			t.Fatalf("%s: partial success, %d cases", name, n)
		}
	}
	// The incoming refusal explains itself.
	plan, _ := w.st.PreviewBulkCases(bulkCaseTable(t, ',', cases["incoming"]), w.actor)
	if !strings.Contains(strings.Join(plan.Rows[0].Errors, " "), "下書きはなく") {
		t.Errorf("incoming error %+v", plan.Rows[0].Errors)
	}
	// A viewer cannot use the table at all, in the store as well as
	// the handler.
	v, _ := w.st.GetUser(viewer)
	plan, _ = w.st.PreviewBulkCases(bulkCaseTable(t, ',', bulkCaseRow()), v)
	if len(plan.FileErrors) == 0 {
		t.Error("viewer planned a table")
	}
	// Exact header: an extra column is refused, not ignored.
	data := []byte(strings.Join(append(append([]string(nil), bulkCaseColumns...), "cadence"), ",") +
		"\ninternal,件名,,,,b,,,,,annual\n")
	if plan, _ := w.st.PreviewBulkCases(data, w.actor); len(plan.FileErrors) == 0 {
		t.Error("extra column accepted")
	}
}

func TestBulkCasesEncodingsDuplicatesAndStale(t *testing.T) {
	w := newBulkWorld(t)
	row := bulkCaseRow()
	tsv := bulkCaseTable(t, '\t', row, row)
	plan, err := w.st.PreviewBulkCases(tsv, w.actor)
	if err != nil || plan.HasErrors() || plan.Delimiter != "TSV" {
		t.Fatalf("tsv %v %+v", err, plan)
	}
	if len(plan.Rows[1].Warnings) != 1 || !strings.Contains(plan.Rows[1].Warnings[0], "まったく同じ行") {
		t.Errorf("duplicate row warning %+v", plan.Rows[1].Warnings)
	}
	// The same title to other recipients is not a duplicate.
	other := bulkCaseRow()
	other[5] = "d"
	plan, _ = w.st.PreviewBulkCases(bulkCaseTable(t, ',', row, other), w.actor)
	if plan.HasErrors() || len(plan.Rows[1].Warnings) != 0 {
		t.Errorf("same title elsewhere %+v", plan.Rows[1])
	}

	csvData := bulkCaseTable(t, ',', row)
	bom := append([]byte{0xEF, 0xBB, 0xBF}, csvData...)
	if plan, _ := w.st.PreviewBulkCases(bom, w.actor); plan.HasErrors() ||
		!strings.Contains(plan.Encoding, "BOM") || plan.Rows[0].Title != row[1] {
		t.Errorf("bom %+v", plan)
	}
	sjis, _, err := transform.Bytes(japanese.ShiftJIS.NewEncoder(), csvData)
	if err != nil {
		t.Fatal(err)
	}
	if plan, _ := w.st.PreviewBulkCases(sjis, w.actor); plan.HasErrors() ||
		plan.Encoding != "Shift_JIS" || plan.Rows[0].Title != row[1] {
		t.Errorf("shift_jis %+v", plan)
	}

	// The database moves after the preview: a new preview, no write.
	plan, _ = w.st.PreviewBulkCases(csvData, w.actor)
	w.caseTo(t, row[1], "b")
	// caseTo has no deadline; give the warning something exact.
	if _, err := w.st.db.Exec(`UPDATE cases SET deadline='2026-12-20'`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.ApplyBulkCases(csvData, w.actor, plan.Fingerprint()); !errors.Is(err, ErrImportStale) {
		t.Fatalf("stale apply %v", err)
	}
	if n := countRows(t, w.st, `SELECT COUNT(*) FROM cases`); n != 1 {
		t.Errorf("stale apply wrote: %d cases", n)
	}
}
