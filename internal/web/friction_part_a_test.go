package web

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Friction fixes, part A: one emailed submission is not sent to the
// bulk table, bulk review/completion can select a whole list, and a
// case with many assignees can be scanned before its long table.

// Several open proxy rows ask which assignee this one submission is
// from, with bulk recording as the explicit other choice. The rows
// are exactly the ones quickAction allows, missing rows first, and
// resolving the case inside visibility is unchanged.
func TestQuickSeveralAssigneesOffersOneOrBulk(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseTo(t, "メールで届いた照会", "b", "c", "d", "e")
	c, _ := f.store.GetCase(id)
	// b already submitted (a correcting version is still allowed),
	// d was sent back, and e is being checked, so e's window is shut.
	_ = f.store.UpdateRecipientStatus(rec["b"].ID, model.RecipientAnswered)
	_ = f.store.UpdateRecipientStatus(rec["d"].ID, model.RecipientReturned)
	_ = f.store.UpdateRecipientStatus(rec["e"].ID, model.RecipientReviewing)

	code, loc, body := quickPost(t, f, "a", "Re: ["+c.UID()+"] メールで届いた照会")
	if code != http.StatusOK || loc != "" {
		t.Fatalf("choice: %d %q (%s)", code, loc, body)
	}
	for _, s := range []string{
		"1件だけ記録する", "表からまとめて記録する",
		answerPath(id, rec["b"].ID) + "?proxy=1",
		answerPath(id, rec["c"].ID) + "?proxy=1",
		answerPath(id, rec["d"].ID) + "?proxy=1",
		"/bulk-references?case=" + c.UID(),
		fmt.Sprintf("/cases/%d", id),
		"data-kbd-item autofocus",
	} {
		if !strings.Contains(body, s) {
			t.Errorf("choice missing %q:\n%s", s, body)
		}
	}
	if strings.Contains(body, answerPath(id, rec["e"].ID)) {
		t.Errorf("a row being checked was offered:\n%s", body)
	}
	// The mail that just arrived is almost always a missing row, so
	// c and d come before the row that already submitted.
	answered := strings.Index(body, answerPath(id, rec["b"].ID))
	for _, k := range []string{"c", "d"} {
		if i := strings.Index(body, answerPath(id, rec[k].ID)); i < 0 || i > answered {
			t.Errorf("missing row %s at %d, answered row at %d", k, i, answered)
		}
	}

	// An assignee still goes straight to their own screen, and an
	// invisible case still answers exactly like a nonexistent one:
	// the choice adds no address that names a case.
	if _, loc, _ := quickPost(t, f, "c", c.UID()); loc != answerPath(id, rec["c"].ID) {
		t.Errorf("own row %q", loc)
	}
	_, _, wantBody := quickPost(t, f, "w", "SHK-999999")
	wantBody = strings.ReplaceAll(wantBody, "SHK-999999", "<pasted>")
	code, loc, body = quickPost(t, f, "w", c.UID())
	if code != http.StatusNotFound || loc != "" ||
		strings.ReplaceAll(body, c.UID(), "<pasted>") != wantBody {
		t.Errorf("invisible choice oracle: %d %q %q", code, loc, body)
	}
}

// Both bulk status forms carry their own select-visible/clear
// controls. They start hidden (the plain lists are the no-JavaScript
// screen), are buttons rather than submits, and the script is scoped
// to one form's recipient_id boxes, so the confirmation checkbox is
// never ticked for the user.
func TestBulkReviewAndCompleteSelectAll(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseTo(t, "一括選択の照会", "b", "c", "d")
	f.submitRow(t, rec["b"], model.RecipientAnswered)
	f.submitRow(t, rec["c"], model.RecipientAnswered)

	code, body := get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d", f.base, id))
	want(t, "case page", code, 200, body)
	for _, s := range []string{
		`data-bulk-select="reviewing"`, `data-bulk-select="done"`,
		`aria-label="確認中にする担当先を表示中すべて選択"`,
		`aria-label="完了にする担当先を表示中すべて選択"`,
		`aria-label="確認中にする担当先の選択を解除"`,
		`aria-label="完了にする担当先の選択を解除"`,
		`form.querySelectorAll('input[type="checkbox"][name="recipient_id"]')`,
		"controls.hidden = false",
	} {
		if !strings.Contains(body, s) {
			t.Errorf("bulk select missing %q", s)
		}
	}
	if n := strings.Count(body, "data-bulk-select-controls hidden"); n != 2 {
		t.Errorf("hidden control sets %d, want 2 (review and completion)", n)
	}
	if n := strings.Count(body, `type="button" data-bulk-select-all`); n != 2 {
		t.Errorf("select-all buttons %d, want 2", n)
	}
	if n := strings.Count(body, `data-bulk-select-count aria-live="polite"`); n != 2 {
		t.Errorf("selection counts %d, want 2", n)
	}
	// No confirmation arrives pre-ticked, and the script never names
	// the confirmation box.
	if strings.Contains(body, `name="confirm" value="1" checked`) ||
		strings.Contains(body, `[name="confirm"]`) {
		t.Error("confirmation can be ticked by the page")
	}
	// The checkbox lists themselves are still rendered server-side.
	for _, k := range []string{"b", "c", "d"} {
		if !strings.Contains(body, fmt.Sprintf(`name="recipient_id" value="%d"`, rec[k].ID)) {
			t.Errorf("recipient %s checkbox missing without JavaScript", k)
		}
	}

	// A recipient unit gets no bulk forms and no controls.
	_, body = get(t, f.cl["b"], fmt.Sprintf("%s/cases/%d", f.base, id))
	if strings.Contains(body, "data-bulk-select") {
		t.Error("recipient unit was offered bulk selection")
	}
}

// Eight or more assignees get a page nav and a missing-first summary
// whose names anchor to the unchanged table; a small case is not
// given another copy of its short list.
func TestCaseDetailManyAssigneesSummary(t *testing.T) {
	f := newExcFixture(t)
	var orgs []int64
	for i := 1; i <= 8; i++ {
		orgID, err := f.store.CreateOrganizationFull(model.Organization{
			Name: fmt.Sprintf("担当課%02d", i), Code: fmt.Sprintf("u%02d", i),
			Kind: "internal", Active: true})
		if err != nil {
			t.Fatal(err)
		}
		orgs = append(orgs, orgID)
	}
	id, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal,
		Title: "担当先の多い照会", SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"],
		OwnerUserID: f.user["a"], Status: model.CaseSent,
		ResponseMethod: model.ResponseFile, RecipientOrg: orgs})
	if err != nil {
		t.Fatal(err)
	}
	recs, err := f.store.ListRecipients(id)
	if err != nil || len(recs) != 8 {
		t.Fatalf("recipients %v %v", recs, err)
	}
	_ = f.store.UpdateRecipientStatus(recs[2].ID, model.RecipientReturned)
	_ = f.store.UpdateRecipientStatus(recs[3].ID, model.RecipientAnswered)
	_ = f.store.UpdateRecipientStatus(recs[4].ID, model.RecipientReviewing)
	_ = f.store.UpdateRecipientStatus(recs[5].ID, model.RecipientDone)
	_ = f.store.SetRecipientStatusWithReason(recs[6].ID, model.RecipientNotApplicable, "施設なし", f.user["a"])
	_ = f.store.SetRecipientStatusWithReason(recs[7].ID, model.RecipientExcluded, "宛先誤り", f.user["a"])

	code, body := get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d", f.base, id))
	want(t, "many assignees", code, 200, body)
	for _, s := range []string{
		"data-case-nav", `href="#recipient-summary"`, `href="#bulk"`,
		`href="#threads"`, `href="#activity"`,
		`id="bulk"`, `id="threads"`, `id="activity"`, "全8件",
	} {
		if !strings.Contains(body, s) {
			t.Errorf("many-assignee page missing %q", s)
		}
	}
	start := strings.Index(body, `id="recipient-summary"`)
	if start < 0 {
		t.Fatalf("no summary:\n%s", body)
	}
	summary := body[start:]
	if end := strings.Index(summary, "</nav>"); end >= 0 {
		summary = summary[:end]
	}
	// Missing first, then the rows to check, then the settled ones;
	// every assignee is in the summary and keeps its table row.
	groups := []string{"まだ提出が要る", "提出済み・確認中", "決着"}
	for i := 1; i < len(groups); i++ {
		if strings.Index(summary, groups[i-1]) > strings.Index(summary, groups[i]) {
			t.Errorf("summary group order %q after %q:\n%s", groups[i-1], groups[i], summary)
		}
	}
	for _, rec := range recs {
		if !strings.Contains(summary, fmt.Sprintf(`href="#recipient-%d"`, rec.ID)) ||
			!strings.Contains(summary, rec.OrgName) {
			t.Errorf("summary missing %s", rec.OrgName)
		}
		if !strings.Contains(body, fmt.Sprintf(`<tr id="recipient-%d" tabindex="-1">`, rec.ID)) {
			t.Errorf("table row anchor missing for %s", rec.OrgName)
		}
	}
	// A settled row is not presented as missing work.
	if i, j := strings.Index(summary, recs[5].OrgName), strings.Index(summary, "決着"); i < j {
		t.Errorf("done row before the settled group:\n%s", summary)
	}

	small, _ := f.caseTo(t, "担当先の少ない照会", "b", "c")
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d", f.base, small))
	if strings.Contains(body, "recipient-summary") || strings.Contains(body, "data-case-nav") {
		t.Error("small case got a redundant summary")
	}
}
