package store

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"shokai/internal/model"
)

// Search and lists at five-year scale: keyword AND and its fields,
// filename privacy, UID, the list conditions, counted pages, the
// periodic table, migration 0021 and a scale sanity run.

type searchWorld struct {
	st   *Store
	org  map[string]int64
	user map[string]int64
}

func newSearchWorld(t *testing.T) *searchWorld {
	t.Helper()
	return newSearchWorldOn(t, newTestStore(t))
}

// newSearchWorldOn lets the check/backup test build the same world
// on a production-settings store (testdb_test.go).
func newSearchWorldOn(t *testing.T, st *Store) *searchWorld {
	t.Helper()
	w := &searchWorld{st: st, org: map[string]int64{}, user: map[string]int64{}}
	w.org["parent"] = mkOrg(t, w.st, "親部パイ", "parent", "internal", 0)
	w.org["a"] = mkOrg(t, w.st, "取りまとめ課", "a", "internal", 0)
	w.org["b"] = mkOrg(t, w.st, "旧係アルファ", "b", "internal", w.org["parent"])
	w.org["c"] = mkOrg(t, w.st, "他担当課", "c", "internal", 0)
	w.org["w"] = mkOrg(t, w.st, "関係者課", "w", "internal", 0)
	w.org["x"] = mkOrg(t, w.st, "無関係課", "x", "internal", 0)
	w.org["e"] = mkOrg(t, w.st, "外部省ガンマ", "e", "external", 0)
	for _, k := range []string{"a", "b", "c", "w", "x"} {
		w.user[k] = mkUser(t, w.st, w.org[k], k+"担当", k+"@x", "staff")
	}
	// b was renamed: the former name and former path are history rows.
	o, _ := w.st.GetOrganization(w.org["b"])
	o.Name = "提出課ベータ"
	if err := w.st.UpdateOrganizationFullBy(w.user["a"], o); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *searchWorld) mk(t *testing.T, nc NewCase) int64 {
	t.Helper()
	id, err := w.st.CreateCase(nc)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (w *searchWorld) ids(t *testing.T, who string, f CaseFilter) []int64 {
	t.Helper()
	cases, err := w.st.SearchCases(f, w.org[who], w.user[who])
	if err != nil {
		t.Fatal(err)
	}
	out := []int64{}
	for _, c := range cases {
		out = append(out, c.ID)
	}
	return out
}

func (w *searchWorld) want(t *testing.T, who, query string, want ...int64) {
	t.Helper()
	got := w.ids(t, who, CaseFilter{Query: query})
	if fmt.Sprint(got) != fmt.Sprint(want) && !(len(got) == 0 && len(want) == 0) {
		t.Errorf("search as %s %q = %v, want %v", who, query, got, want)
	}
}

func TestSearchKeywordFieldsAndPrivacy(t *testing.T) {
	w := newSearchWorld(t)
	id := w.mk(t, NewCase{Kind: "internal", Title: "環境調査タイトル",
		Description: "説明デルタの本文", Basis: "根拠イプシロン", DocNumber: "環政第123号",
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], OwnerUserID: w.user["a"],
		Deadline: "2026-06-15", Status: "sent", FileHandoff: model.FileHandoffUpload, RecipientOrg: []int64{w.org["b"], w.org["c"]}})
	other := w.mk(t, NewCase{Kind: "internal", Title: "環境の別案件",
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], Status: "sent",
		RecipientOrg: []int64{w.org["c"]}})
	incoming := w.mk(t, NewCase{Kind: "external_incoming", Title: "受照会案件",
		SenderOrgID: w.org["e"], OwnerOrgID: w.org["a"], Status: "in_progress",
		Deadline: "2026-07-01", InternalDeadline: "2026-06-20",
		RecipientOrg: []int64{w.org["b"]}})
	literal := w.mk(t, NewCase{Kind: "internal", Title: "記号案件", DocNumber: `100%_x\y`,
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], Status: "sent",
		RecipientOrg: []int64{w.org["b"]}})
	if _, err := w.st.AddWatcher(id, w.user["w"], w.user["a"]); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.CreateAttachment(model.Attachment{CaseID: id,
		FileName: "様式ゼータ.xlsx", StorageName: "s1", Kind: model.AttachmentTemplate}); err != nil {
		t.Fatal(err)
	}
	deleted, err := w.st.CreateAttachment(model.Attachment{CaseID: id,
		FileName: "削除イータ.xlsx", StorageName: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.st.DeleteAttachment(deleted); err != nil {
		t.Fatal(err)
	}
	recs, _ := w.st.ListRecipients(id)
	var bRow int64
	for _, r := range recs {
		if r.OrgID == w.org["b"] {
			bRow = r.ID
		}
	}
	sub, err := w.st.CreateSubmission(bRow, w.user["b"], "メモラムダ", false,
		[]model.SubmissionFile{
			{FileName: "提出シータ.xlsx", StorageName: "s3", SHA256: "hashsigma123"},
			{FileName: "非表示イオタ.xlsx", StorageName: "s4", SHA256: "h2"},
		},
		[]model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{Location: "https://example.jp/kappa", Label: "リンクカッパ"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.HideAccidentItem(w.user["a"], AccidentSubmissionFile,
		sub.Files[1].ID, id, model.HidePersonalData); err != nil {
		t.Fatal(err)
	}
	comment, _ := w.st.AddComment(id, w.user["a"], "コメントミュー")
	if _, err := w.st.HideAccidentItem(w.user["a"], AccidentComment, comment, id,
		model.HideConfidential); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.AddAssignmentComment(id, bRow, w.user["b"], "質疑ニュー"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.AddNotice(id, w.user["a"], "連絡クサイ"); err != nil {
		t.Fatal(err)
	}

	// Every field, for the consolidating unit.
	for _, q := range []string{
		"環境調査", "環政第123", "イプシロン", "デルタ", // title, number, basis, description
		"取りまとめ課",               // sender / consolidating unit (also on the others, below)
		"ベータ", "アルファ", "パイ／旧係", // recipient current, former, former path
		"様式ゼータ", "提出シータ",
	} {
		got := w.ids(t, "a", CaseFilter{Query: q})
		found := false
		for _, g := range got {
			found = found || g == id
		}
		if !found {
			t.Errorf("field %q did not find case %d: %v", q, id, got)
		}
	}
	w.want(t, "a", "ガンマ", incoming) // external sender name
	w.want(t, "a", "イプシロン", id)

	// AND, across fields, half- and full-width spaces. One keyword
	// alone finds both 環境 cases; the second narrows, and a keyword
	// nothing carries empties the set rather than being ignored.
	w.want(t, "a", "環境", other, id)
	w.want(t, "a", "環境 デルタ", id)
	w.want(t, "a", "環境　提出シータ", id)
	w.want(t, "a", "環境 存在しない語")
	w.want(t, "a", "デルタ 環政第123 アルファ 様式ゼータ", id)

	// % _ and \ are characters, not wildcards.
	w.want(t, "a", "%", literal)
	w.want(t, "a", `100%_x\y`, literal)
	w.want(t, "a", "100axay")

	// Filename privacy. The submitted name belongs to the
	// consolidating and submitting units only; the case attachment
	// to every case viewer, watcher included; deleted and hidden
	// names to nobody.
	w.want(t, "b", "提出シータ", id)
	w.want(t, "c", "提出シータ") // another recipient
	w.want(t, "w", "提出シータ") // watcher
	w.want(t, "x", "提出シータ")
	w.want(t, "w", "様式ゼータ", id)
	w.want(t, "c", "様式ゼータ", id)
	w.want(t, "x", "様式ゼータ")
	for _, who := range []string{"a", "b", "c", "w", "x"} {
		w.want(t, who, "削除イータ")
		w.want(t, who, "非表示イオタ")
	}
	// Bodies, notes, links and hashes are not searched at all, so a
	// hidden comment and a private thread have nothing to leak.
	for _, q := range []string{"コメントミュー", "質疑ニュー", "連絡クサイ",
		"メモラムダ", "リンクカッパ", "kappa", "hashsigma123"} {
		w.want(t, "a", q)
		w.want(t, "b", q)
	}
	// A proxy-registered submission on a legacy external-outgoing
	// record is the consolidating unit's file: a watcher of the
	// record does not find its name. The record itself predates the
	// correction, so the fixture inserts it directly.
	proxy := insertLegacyExternalOutgoing(t, w.st, NewCase{Title: "外部記録",
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], Status: "sent", FileHandoff: model.FileHandoffUpload,
		RecipientOrg: []int64{w.org["e"]}})
	if _, err := w.st.AddWatcher(proxy, w.user["w"], w.user["a"]); err != nil {
		t.Fatal(err)
	}
	prows, _ := w.st.ListRecipients(proxy)
	if _, err := w.st.CreateSubmission(prows[0].ID, w.user["a"], "", true,
		[]model.SubmissionFile{{FileName: "代理ロー.xlsx", StorageName: "s5", SHA256: "h3"}},
		nil); err != nil {
		t.Fatal(err)
	}
	w.want(t, "a", "代理ロー", proxy)
	w.want(t, "w", "代理ロー")

	// Visibility first, in the count as well as the rows: an
	// invisible case cannot be probed by title, unit or filename.
	w.want(t, "x", "環境調査")
	page, err := w.st.SearchCasesPage(CaseFilter{Query: "環境調査"}, w.org["x"], w.user["x"], 1, 50)
	if err != nil || page.Total != 0 || len(page.Cases) != 0 {
		t.Fatalf("invisible count %+v %v", page, err)
	}
}

func TestSearchUIDPartialSeriesAndMasked(t *testing.T) {
	w := newSearchWorld(t)
	one := w.mk(t, NewCase{Kind: "internal", Title: "単発", SenderOrgID: w.org["a"],
		OwnerOrgID: w.org["a"], Status: "sent", RecipientOrg: []int64{w.org["b"]}})
	// The series root is not visible to b; the later edition is.
	root := w.mk(t, NewCase{Kind: "internal", Title: "月次 初回", SenderOrgID: w.org["a"],
		OwnerOrgID: w.org["a"], Status: "closed", Cadence: model.CadenceMonthly,
		Deadline: "2026-01-15", RecipientOrg: []int64{w.org["c"]}})
	if _, err := w.st.db.Exec(`UPDATE cases SET series_id=? WHERE id=?`, root, root); err != nil {
		t.Fatal(err)
	}
	edition := w.mk(t, NewCase{Kind: "internal", Title: "月次 次回", SenderOrgID: w.org["a"],
		OwnerOrgID: w.org["a"], Status: "sent", Cadence: model.CadenceMonthly,
		Deadline: "2026-02-15", PreviousCaseID: root, SeriesID: root,
		RecipientOrg: []int64{w.org["b"]}})
	c, _ := w.st.GetCase(edition)
	if c.UID() != fmt.Sprintf("SHK-P%d-%06d", root, edition) {
		t.Fatalf("UID %s", c.UID())
	}
	// The SQL UID is model.Case.UID: full, partial, lower case, the
	// P series and the padded number all behave as before.
	w.want(t, "a", strings.ToLower(c.UID()), edition)
	w.want(t, "a", fmt.Sprintf("p%d", root), edition, root)
	w.want(t, "a", fmt.Sprintf("SHK-P%d", root), edition, root)
	w.want(t, "a", fmt.Sprintf("%06d", edition), edition)
	oneCase, _ := w.st.GetCase(one)
	w.want(t, "a", strings.ToLower(oneCase.UID()), one)
	// A keyword ANDs with the rest of the fields.
	w.want(t, "a", fmt.Sprintf("p%d 次回", root), edition)

	// b reads the edition, not the root. The in-app UID it is shown
	// works, and so does the masked UID an export prints for it
	// (the P part falls back to its own ID); the root itself stays
	// unfindable.
	masked := fmt.Sprintf("SHK-P%d-%06d", edition, edition)
	w.want(t, "b", c.UID(), edition)
	w.want(t, "b", masked, edition)
	w.want(t, "b", fmt.Sprintf("p%d", root), edition)
	// While the root is visible there is one UID: the masked form
	// must not quietly match a case of another series.
	w.want(t, "a", masked)
	w.want(t, "x", c.UID())
}

func TestSearchListConditions(t *testing.T) {
	w := newSearchWorld(t)
	mk := func(title, status, deadline string, recs ...int64) int64 {
		return w.mk(t, NewCase{Kind: "internal", Title: title, SenderOrgID: w.org["a"],
			OwnerOrgID: w.org["a"], OwnerUserID: w.user["a"], Status: status,
			Deadline: deadline, RecipientOrg: recs})
	}
	draft := mk("下書き", "draft", "", w.org["b"])
	jan := mk("一月", "sent", "2026-01-10", w.org["b"])
	feb := mk("二月", "sent", "2026-02-10", w.org["c"])
	closed := mk("二月締切", "closed", "2026-02-20", w.org["b"])
	cancelled := mk("三月中止", "cancelled", "2026-03-01", w.org["b"])
	// Effective deadline: the internal one, inside February, while
	// the external deadline is in May.
	incoming := w.mk(t, NewCase{Kind: "external_incoming", Title: "受照会",
		SenderOrgID: w.org["e"], OwnerOrgID: w.org["a"], Status: "in_progress",
		Deadline: "2026-05-01", InternalDeadline: "2026-02-15",
		RecipientOrg: []int64{w.org["b"]}})
	answered := w.mk(t, NewCase{Kind: "external_incoming", Title: "提出済受照会",
		SenderOrgID: w.org["e"], OwnerOrgID: w.org["a"], Status: "answered",
		Deadline: "2026-02-18", RecipientOrg: []int64{w.org["b"]}})
	byB := w.mk(t, NewCase{Kind: "internal", Title: "他部署取りまとめ",
		SenderOrgID: w.org["b"], OwnerOrgID: w.org["b"], Status: "sent",
		Deadline: "2026-02-12", RecipientOrg: []int64{w.org["a"]}})
	// Invisible to a, however the unit conditions are set.
	w.mk(t, NewCase{Kind: "internal", Title: "見えない", SenderOrgID: w.org["x"],
		OwnerOrgID: w.org["x"], Status: "sent", Deadline: "2026-02-12",
		RecipientOrg: []int64{w.org["c"]}})

	check := func(name string, f CaseFilter, want ...int64) {
		t.Helper()
		if got := w.ids(t, "a", f); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	// Open only: drafts in, every terminal status out.
	check("open", CaseFilter{OpenOnly: true}, byB, incoming, feb, jan, draft)
	// The deadline period, inclusive, on the effective deadline;
	// undated cases are outside it unless asked for.
	check("february", CaseFilter{DeadlineFrom: "2026-02-01", DeadlineTo: "2026-02-28"},
		byB, answered, incoming, closed, feb)
	check("february+undated", CaseFilter{DeadlineFrom: "2026-02-01",
		DeadlineTo: "2026-02-28", IncludeUndated: true},
		byB, answered, incoming, closed, feb, draft)
	check("from only", CaseFilter{DeadlineFrom: "2026-02-20"}, cancelled, closed)
	check("to only", CaseFilter{DeadlineTo: "2026-01-31"}, jan)
	check("undated alone", CaseFilter{IncludeUndated: true, Status: "draft"}, draft)
	// Units, and the conditions together.
	check("owner org", CaseFilter{OwnerOrgID: w.org["b"]}, byB)
	check("recipient org", CaseFilter{RecipientOrgID: w.org["c"]}, feb)
	check("recipient a", CaseFilter{RecipientOrgID: w.org["a"]}, byB)
	check("invisible owner", CaseFilter{OwnerOrgID: w.org["x"]})
	check("combined", CaseFilter{OpenOnly: true, DeadlineFrom: "2026-02-01",
		DeadlineTo: "2026-02-28", RecipientOrgID: w.org["b"], Query: "受照会"}, incoming)
	_ = cancelled
}

func TestSearchCasesPageCountsAndBoundaries(t *testing.T) {
	w := newSearchWorld(t)
	var made []int64
	for i := 0; i < 125; i++ {
		made = append(made, w.mk(t, NewCase{Kind: "internal",
			Title: fmt.Sprintf("案件%03d", i), SenderOrgID: w.org["a"],
			OwnerOrgID: w.org["a"], Status: "sent", RecipientOrg: []int64{w.org["b"]}}))
	}
	page := func(f CaseFilter, n, per int) CasePage {
		t.Helper()
		p, err := w.st.SearchCasesPage(f, w.org["a"], w.user["a"], n, per)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p1 := page(CaseFilter{}, 1, 50)
	if p1.Total != 125 || p1.Pages != 3 || len(p1.Cases) != 50 ||
		p1.First() != 1 || p1.Last() != 50 || p1.Cases[0].ID != made[124] {
		t.Fatalf("page 1 %+v first %d", p1, p1.Cases[0].ID)
	}
	p3 := page(CaseFilter{}, 3, 50)
	if len(p3.Cases) != 25 || p3.First() != 101 || p3.Last() != 125 ||
		p3.Cases[len(p3.Cases)-1].ID != made[0] {
		t.Fatalf("page 3 %+v", p3)
	}
	// Past the end lands on the last page, before the start on the
	// first; an exact multiple has no empty last page.
	if p := page(CaseFilter{}, 99, 50); p.Page != 3 || len(p.Cases) != 25 {
		t.Fatalf("clamped high %+v", p)
	}
	for _, n := range []int{0, -4} {
		if p := page(CaseFilter{}, n, 50); p.Page != 1 {
			t.Fatalf("clamped low %d: %+v", n, p)
		}
	}
	if p := page(CaseFilter{}, 5, 25); p.Pages != 5 || len(p.Cases) != 25 || p.Last() != 125 {
		t.Fatalf("exact %+v", p)
	}
	if p := page(CaseFilter{}, 1, 0); p.PerPage != CaseListPerPage {
		t.Fatalf("default page size %+v", p)
	}
	if p := page(CaseFilter{Query: "存在しない語"}, 7, 50); p.Total != 0 ||
		p.Page != 1 || p.Pages != 1 || p.First() != 0 || p.Last() != 0 || len(p.Cases) != 0 {
		t.Fatalf("empty %+v", p)
	}
	// The pages are the unpaged set, in order, with nothing twice,
	// and the count is the filtered count.
	all := w.ids(t, "a", CaseFilter{})
	var walked []int64
	for n := 1; n <= 3; n++ {
		for _, c := range page(CaseFilter{}, n, 50).Cases {
			walked = append(walked, c.ID)
		}
	}
	if fmt.Sprint(walked) != fmt.Sprint(all) {
		t.Fatal("pages do not add up to the set")
	}
	if p := page(CaseFilter{Query: "案件01"}, 1, 50); p.Total != 10 {
		t.Fatalf("filtered total %+v", p)
	}
}

func TestLatestVisibleEditions(t *testing.T) {
	w := newSearchWorld(t)
	var root int64
	var visible []int64
	for i := 0; i < 16; i++ {
		rec := w.org["b"]
		if i == 1 || i == 5 || i == 9 {
			rec = w.org["c"] // not visible to b
		}
		nc := NewCase{Kind: "internal", Title: fmt.Sprintf("月次%02d", i),
			SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], Status: "closed",
			Cadence: model.CadenceMonthly, RecipientOrg: []int64{rec},
			Deadline: time.Date(2025, 1, 15, 0, 0, 0, 0, time.UTC).
				AddDate(0, i, 0).Format("2006-01-02")}
		if root != 0 {
			nc.SeriesID = root
		}
		id := w.mk(t, nc)
		if root == 0 {
			root = id
			if _, err := w.st.db.Exec(`UPDATE cases SET series_id=? WHERE id=?`, root, root); err != nil {
				t.Fatal(err)
			}
		}
		if rec == w.org["b"] {
			visible = append(visible, id)
		}
	}
	latest, _ := w.st.GetCase(visible[len(visible)-1])
	got, total, err := w.st.LatestVisibleEditions(latest, w.org["b"], w.user["b"], EditionHistoryDefault)
	if err != nil {
		t.Fatal(err)
	}
	// Thirteen visible of sixteen: the table is the newest twelve
	// of those, in edition order, and the count never names the
	// three b cannot read.
	if total != 13 || len(got) != 12 || got[0].ID != visible[1] ||
		got[len(got)-1].ID != visible[len(visible)-1] {
		t.Fatalf("latest %d of %d, first %v", len(got), total, got)
	}
	all, total, err := w.st.LatestVisibleEditions(latest, w.org["b"], w.user["b"], 0)
	if err != nil || total != 13 || len(all) != 13 || all[0].ID != visible[0] {
		t.Fatalf("all %d of %d %v", len(all), total, err)
	}
	if _, total, _ := w.st.LatestVisibleEditions(latest, w.org["a"], w.user["a"], 12); total != 16 {
		t.Fatalf("owner total %d", total)
	}
	// A short series and a one-off case are unchanged.
	if got, total, _ := w.st.LatestVisibleEditions(latest, w.org["b"], w.user["b"], 99); total != 13 || len(got) != 13 {
		t.Fatalf("over-large limit %d of %d", len(got), total)
	}
	one := w.mk(t, NewCase{Kind: "internal", Title: "単発", SenderOrgID: w.org["a"],
		OwnerOrgID: w.org["a"], Status: "sent", RecipientOrg: []int64{w.org["b"]}})
	c, _ := w.st.GetCase(one)
	if got, total, _ := w.st.LatestVisibleEditions(c, w.org["a"], w.user["a"], 12); total != 1 || len(got) != 1 {
		t.Fatalf("one-off %d of %d", len(got), total)
	}
}

func TestSearchMigration0021(t *testing.T) {
	for _, through := range []string{"0011_question_types.sql", "0020_restructuring.sql"} {
		st, err := Open(legacyDB(t, through))
		if err != nil {
			t.Fatalf("%s: %v", through, err)
		}
		for _, index := range []string{"idx_recipients_org_case", "idx_recipients_case_status",
			"idx_recipients_assignee", "idx_cases_sender_org", "idx_cases_owner_user",
			"idx_cases_status_deadline", "idx_attachments_case_live", "idx_submission_files_live"} {
			var n int
			if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master
				WHERE type='index' AND name=?`, index).Scan(&n); err != nil || n != 1 {
				t.Errorf("%s: index %s = %d (%v)", through, index, n, err)
			}
		}
		var n int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations
			WHERE version='0021_search_and_lists.sql'`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s: migration recorded %d (%v)", through, n, err)
		}
		// The migrated ledger searches and pages as it stands.
		p, err := st.SearchCasesPage(CaseFilter{Query: "internal"}, 1, 1, 1, 50)
		if err != nil || p.Total != 1 || p.Cases[0].ID != 1 {
			t.Fatalf("%s: search after migration %+v %v", through, p, err)
		}
		if p, err := st.SearchCasesPage(CaseFilter{OpenOnly: true}, 1, 1, 1, 50); err != nil || p.Total == 0 {
			t.Fatalf("%s: open after migration %+v %v", through, p, err)
		}
		path := st.DBPath()
		st.Close()
		st2, err := Open(path) // idempotent reopen
		if err != nil {
			t.Fatal(err)
		}
		st2.Close()
	}
}

// Real ledger scale: 20,000 cases, 400,000 recipient rows, an
// external template each and an external submission reference on
// every recipient row. Not a benchmark — the assertions are the right
// sets and indexed plans, with a bound loose enough for a slow
// machine and tight enough to catch a per-case scan coming back.
// The direct-SQL setup goes through 0025's triggers, so the index
// it searches is the one ordinary writes maintain, and the setup
// time and file size are logged with the searches: the index is
// paid for at write time and on disk, and that price belongs in the
// same output as the speed. A common keyword is here on purpose
// too — one that matches every reference has 400,000 candidates to
// re-check however it is found, so it is the honest worst case, not
// the rare keyword the index was built for.
func TestSearchScaleSanity(t *testing.T) {
	// The one test whose cost is the data, not the setup: it builds
	// a database of some two hundred megabytes through the index
	// triggers and takes tens of seconds doing it. It
	// runs by default — the scale assertions are coverage, not a
	// benchmark — and is the only store test -short leaves out, for
	// a quick edit-compile-test loop or a temporary directory too
	// small for the database. Its store is newTestStore, so the
	// single setup transaction is not fsynced; the searches and
	// their time bounds read the same WAL either way.
	if testing.Short() {
		t.Skip("scale test: run without -short")
	}
	st := newTestStore(t)
	stmts := []string{
		`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 22)
		 INSERT INTO organizations (id, name, code, kind, path)
		 SELECT x, '部署' || x, 'o' || x, 'internal', '部署' || x FROM n`,
		`INSERT INTO users (id, org_id, name, email, role, password_hash)
		 VALUES (1, 1, '担当', 'a@x', 'staff', 'x')`,
		`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 20000)
		 INSERT INTO cases (id, direction, kind, owner_org_id, title, description,
			sender_org_id, owner_user_id, deadline, status)
		 SELECT x, 'outgoing', 'internal', 1, '案件' || x,
			CASE WHEN x = 4321 THEN '目印オメガ' ELSE '通常の説明' END,
			1, 1, '2026-06-15', CASE WHEN x % 5 = 0 THEN 'closed' ELSE 'sent' END FROM n`,
		`INSERT INTO case_recipients (case_id, org_id, status)
		 SELECT c.id, o.id, 'sent' FROM cases c
		 JOIN organizations o ON o.id BETWEEN 2 AND 21`,
		`INSERT INTO attachments (case_id, file_name, storage_name, route, location)
		 SELECT id, '様式' || id || '.xlsx', '', 'shared_folder', 'https://example.jp/' || id FROM cases`,
		`INSERT INTO submissions (case_recipient_id, version)
		 SELECT id, 1 FROM case_recipients`,
		`INSERT INTO submission_links (submission_id, location, route, document_number, file_name, size, sha256)
		 SELECT s.id, '', 'approval_system', 'D' || s.id,
		 printf('提出参照%05d-%02d.xlsx', r.case_id, r.org_id), 10, printf('%064d', s.id)
		 FROM submissions s JOIN case_recipients r ON r.id=s.case_recipient_id`,
	}
	setupStart := time.Now()
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range stmts {
		if _, err := tx.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	t.Logf("setup (direct SQL through the index triggers): %s", time.Since(setupStart))
	var pages, pageSize int
	if err := st.db.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		t.Fatal(err)
	}
	t.Logf("database size: %d bytes", pages*pageSize)
	var recipients int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM case_recipients`).Scan(&recipients); err != nil || recipients != 400000 {
		t.Fatalf("recipients %d %v", recipients, err)
	}
	for _, tc := range []struct {
		name  string
		f     CaseFilter
		total int
	}{
		{"rare keyword", CaseFilter{Query: "オメガ"}, 1},
		{"unit name", CaseFilter{Query: "部署21"}, 20000},
		{"filename", CaseFilter{Query: "様式4321"}, 1},
		{"reference filename", CaseFilter{Query: "提出参照04321-02"}, 1},
		{"two keywords", CaseFilter{Query: "オメガ 部署21"}, 1},
		// Two characters cannot use the trigram index: the same
		// legs scan each source table once.
		{"short keyword", CaseFilter{Query: "オメ"}, 1},
		{"common keyword", CaseFilter{Query: "通常の説明"}, 19999},
		{"common reference filename", CaseFilter{Query: "提出参照"}, 20000},
		{"open and period", CaseFilter{OpenOnly: true,
			DeadlineFrom: "2026-06-01", DeadlineTo: "2026-06-30"}, 16000},
		{"recipient unit", CaseFilter{RecipientOrgID: 21}, 20000},
		{"no such recipient", CaseFilter{RecipientOrgID: 22}, 0},
		{"plain list", CaseFilter{}, 20000},
	} {
		start := time.Now()
		p, err := st.SearchCasesPage(tc.f, 1, 1, 1, CaseListPerPage)
		elapsed := time.Since(start)
		if err != nil || p.Total != tc.total {
			t.Errorf("%s: total %d, want %d (%v)", tc.name, p.Total, tc.total, err)
		}
		if len(p.Cases) > CaseListPerPage {
			t.Errorf("%s: %d rows on a page", tc.name, len(p.Cases))
		}
		t.Logf("%s: %s", tc.name, elapsed)
		if elapsed > 10*time.Second {
			t.Errorf("%s took %s at 20,000 cases / 400,000 recipients", tc.name, elapsed)
		}
	}
	// A page carries its progress counts without a query per row.
	p, err := st.SearchCasesPage(CaseFilter{Query: "オメガ"}, 1, 1, 1, 50)
	if err != nil || len(p.Cases) != 1 || p.Cases[0].RecipientTotal != 20 ||
		p.Cases[0].ProgressUnsubmitted != 20 {
		t.Fatalf("progress on the page %+v %v", p.Cases, err)
	}
	timed := func(name string, fn func() error) {
		t.Helper()
		start := time.Now()
		if err := fn(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		elapsed := time.Since(start)
		t.Logf("%s: %s", name, elapsed)
		if elapsed > 10*time.Second {
			t.Errorf("%s took %s at 20,000 cases / 400,000 recipients", name, elapsed)
		}
	}
	timed("dashboard sections", func() error {
		if rows, total, err := st.ListActionWaiting(2); err != nil || total != 16000 || len(rows) != DashboardSectionLimit {
			return err
		}
		for _, fn := range []func() ([]model.Case, int, error){
			func() ([]model.Case, int, error) { return st.ListMyCases(1, 1) },
			func() ([]model.Case, int, error) { return st.ListOverdueCases(1, 1, "2026-06-16") },
			func() ([]model.Case, int, error) { return st.ListUpcomingCases(1, 1, "2026-06-01", "2026-06-15") },
			func() ([]model.Case, int, error) { return st.ListSentProgress(1) },
		} {
			rows, total, err := fn()
			if err != nil || total != 16000 || len(rows) != DashboardSectionLimit {
				t.Errorf("dashboard rows=%d total=%d err=%v", len(rows), total, err)
			}
		}
		_, _, err := st.ListPendingApprovals(1, 1)
		return err
	})
	timed("board columns", func() error {
		for _, status := range []string{model.CaseDraft, model.CaseSent, model.CaseClosed, model.CaseCancelled} {
			p, err := st.SearchCasesPage(CaseFilter{Kind: model.CaseKindInternal, Status: status}, 1, 1, 1, BoardPerColumn)
			if err != nil || len(p.Cases) > BoardPerColumn {
				return err
			}
		}
		return nil
	})
	timed("one case references", func() error {
		subs, err := st.ListSubmissionsForCase(4321)
		if err == nil && (len(subs) != 20 || len(subs[0].Links) != 1) {
			t.Errorf("one case submissions %d", len(subs))
		}
		return err
	})
	// The directions 0021/0024 added are the ones the plans take,
	// and a keyword long enough for the trigram index starts from
	// it, never from a scan of the rows it indexes.
	plan := func(q string, args ...any) string {
		rows, err := st.db.Query("EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, detail)
		}
		return strings.Join(lines, "\n")
	}
	if got := plan(`SELECT case_id FROM case_recipients WHERE org_id = ?`, 21); !strings.Contains(got, "idx_recipients_org_case") {
		t.Errorf("recipient-unit plan:\n%s", got)
	}
	where, args := caseFilterWhere(CaseFilter{Query: "オメガ", RecipientOrgID: 21}, 1, 1)
	got := plan(`SELECT COUNT(*) FROM cases c WHERE `+where, args...)
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "SCAN case_recipients") ||
			strings.HasPrefix(line, "SCAN attachments") ||
			strings.HasPrefix(line, "SCAN submission_files") ||
			strings.HasPrefix(line, "SCAN submission_links") || strings.HasPrefix(line, "SCAN final_submission_links") {
			t.Errorf("unindexed leg %q in plan:\n%s", line, got)
		}
	}
	for _, fts := range []string{"search_case_fts", "search_organization_fts",
		"search_attachment_fts", "search_submission_link_fts", "search_final_link_fts"} {
		if !strings.Contains(got, fts+" VIRTUAL TABLE") {
			t.Errorf("keyword plan does not use %s:\n%s", fts, got)
		}
	}
	t.Logf("keyword count plan:\n%s", got)
}
