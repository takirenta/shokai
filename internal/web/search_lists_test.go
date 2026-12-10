package web

import (
	"fmt"
	"html"
	"net/url"
	"strings"
	"testing"
	"time"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Search and lists end to end: the counted, paged case list, the
// conditions a saved filter carries, the dashboard's link-only
// conditions walking through the pages, keyboard markers, and the
// periodic table's latest twelve.

func TestCaseFilterParametersRoundTrip(t *testing.T) {
	f := caseFilterFromValues(url.Values{
		"direction": {"outgoing"}, "kind": {"internal"}, "q": {"環境 様式"},
		"status": {"sent"}, "owner": {"7"}, "deadline": {"soon"}, "days": {"14"},
		"review": {"1"}, "open": {"1"}, "from": {"2026-02-01"}, "to": {"2026-02-28"},
		"undated": {"1"}, "owner_org": {"3"}, "recipient_org": {"4"},
		"waiting": {"1"}, "mine": {"1"}, "consolidating": {"1"}, "page": {"9"},
	})
	v := caseFilterValues(f)
	for k, want := range map[string]string{
		"direction": "outgoing", "kind": "internal", "q": "環境 様式", "status": "sent",
		"owner": "7", "deadline": "soon", "days": "14", "review": "1", "open": "1",
		"from": "2026-02-01", "to": "2026-02-28", "undated": "1", "owner_org": "3",
		"recipient_org": "4", "waiting": "1", "mine": "1", "consolidating": "1",
	} {
		if v.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, v.Get(k), want)
		}
	}
	// The page is not a condition: a saved filter never stores one.
	if v.Get("page") != "" {
		t.Errorf("page stored in the filter: %v", v)
	}
	if got := caseListPageURL(f, 3); !strings.Contains(got, "page=3") ||
		!strings.Contains(got, "waiting=1") || !strings.Contains(got, "days=14") {
		t.Errorf("page URL dropped a condition: %s", got)
	}
	if got := caseListPageURL(f, 1); strings.Contains(got, "page=") {
		t.Errorf("first page named in the URL: %s", got)
	}
	// Malformed dates are dropped, a real period given backwards is
	// the period applied, and unit IDs must be positive numbers.
	bad := caseFilterFromValues(url.Values{"from": {"2026-13-40"}, "to": {"soon"},
		"owner_org": {"-1"}, "recipient_org": {"x"}})
	if bad.DeadlineFrom != "" || bad.DeadlineTo != "" || bad.OwnerOrgID != 0 || bad.RecipientOrgID != 0 {
		t.Fatalf("malformed parameters trusted: %+v", bad)
	}
	back := caseFilterFromValues(url.Values{"from": {"2026-02-28"}, "to": {"2026-02-01"}})
	if back.DeadlineFrom != "2026-02-01" || back.DeadlineTo != "2026-02-28" {
		t.Fatalf("backwards period %+v", back)
	}
	// Numbered links: the ends and the neighbourhood, with gaps.
	p := makeCaseListPaging(store.CaseFilter{}, store.CasePage{Total: 5000, Page: 50, PerPage: 50, Pages: 100})
	var numbers []int
	for _, l := range p.Links {
		numbers = append(numbers, l.Number)
	}
	if fmt.Sprint(numbers) != "[1 0 48 49 50 51 52 0 100]" {
		t.Fatalf("page links %v", numbers)
	}
}

func TestCaseListPagingSavedFilterAndDashboardLinks(t *testing.T) {
	f := newExcFixture(t)
	day := func(n int) string { return time.Now().AddDate(0, 0, n).Format("2006-01-02") }
	for i := 0; i < 60; i++ {
		if _, err := f.store.CreateCase(store.NewCase{Kind: "internal",
			Title: fmt.Sprintf("頁案件%02d", i), Description: "一覧の説明",
			SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"],
			Status: "sent", Deadline: day(10), RecipientOrg: []int64{f.org["b"]}}); err != nil {
			t.Fatal(err)
		}
	}
	_, body := get(t, f.cl["a"], f.base+"/cases?q="+url.QueryEscape("頁案件 一覧の説明"))
	for _, s := range []string{"全60件", "1〜50件目", "1ページ目（全2ページ、1ページ50件）",
		"頁案件59", "頁案件10", `data-case-search`, `data-kbd-item`,
		`data-shortcut="]"`, "次へ", "最後",
		"キーワード（空白区切りで、すべてに合う案件）", "旧名も含みます",
		"コメントや質疑の本文は探しません", "期限の期間（作成日ではありません",
		"期限のない案件も含む", "終了していない案件だけ（下書きを含み",
		"取りまとめ部署", "担当先", "廃止課（廃止）",
		`e.key==="j"`, `e.key==="k"`, "isComposing"} {
		if !strings.Contains(body, s) {
			t.Errorf("list missing %s", s)
		}
	}
	if strings.Contains(body, "頁案件09<") {
		t.Error("fifty-first case on the first page")
	}
	_, body = get(t, f.cl["a"], f.base+"/cases?q="+url.QueryEscape("頁案件")+"&page=2")
	for _, s := range []string{"全60件", "51〜60件目", "頁案件09", "頁案件00",
		`data-shortcut="["`, "最初", "前へ"} {
		if !strings.Contains(body, s) {
			t.Errorf("page 2 missing %s", s)
		}
	}
	// A stale page number is the last page, not an empty table.
	_, body = get(t, f.cl["a"], f.base+"/cases?q="+url.QueryEscape("頁案件")+"&page=99")
	if !strings.Contains(body, "51〜60件目") {
		t.Error("page past the end not clamped")
	}
	_, body = get(t, f.cl["a"], f.base+"/cases?q="+url.QueryEscape("存在しない語"))
	if !strings.Contains(body, "全0件") || !strings.Contains(body, "条件に合う案件はありません") {
		t.Error("empty list does not say so")
	}

	// The dashboard's link-only conditions still land on the same
	// sets, counted, and survive into the page links.
	_, dash := get(t, f.cl["a"], f.base+"/dashboard")
	_, dashB := get(t, f.cl["b"], f.base+"/dashboard")
	for _, tc := range []struct {
		body string
		link store.CaseFilter
	}{
		{dashB, store.CaseFilter{Waiting: true}},
		{dash, store.CaseFilter{Deadline: "soon", SoonDays: store.DashboardUpcomingDays}},
		{dash, store.CaseFilter{Mine: true}},
		{dash, store.CaseFilter{Consolidating: true}},
	} {
		if !strings.Contains(tc.body, `href="`+html.EscapeString(caseListURL(tc.link))+`"`) {
			t.Errorf("dashboard missing link %s", caseListURL(tc.link))
		}
	}
	// The empty sections' links are the same list conditions.
	for _, path := range []string{"/cases?deadline=overdue", "/cases?review=1"} {
		if _, body := get(t, f.cl["a"], f.base+path); !strings.Contains(body, "全0件") {
			t.Errorf("%s is not its empty set", path)
		}
	}
	for _, tc := range []struct{ who, path string }{
		{"b", "/cases?waiting=1"}, {"a", "/cases?mine=1"},
		{"a", "/cases?consolidating=1"}, {"a", "/cases?deadline=soon&days=14"},
	} {
		_, body := get(t, f.cl[tc.who], f.base+tc.path)
		if !strings.Contains(body, "全60件") {
			t.Errorf("%s as %s is not the dashboard set", tc.path, tc.who)
		}
		// The next page carries the condition, link-only or not.
		condition := strings.TrimPrefix(tc.path, "/cases?")
		for _, part := range strings.Split(condition, "&") {
			if !strings.Contains(body, part) {
				t.Errorf("%s: page links dropped %s", tc.path, part)
			}
		}
		if !strings.Contains(body, "page=2") {
			t.Errorf("%s: no second page", tc.path)
		}
	}
	_, body = get(t, f.cl["b"], f.base+"/cases?waiting=1&page=2")
	if !strings.Contains(body, "51〜60件目") || !strings.Contains(body, `name="waiting" value="1"`) {
		t.Error("waiting set lost on page 2")
	}

	// A saved filter carries the new conditions and applies them.
	f.post(t, "a", "/filters", url.Values{
		"name": {"今月の未終了"}, "q": {"頁案件"}, "open": {"1"},
		"from": {day(0)}, "to": {day(20)}, "undated": {"1"},
		"owner_org": {fmt.Sprint(f.org["a"])}, "recipient_org": {fmt.Sprint(f.org["b"])},
	})
	saved, err := f.store.ListSavedFilters(f.user["a"], f.org["a"])
	if err != nil || len(saved) != 1 {
		t.Fatalf("saved %v %v", saved, err)
	}
	for _, s := range []string{"open=1", "undated=1", "from=" + day(0), "to=" + day(20),
		"owner_org=" + fmt.Sprint(f.org["a"]), "recipient_org=" + fmt.Sprint(f.org["b"])} {
		if !strings.Contains(saved[0].Params, s) {
			t.Errorf("saved filter missing %s: %s", s, saved[0].Params)
		}
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/filters/%d/apply", f.base, saved[0].ID))
	if !strings.Contains(body, "全60件") || !strings.Contains(body, `name="open" value="1" checked`) ||
		!strings.Contains(body, `value="`+day(0)+`"`) {
		t.Error("applied saved filter is not the saved set")
	}
	// Narrowing by a unit with nothing in the scope is empty, and a
	// closed case leaves the open-only set but not the ledger.
	if _, err := f.store.CreateCase(store.NewCase{Kind: "internal", Title: "頁案件締切済み",
		SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], Status: "closed",
		Deadline: day(10), RecipientOrg: []int64{f.org["b"]}}); err != nil {
		t.Fatal(err)
	}
	_, body = get(t, f.cl["a"], f.base+"/cases?open=1&q="+url.QueryEscape("頁案件"))
	if !strings.Contains(body, "全60件") {
		t.Error("closed case in the open-only list")
	}
	_, body = get(t, f.cl["a"], f.base+"/cases?q="+url.QueryEscape("頁案件締切済み"))
	if !strings.Contains(body, "全1件") {
		t.Error("closed case not findable")
	}
}

func TestPeriodicHistoryLatestTwelve(t *testing.T) {
	f := newExcFixture(t)
	var root, previous, latest int64
	for i := 0; i < 16; i++ {
		rec := f.org["b"]
		if i == 3 {
			rec = f.org["c"] // b cannot read this edition
		}
		nc := store.NewCase{Kind: "internal", Title: fmt.Sprintf("月次履歴%02d", i),
			SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], Status: "closed",
			Cadence: model.CadenceMonthly, RecipientOrg: []int64{rec},
			Deadline: time.Date(2025, 1, 15, 0, 0, 0, 0, time.UTC).
				AddDate(0, i, 0).Format("2006-01-02"),
			PreviousCaseID: previous, SeriesID: root}
		id, err := f.store.CreateCase(nc)
		if err != nil {
			t.Fatal(err)
		}
		if root == 0 {
			root = id
			if _, err := f.store.DB().Exec(`UPDATE cases SET series_id=? WHERE id=?`, root, root); err != nil {
				t.Fatal(err)
			}
		}
		previous, latest = id, id
	}
	_, body := get(t, f.cl["b"], fmt.Sprintf("%s/cases/%d", f.base, latest))
	// Fifteen visible of sixteen, the newest twelve shown, and the
	// count is the visible count.
	for _, s := range []string{"自分が見られる全15回のうち直近12回", "全15回を表示",
		"月次履歴15", "月次履歴04", `id="periodic"`, "?editions=all#periodic"} {
		if !strings.Contains(body, s) {
			t.Errorf("detail missing %s", s)
		}
	}
	for _, s := range []string{"月次履歴00", "月次履歴03", "全16回"} {
		if strings.Contains(body, s) {
			t.Errorf("detail shows %s by default", s)
		}
	}
	_, body = get(t, f.cl["b"], fmt.Sprintf("%s/cases/%d?editions=all", f.base, latest))
	for _, s := range []string{"月次履歴00", "月次履歴15", "自分が見られる全15回を表示", "直近12回に戻す"} {
		if !strings.Contains(body, s) {
			t.Errorf("expanded detail missing %s", s)
		}
	}
	if strings.Contains(body, "月次履歴03") {
		t.Error("expanded table leaked an invisible edition")
	}
}
