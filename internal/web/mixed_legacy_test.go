package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Migration can preserve an external assignee row on a case whose
// stored kind is a current origin (mixed outgoing stays internal;
// incoming becomes external-origin). Contact-text safety follows
// the rows, while the ledger data and finishing paths stay.

func TestMixedLegacyHandoffSuppressionTable(t *testing.T) {
	for _, kind := range []string{model.CaseKindInternal, model.CaseKindExternalIncoming} {
		for _, status := range []string{model.RecipientSent, model.RecipientDone, model.RecipientExcluded} {
			c := model.Case{ID: 9, Kind: kind, Title: "混在", Status: model.CaseSent, ResponseMethod: model.ResponseFile}
			h := buildHandoffTexts(c, []model.Recipient{
				{OrgName: "内部課", OrgKind: model.OrgKindInternal, Status: model.RecipientSent},
				{OrgName: "外部市", OrgKind: model.OrgKindExternal, Status: status},
			}, "http://intranet/cases/9")
			if !h.SuppressedMixedLegacy || h.Announcement != "" || h.Reminder != "" || h.CaseURL != "" || h.Missing != 0 {
				t.Errorf("%s/%s: %+v", kind, status, h)
			}
		}
	}
	c := model.Case{ID: 9, Kind: model.CaseKindInternal, Title: "不明", Status: model.CaseSent}
	if h := buildHandoffTexts(c, []model.Recipient{{OrgName: "不明", Status: model.RecipientSent}}, "/cases/9"); !h.SuppressedMixedLegacy {
		t.Errorf("unknown org kind not fail-closed: %+v", h)
	}
}

func addMixedExternalRow(t *testing.T, f *excFixture, caseID int64) model.Recipient {
	t.Helper()
	if _, err := f.store.DB().Exec(`INSERT INTO case_recipients(case_id,org_id,status) VALUES(?,?,?)`,
		caseID, f.org["x"], model.RecipientSent); err != nil {
		t.Fatal(err)
	}
	return f.recs(t, caseID)["x"]
}

func TestMixedLegacyCaseSafeButFinishable(t *testing.T) {
	f := newExcFixture(t)
	if _, err := f.store.DB().Exec(`UPDATE organizations SET contact_name='CONTACT-SECRET',contact_email='secret@example.jp' WHERE id=?`, f.org["x"]); err != nil {
		t.Fatal(err)
	}
	id, rec := f.caseTo(t, "混在レガシー照会", "b")
	ext := addMixedExternalRow(t, f, id)

	_, body := get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d", f.base, id))
	for _, want := range []string{"data-handoff-suppressed-mixed-legacy", "外部担当先が残っているため、連絡文は生成しません", "さくら市", "外部組織（旧担当先）", "既存経路の提出参照を一括記録"} {
		if !strings.Contains(body, want) {
			t.Errorf("detail missing %q", want)
		}
	}
	for _, absent := range []string{"handoff-announcement", "handoff-reminder", fmt.Sprintf("/cases/%d/submit", id), f.base, `value="all_missing"`, "CONTACT-SECRET"} {
		if strings.Contains(body, absent) {
			t.Errorf("detail leaks/offers %q", absent)
		}
	}

	// The submit link itself remains safe for the internal unit and
	// never selects the external row for the consolidating unit.
	if code, loc, _ := doNoRedirect(t, noRedirectAs(f.cl["b"]), http.MethodGet, fmt.Sprintf("%s/cases/%d/submit", f.base, id), nil); code != http.StatusSeeOther || loc != answerPath(id, rec["b"].ID) {
		t.Errorf("internal submit: %d %q", code, loc)
	}
	if code, loc, _ := doNoRedirect(t, noRedirectAs(f.cl["a"]), http.MethodGet, fmt.Sprintf("%s/cases/%d/submit?proxy=1", f.base, id), nil); code != http.StatusSeeOther || loc != fmt.Sprintf("/cases/%d", id) {
		t.Errorf("owner submit: %d %q", code, loc)
	}

	// Common notices notify internal users only and do not copy
	// external contact details into notifications.
	code, body := f.post(t, "a", fmt.Sprintf("/cases/%d/notices", id), url.Values{"body": {"内部確認"}})
	want(t, "notice", code, 200, body)
	if f.noticesOf(f.user["b"], model.NotifyCommonNotice) != 1 {
		t.Fatal("internal assignee not notified")
	}
	var leaked int
	if err := f.store.DB().QueryRow(`SELECT COUNT(*) FROM notifications WHERE body LIKE '%CONTACT-SECRET%' OR body LIKE '%secret@example.jp%'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("notification contact leak %d %v", leaked, err)
	}

	// all_missing belongs to generated internal text: a stale or
	// direct POST records the internal row only. Explicit selection
	// still records actual existing-route contact with the external row.
	path := fmt.Sprintf("/cases/%d/recipients/bulk-remind", id)
	code, body = f.post(t, "a", path, url.Values{"confirm": {"1"}, "method": {"mail"}, "scope": {"all_missing"}})
	want(t, "all missing", code, 200, body)
	stats, _ := f.store.RecipientReminderStats(id)
	if stats[rec["b"].ID].Count != 1 || stats[ext.ID].Count != 0 {
		t.Fatalf("all_missing stats %+v", stats)
	}
	code, body = f.post(t, "a", path, url.Values{"confirm": {"1"}, "method": {"mail"}, "recipient_id": {itoa(ext.ID)}})
	want(t, "selected external reminder", code, 200, body)
	stats, _ = f.store.RecipientReminderStats(id)
	if stats[ext.ID].Count != 1 {
		t.Fatalf("selected external stats %+v", stats)
	}

	// Authenticated exports preserve the row unambiguously in JSON;
	// no generated absolute case URL or contact sentinel rides along.
	for _, path := range []string{"/export/all.json", fmt.Sprintf("/cases/%d/export/package.json", id)} {
		_, body = get(t, f.cl["a"], f.base+path)
		for _, want := range []string{"混在レガシー照会", "さくら市", `"org_kind": "external"`, `"proxy_entry": true`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s missing %q", path, want)
			}
		}
		if strings.Contains(body, f.base) || strings.Contains(body, "CONTACT-SECRET") {
			t.Errorf("%s generated URL/contact leak", path)
		}
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/answers.csv", f.base, id))
	if !strings.Contains(body, "さくら市") {
		t.Error("answers CSV dropped external row")
	}

	// The logged-in user's own ICS may keep the case URL; it is not
	// external-facing copy text and carries no external row/contact.
	_, ics := get(t, f.cl["a"], f.base+"/calendar.ics")
	if !strings.Contains(ics, "混在レガシー照会") || !strings.Contains(ics, fmt.Sprintf("/cases/%d", id)) ||
		strings.Contains(ics, "さくら市") || strings.Contains(ics, "CONTACT-SECRET") {
		t.Errorf("mixed ICS:\n%s", ics)
	}

	// Quick record can still reach the file proxy row, and the case
	// can be closed and archived with both rows preserved.
	c, _ := f.store.GetCase(id)
	recipients, _ := f.store.ListRecipients(id)
	user, _ := f.store.GetUser(f.user["a"])
	if got := quickDestination(c, recipients, user, ext.ID); got != answerPath(id, ext.ID)+"?proxy=1" {
		t.Errorf("quick external file proxy = %q", got)
	}
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", id),
		url.Values{"status": {"closed"}, "reason": {"旧記録の整理"}, "confirm": {"1"}})
	want(t, "close mixed", code, 200, body)
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/archive", id), url.Values{"confirm": {"1"}})
	want(t, "archive mixed", code, 200, body)
	if recipients, _ := f.store.ListRecipients(id); len(recipients) != 2 {
		t.Fatalf("rows after archive %+v", recipients)
	}
}

func TestMixedLegacyFormExternalProxyOnly(t *testing.T) {
	f := newExcFixture(t)
	id, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindExternalIncoming, Title: "混在定型",
		SenderOrgID: f.org["y"], OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"],
		Status: model.CaseInProgress, ResponseMethod: model.ResponseForm, Deadline: "2027-03-01",
		RecipientOrg: []int64{f.org["b"]}, Questions: []model.Question{{Label: "件数", Type: "number", Required: true}}})
	if err != nil {
		t.Fatal(err)
	}
	rec := f.recs(t, id)
	ext := addMixedExternalRow(t, f, id)
	qs, _ := f.store.ListQuestions(id)
	q := fmt.Sprintf("q_%d", qs[0].ID)

	_, body := get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d", f.base, id))
	if !strings.Contains(body, "data-handoff-suppressed-mixed-legacy") || !strings.Contains(body, "メール等で受け取った回答を代理入力") ||
		strings.Contains(body, "handoff-announcement") {
		t.Fatalf("mixed form detail:\n%s", body)
	}
	// Internal another-unit form proxy remains a 404.
	if code, _ := get(t, f.cl["a"], f.base+answerPath(id, rec["b"].ID)+"?proxy=1"); code != http.StatusNotFound {
		t.Errorf("internal form proxy = %d, want 404", code)
	}
	tok, _ := f.store.AnswerToken(ext.ID)
	code, body := f.post(t, "a", answerPath(id, ext.ID)+"?proxy=1", url.Values{
		"action": {"submit"}, q: {"5"}, "answer_token": {tok}, "received_at": {"2026-12-10T09:30"}, "received_method": {"mail"}})
	want(t, "external form proxy", code, 200, body)
	if vs, _ := f.store.ListFormSubmissionsForRecipient(ext.ID); len(vs) != 1 || !vs[0].Proxy {
		t.Fatalf("external proxy versions %+v", vs)
	}
}
