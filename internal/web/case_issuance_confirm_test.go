package web

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Friction fixes, part B: the next edition shows the previous
// 依頼文・説明 instead of carrying it unseen, an external-origin
// sender is chosen rather than defaulted to whoever sorts first,
// and a case goes live without a deadline only on an explicit
// confirmation — drafts are never blocked.

func casesByTitle(t *testing.T, f *excFixture) map[string]model.Case {
	t.Helper()
	cases, err := f.store.ListCases("", f.org["a"], f.user["a"])
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]model.Case{}
	for _, c := range cases {
		out[c.Title] = c
	}
	return out
}

func TestExternalSenderMustBeChosen(t *testing.T) {
	f := newExcFixture(t)
	_, body := get(t, f.cl["a"], f.base+"/cases/new?kind=external_incoming")
	if !strings.Contains(body, `<option value="" selected>発出元の外部組織を選んでください</option>`) ||
		!strings.Contains(body, `name="sender_org_id" required`) {
		t.Fatalf("sender select does not start blank:\n%s", body)
	}
	for _, k := range []string{"x", "y"} {
		if strings.Contains(body, fmt.Sprintf(`value="%d" selected`, f.org[k])) {
			t.Fatalf("external org %s preselected", k)
		}
	}
	base := func() url.Values {
		return url.Values{"kind": {"external_incoming"}, "response_method": {"file"},
			"title": {"外部照会"}, "deadline": {"2027-02-01"}, "recipient_org_id": {itoa(f.org["b"])}}
	}
	for what, v := range map[string]url.Values{
		"blank":     func() url.Values { v := base(); v.Set("sender_org_id", ""); return v }(),
		"missing":   base(),
		"malformed": func() url.Values { v := base(); v.Set("sender_org_id", "abc"); return v }(),
		"zero":      func() url.Values { v := base(); v.Set("sender_org_id", "0"); return v }(),
	} {
		code, body := f.post(t, "a", "/cases", v)
		want(t, what+" sender", code, 400, body)
		if !strings.Contains(body, "発出元の外部組織を選んでください") {
			t.Fatalf("%s sender message: %s", what, body)
		}
	}
	if n := len(casesByTitle(t, f)); n != 0 {
		t.Fatalf("refused senders created %d cases", n)
	}
	v := base()
	v.Set("sender_org_id", itoa(f.org["y"])) // the second org, chosen on purpose
	code, body := f.post(t, "a", "/cases", v)
	want(t, "chosen sender", code, 200, body)
	if c := casesByTitle(t, f)["外部照会"]; c.SenderOrgID != f.org["y"] || c.Status != model.CaseNotStarted {
		t.Fatalf("created %+v", c)
	}
}

func TestNoDeadlineCreationNeedsConfirmation(t *testing.T) {
	f := newExcFixture(t)
	internal := func(title string) url.Values {
		return url.Values{"kind": {"internal"}, "response_method": {"file"},
			"title": {title}, "recipient_org_id": {itoa(f.org["b"])}}
	}
	// Issuing at creation, blank deadline, no confirmation.
	code, body := f.post(t, "a", "/cases", internal("期限なし発出"))
	want(t, "silent no-deadline issue", code, 400, body)
	if !strings.Contains(body, "回答期限が空欄です") || !strings.Contains(body, `name="no_deadline_confirm"`) ||
		!strings.Contains(body, "期限なし発出") {
		t.Fatalf("refusal lost the form or the checkbox:\n%s", body)
	}
	if _, ok := casesByTitle(t, f)["期限なし発出"]; ok {
		t.Fatal("refused issue created a case")
	}
	// A draft is never blocked.
	v := internal("期限なし下書き")
	v.Set("as_draft", "1")
	code, body = f.post(t, "a", "/cases", v)
	want(t, "no-deadline draft", code, 200, body)
	// Confirmed, and with a deadline, both issue as before.
	v = internal("確認して期限なし")
	v.Set("no_deadline_confirm", "1")
	code, body = f.post(t, "a", "/cases", v)
	want(t, "confirmed no-deadline issue", code, 200, body)
	v = internal("期限あり")
	v.Set("deadline", "2027-02-01")
	code, body = f.post(t, "a", "/cases", v)
	want(t, "deadline issue", code, 200, body)
	cases := casesByTitle(t, f)
	if cases["期限なし下書き"].Status != model.CaseDraft ||
		cases["確認して期限なし"].Status != model.CaseSent || cases["確認して期限なし"].Deadline != "" ||
		cases["期限あり"].Status != model.CaseSent {
		t.Fatalf("cases %+v", cases)
	}

	// External-origin registration is active at once; an internal
	// collection deadline alone does not stand in for the external
	// one.
	ext := url.Values{"kind": {"external_incoming"}, "response_method": {"file"},
		"title": {"外部・期限なし"}, "internal_deadline": {"2027-01-20"},
		"sender_org_id": {itoa(f.org["x"])}, "recipient_org_id": {itoa(f.org["b"])}}
	code, body = f.post(t, "a", "/cases", ext)
	want(t, "silent external no-deadline", code, 400, body)
	if !strings.Contains(body, "外部への提出期限が空欄です") {
		t.Fatalf("external message: %s", body)
	}
	if _, ok := casesByTitle(t, f)["外部・期限なし"]; ok {
		t.Fatal("refused registration created a case")
	}
	ext.Set("no_deadline_confirm", "1")
	code, body = f.post(t, "a", "/cases", ext)
	want(t, "confirmed external no-deadline", code, 200, body)
	if c := casesByTitle(t, f)["外部・期限なし"]; c.Status != model.CaseNotStarted || c.InternalDeadline != "2027-01-20" {
		t.Fatalf("external %+v", c)
	}
}

func TestDraftIssueNoDeadlineConfirmation(t *testing.T) {
	f := newExcFixture(t)
	mk := func(title, deadline, status string) int64 {
		id, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal, Title: title,
			SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"],
			Deadline: deadline, Status: status, ResponseMethod: model.ResponseFile,
			RecipientOrg: []int64{f.org["b"]}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	draft := mk("期限なしの下書き", "", model.CaseDraft)
	code, body := f.post(t, "a", fmt.Sprintf("/cases/%d/status", draft), url.Values{"status": {"sent"}})
	want(t, "draft issue asks", code, 200, body)
	if !strings.Contains(body, "期限なしの確認") || !strings.Contains(body, "何も変更していません") ||
		!strings.Contains(body, `name="no_deadline_confirm"`) {
		t.Fatalf("confirmation screen:\n%s", body)
	}
	if c, _ := f.store.GetCase(draft); c.Status != model.CaseDraft {
		t.Fatalf("unconfirmed issue changed the case: %+v", c)
	}
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", draft),
		url.Values{"status": {"sent"}, "no_deadline_confirm": {"1"}})
	want(t, "confirmed draft issue", code, 200, body)
	if c, _ := f.store.GetCase(draft); c.Status != model.CaseSent {
		t.Fatalf("confirmed issue %+v", c)
	}

	dated := mk("期限ありの下書き", "2027-02-01", model.CaseDraft)
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", dated), url.Values{"status": {"sent"}})
	want(t, "dated draft issue", code, 200, body)
	if c, _ := f.store.GetCase(dated); c.Status != model.CaseSent {
		t.Fatalf("dated issue was held up: %+v", c)
	}

	// Reopening a closed deadline-less case asks too, and the
	// reason reopening already requires rides through.
	closed := mk("締めた期限なし", "", model.CaseClosed)
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", closed),
		url.Values{"status": {"sent"}, "reason": {"追加の回答が要るため"}})
	want(t, "reopen asks", code, 200, body)
	if !strings.Contains(body, "期限なしの確認") || !strings.Contains(body, "追加の回答が要るため") {
		t.Fatalf("reopen confirmation lost the reason:\n%s", body)
	}
	if c, _ := f.store.GetCase(closed); c.Status != model.CaseClosed {
		t.Fatalf("unconfirmed reopen changed the case: %+v", c)
	}
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", closed),
		url.Values{"status": {"sent"}, "reason": {"追加の回答が要るため"}, "no_deadline_confirm": {"1"}})
	want(t, "confirmed reopen", code, 200, body)
	if c, _ := f.store.GetCase(closed); c.Status != model.CaseSent {
		t.Fatalf("confirmed reopen %+v", c)
	}
}

var nextEditionFingerprintRe = regexp.MustCompile(`name="fingerprint" value="([^"]+)"`)

func nextEditionForm(t *testing.T, f *excFixture, srcID int64, body string) url.Values {
	t.Helper()
	m := nextEditionFingerprintRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no fingerprint in preview:\n%s", body)
	}
	v := url.Values{"confirm": {"1"}, "fingerprint": {m[1]}, "owner_user_id": {itoa(f.user["a"])}}
	recs, err := f.store.ListRecipients(srcID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		v.Set(fmt.Sprintf("recipient_%d", r.ID), "keep")
	}
	return v
}

func editionOf(t *testing.T, f *excFixture, srcID int64) (model.Case, bool) {
	t.Helper()
	cases, err := f.store.ListCases("", f.org["a"], f.user["a"])
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if c.PreviousCaseID == srcID {
			return c, true
		}
	}
	return model.Case{}, false
}

func TestNextEditionDescriptionShownAndEditable(t *testing.T) {
	f := newExcFixture(t)
	mk := func(nc store.NewCase) int64 {
		nc.OwnerOrgID, nc.OwnerUserID = f.org["a"], f.user["a"]
		nc.ResponseMethod, nc.Cadence = model.ResponseFile, model.CadenceMonthly
		nc.RecipientOrg = []int64{f.org["b"]}
		id, err := f.store.CreateCase(nc)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	// Internal, dated: last month's text is in the preview, named
	// as carried over, and the edit is what the edition gets.
	src := mk(store.NewCase{Kind: model.CaseKindInternal, Title: "2026年12月分 集計",
		Description: "12月10日までに担当の田中へ提出してください。文書番号 企-42。",
		SenderOrgID: f.org["a"], Deadline: "2026-12-10", Status: model.CaseSent})
	_, body := get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/next-edition", f.base, src))
	if !strings.Contains(body, "12月10日までに担当の田中へ提出してください。文書番号 企-42。") ||
		!strings.Contains(body, "前回分の文面をそのまま引き継いで表示しています") ||
		!strings.Contains(body, `name="description"`) {
		t.Fatalf("preview does not show the carried text:\n%s", body)
	}
	v := nextEditionForm(t, f, src, body)
	v.Set("description", "1月10日までに提出してください。")
	code, body := f.post(t, "a", fmt.Sprintf("/cases/%d/next-edition", src), v)
	want(t, "edited edition", code, 200, body)
	next, ok := editionOf(t, f, src)
	if !ok || next.Description != "1月10日までに提出してください。" || next.Status != model.CaseDraft {
		t.Fatalf("edition %+v ok=%v", next, ok)
	}
	if c, _ := f.store.GetCase(src); !strings.Contains(c.Description, "田中") {
		t.Fatalf("source text rewritten: %+v", c)
	}

	// Internal, deadline-less: warned in the preview, still made
	// as a draft with no confirmation, and clearing the text on
	// purpose clears it.
	src = mk(store.NewCase{Kind: model.CaseKindInternal, Title: "期限なし月次",
		Description: "古い依頼文", SenderOrgID: f.org["a"], Status: model.CaseSent})
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/next-edition", f.base, src))
	if !strings.Contains(body, "回答期限が空欄です") || !strings.Contains(body, "下書きで作成されます") ||
		strings.Contains(body, `name="no_deadline_confirm"`) {
		t.Fatalf("deadline-less draft preview:\n%s", body)
	}
	v = nextEditionForm(t, f, src, body)
	v.Set("description", "")
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/next-edition", src), v)
	want(t, "deadline-less draft edition", code, 200, body)
	if next, ok = editionOf(t, f, src); !ok || next.Description != "" || next.Status != model.CaseDraft {
		t.Fatalf("cleared edition %+v ok=%v", next, ok)
	}

	// External-origin, deadline-less: active at once, so the
	// confirmation is required, and a refusal keeps the edit.
	src = mk(store.NewCase{Kind: model.CaseKindExternalIncoming, Title: "省の月次照会",
		Description: "先月分の依頼文", SenderOrgID: f.org["x"], Status: model.CaseNotStarted})
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/next-edition", f.base, src))
	if !strings.Contains(body, "外部への提出期限が空欄です") || !strings.Contains(body, `name="no_deadline_confirm"`) ||
		!strings.Contains(body, "先月分の依頼文") {
		t.Fatalf("external deadline-less preview:\n%s", body)
	}
	v = nextEditionForm(t, f, src, body)
	v.Set("description", "今月分の依頼文")
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/next-edition", src), v)
	want(t, "unconfirmed external edition", code, 200, body)
	if !strings.Contains(body, "何も作成していません") || !strings.Contains(body, "今月分の依頼文") {
		t.Fatalf("refusal lost the edit:\n%s", body)
	}
	if _, ok := editionOf(t, f, src); ok {
		t.Fatal("unconfirmed external edition was created")
	}
	v.Set("no_deadline_confirm", "1")
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/next-edition", src), v)
	want(t, "confirmed external edition", code, 200, body)
	if next, ok = editionOf(t, f, src); !ok || next.Description != "今月分の依頼文" ||
		next.Status != model.CaseNotStarted || next.SenderOrgID != f.org["x"] {
		t.Fatalf("external edition %+v ok=%v", next, ok)
	}
}

func TestDuplicateExternalNoDeadlineConfirmation(t *testing.T) {
	f := newExcFixture(t)
	src, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindExternalIncoming,
		Title: "期限なし外部", SenderOrgID: f.org["x"], OwnerOrgID: f.org["a"],
		OwnerUserID: f.user["a"], Status: model.CaseNotStarted,
		ResponseMethod: model.ResponseFile, RecipientOrg: []int64{f.org["b"]}})
	if err != nil {
		t.Fatal(err)
	}
	code, body := f.post(t, "a", fmt.Sprintf("/cases/%d/duplicate", src), nil)
	want(t, "duplicate asks", code, 200, body)
	if !strings.Contains(body, "期限なしの確認") || !strings.Contains(body, "何も作成していません") {
		t.Fatalf("duplicate confirmation:\n%s", body)
	}
	if n := len(casesByTitle(t, f)); n != 1 {
		t.Fatalf("unconfirmed duplicate made %d cases", n)
	}
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/duplicate", src),
		url.Values{"no_deadline_confirm": {"1"}})
	want(t, "confirmed duplicate", code, 200, body)
	cases, _ := f.store.ListCases("", f.org["a"], f.user["a"])
	if len(cases) != 2 {
		t.Fatalf("cases %+v", cases)
	}
	for _, c := range cases {
		if c.ID != src && c.Status != model.CaseNotStarted {
			t.Fatalf("copy %+v", c)
		}
	}
}
