package web

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"shokai/internal/model"
)

func TestWithWeekdayAndOfferedStatuses(t *testing.T) {
	if got := withWeekday("2026-12-11 15:00"); got != "2026-12-11（金） 15:00" {
		t.Errorf("withWeekday = %q", got)
	}
	if got := withWeekday(""); got != "" {
		t.Errorf("empty deadline = %q", got)
	}
	sent := offeredCaseStatuses(model.Case{Direction: model.DirectionOutgoing, Status: model.CaseSent})
	for _, o := range sent {
		if o.Value == model.CaseDraft || o.Value == model.CaseCancelled {
			t.Errorf("issued case offered %q", o.Value)
		}
	}
	if len(sent) == 0 || sent[0].Value != model.CaseSent {
		t.Errorf("current status first: %+v", sent)
	}
}

func TestUIErrorPageAndPreservedInput(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseTo(t, "画面の照会", "b")

	// A 404 is a page in the layout, not a plain-text dead end,
	// and keeps its status and message.
	code, body := get(t, f.cl["a"], f.base+"/cases/999999")
	if code != 404 || !strings.Contains(body, "案件が見つかりません") ||
		!strings.Contains(body, "ダッシュボードへ") || !strings.Contains(body, `aria-label="主な画面"`) {
		t.Errorf("error page %d:\n%s", code, body)
	}

	// The detail page says what to do next, folds the add forms,
	// and never offers a reminder notification that does not exist.
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d", f.base, id))
	for _, want := range []string{"次にやること", "履歴とコメント", "担当先ごとの質疑",
		"様式・原本・参考資料を追加する", "催促を記録", "中止・無効にする（再開できません）",
		`value="sent" selected`} {
		if !strings.Contains(body, want) {
			t.Errorf("case detail missing %q", want)
		}
	}
	if strings.Contains(body, `value="system"`) || strings.Contains(body, "アクティビティ") {
		t.Error("case detail still offers the phantom notification or the old heading")
	}
	code, _ = f.post(t, "a", fmt.Sprintf("/cases/%d/recipients/%d/remind", id, rec["b"].ID),
		url.Values{"method": {"system"}})
	if code != 400 {
		t.Errorf("system reminder = %d, want 400", code)
	}

	// Pasted quick text survives a miss.
	code, body = f.post(t, "a", "/quick", url.Values{"q": {"件名だけの貼り付け"}})
	if code != 404 || !strings.Contains(body, "件名だけの貼り付け") {
		t.Errorf("quick %d:\n%s", code, body)
	}

	// Creation keeps the typing and names both outcomes.
	_, body = get(t, f.cl["a"], f.base+"/cases/new?kind=internal")
	if !strings.Contains(body, "下書きとして作成する") ||
		!strings.Contains(body, "作成して発出する（担当部署に通知します）") {
		t.Error("create buttons")
	}
	_, body = f.post(t, "a", "/cases", url.Values{
		"kind": {"internal"}, "response_method": {"file"}, "title": {"残る件名"},
		"description": {"残る依頼文"}, "deadline": {"2027-01-20"}})
	if !strings.Contains(body, "残る件名") || !strings.Contains(body, "残る依頼文") ||
		!strings.Contains(body, "2027-01-20") {
		t.Errorf("create re-render lost input:\n%s", body)
	}

	// A reference without its route comes back with the fields.
	code, body = f.post(t, "b", fmt.Sprintf("/cases/%d/recipients/%d/answer", id, rec["b"].ID),
		url.Values{"ref_route": {""}, "ref_document_number": {"決裁-42"},
			"ref_file_name": {"回答.xlsx"}, "note": {"残るメモ"}})
	if code != 400 || !strings.Contains(body, "決裁-42") || !strings.Contains(body, "残るメモ") ||
		!strings.Contains(body, "経路を選んでください") {
		t.Errorf("submission re-render %d:\n%s", code, body)
	}

	// A pasted bulk table stays on the preview, errors and all.
	table := "kind,title\ninternal,残る表の行\n"
	_, body = f.post(t, "a", "/bulk-cases/preview", url.Values{"table": {table}})
	if !strings.Contains(body, "残る表の行") || !strings.Contains(body, "貼り付けた表を直す") {
		t.Errorf("bulk preview lost the table:\n%s", body)
	}

	// The confirmation checkbox on a current screen is enforced.
	code, _ = f.post(t, "a", "/filters/1/delete", url.Values{"confirm_required": {"1"}})
	if code != 400 {
		t.Errorf("unconfirmed filter delete = %d", code)
	}

	_, body = get(t, f.cl["a"], f.base+"/help")
	if !strings.Contains(body, "Shokaiは照会の台帳です") || !strings.Contains(body, "外部の組織はログインしません") {
		t.Error("help page")
	}
	_, body = get(t, f.cl["a"], f.base+"/cases?waiting=1")
	if !strings.Contains(body, "ダッシュボードから引き継いだ条件") || !strings.Contains(body, "filtered=1") {
		t.Error("hidden condition / filtered CSV")
	}
}

// Found in a real Chromium pass (2026-12-11): the recipient ledger
// crushed its columns and stretched the narrow page sideways, nav
// labels broke mid-word, and print carried the navigation summary
// and a blank operation column. The hooks below are what keep the
// wide tables scrolling in their own frame and the print clean.
func TestWideTableAndPrintHooks(t *testing.T) {
	f := newExcFixture(t)
	id, _ := f.caseTo(t, "表の照会", "b")
	_, body := get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d", f.base, id))
	for _, want := range []string{
		`.table-scroll { overflow-x: auto;`,
		`td, .card { overflow-wrap: break-word; }`,
		`white-space: nowrap`,
		`flex-wrap: wrap; max-width: 100%`,
		`.table-scroll table { min-width: 0 !important; }`,
		`h1, h2, h3 { break-after: avoid; }`,
		`<th scope="col" class="no-print">操作</th>`,
		`<td class="no-print">`,
		`cols<5`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("layout/detail missing %q", want)
		}
	}
	if strings.Contains(body, "td, .card { overflow-wrap: anywhere; }") {
		t.Error("anywhere is back: it crushes ledger columns")
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/next-edition", f.base, id))
	if !strings.Contains(body, `<label for="next-owner">`) ||
		!strings.Contains(body, `id="next-owner" name="owner_user_id"`) {
		t.Error("next-edition owner select has no label")
	}
}
