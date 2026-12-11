package web

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"shokai/internal/model"
	"shokai/internal/store"
)

// The case code in ordinary communication, end to end: subject
// lines that carry the UID and nothing private, the quick-record
// jump inside visibility, and the bulk reference screens.

func TestHandoffSubjectLines(t *testing.T) {
	c := model.Case{ID: 7, Kind: model.CaseKindInternal, Direction: model.DirectionOutgoing,
		Title: "売上\n実績の照会", Status: model.CaseSent, ResponseMethod: model.ResponseFile}
	h := buildHandoffTexts(c, []model.Recipient{
		{OrgName: "営業課", Status: model.RecipientSent, AssignedUserName: "SECRET-ASSIGNEE"},
	}, "http://intranet/cases/7")
	if !strings.HasPrefix(h.Announcement, "件名：[SHK-000007] 売上 実績の照会\n") ||
		!strings.HasPrefix(h.Reminder, "件名：[SHK-000007]【催促】 売上 実績の照会\n") {
		t.Fatalf("subjects:\n%s\n---\n%s", h.Announcement, h.Reminder)
	}
	if strings.Contains(h.Announcement+h.Reminder, "SECRET-ASSIGNEE") {
		t.Fatal("assignee leaked")
	}

	// External outgoing: the subject alone may travel in the real
	// external mail; the URL under it is internal and says so.
	ext := model.Case{ID: 8, Kind: model.CaseKindExternalOutgoing, Direction: model.DirectionOutgoing,
		Title: "取引先調査", Status: model.CaseSent, ResponseMethod: model.ResponseFile}
	h = buildHandoffTexts(ext, []model.Recipient{{OrgName: "甲社", Status: model.RecipientSent}},
		"http://intranet/cases/8")
	for _, text := range []string{h.Announcement, h.Reminder} {
		first, _, _ := strings.Cut(text, "\n")
		if !strings.HasPrefix(first, "外部メールに使える件名（この1行だけ）：[SHK-000008]") ||
			strings.Contains(first, "http") {
			t.Errorf("external subject %q", first)
		}
		if !strings.Contains(text, "案件ページのURLを外部へ送らないでください") ||
			!strings.Contains(text, "ログインしません") {
			t.Errorf("external warning missing:\n%s", text)
		}
	}
	if !strings.Contains(h.Reminder, "") {
		t.Errorf("reminder marker:\n%s", h.Reminder)
	}
}

func quickPost(t *testing.T, f *excFixture, who, q string) (int, string, string) {
	t.Helper()
	cl := &http.Client{Jar: f.cl[who].Jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := cl.PostForm(f.base+"/quick", url.Values{
		"csrf_token": {f.token(t, f.cl[who])}, "q": {q}})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), string(body)
}

func TestQuickRecordJump(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseTo(t, "売上実績", "b", "c")
	c, _ := f.store.GetCase(id)
	_, _ = f.store.AddWatcher(id, f.user["w"], f.user["a"])
	answerB := answerPath(id, rec["b"].ID)

	jumps := []struct{ who, q, want string }{
		{"b", "Re: [ " + c.UID() + "] 売上実績", ""}, // replaced below; spaces inside brackets still carry the UID
		{"b", strings.ToLower(c.UID()), answerB},
		{"b", "Fwd: 件名：[" + c.UID() + "] 売上実績", answerB},
		// A foreign host contributes only the numeric path; the
		// redirect is rebuilt locally, never an open redirect.
		{"b", "https://evil.example.jp/cases/" + itoa(id) + "?next=https://evil.example.jp/", answerB},
		{"b", "/cases/" + itoa(id), answerB},
		// Somebody else's answer URL is a hint, not an entitlement.
		{"b", f.base + answerPath(id, rec["c"].ID), answerB},
		// The consolidator with two open rows goes to bulk recording;
		// a named recipient goes to that proxy screen.
		{"a", "[" + c.UID() + "] 売上実績", "/bulk-references?case=" + c.UID()},
		{"a", f.base + answerPath(id, rec["c"].ID), answerPath(id, rec["c"].ID) + "?proxy=1"},
		{"w", c.UID(), fmt.Sprintf("/cases/%d", id)},
	}
	jumps[0].want = answerB
	for _, j := range jumps {
		code, loc, body := quickPost(t, f, j.who, j.q)
		if code != http.StatusSeeOther || loc != j.want {
			t.Errorf("%s %q: %d %q (%s), want %q", j.who, j.q, code, loc, body, j.want)
		}
	}

	// Invisible, nonexistent, ambiguous and malformed: one answer.
	// The form keeps the caller's own pasted text, so remove only
	// that echo before comparing; everything the server adds must
	// still be byte-identical.
	_, _, wantBody := quickPost(t, f, "d", "SHK-999999")
	wantBody = strings.ReplaceAll(wantBody, "SHK-999999", "<pasted>")
	for _, q := range []string{c.UID(), "SHK-999999", c.UID() + " と SHK-999999",
		"https://evil.example.jp/login", "ただの件名", "/cases/999999"} {
		code, loc, body := quickPost(t, f, "d", q)
		body = strings.ReplaceAll(body, q, "<pasted>")
		if code != http.StatusNotFound || loc != "" || body != wantBody {
			t.Errorf("oracle %q: %d %q %q", q, code, loc, body)
		}
	}

	// One open proxy row is the individual screen; a closed window
	// and a form case's consolidator read the case page.
	single, srec := f.caseTo(t, "単独", "b")
	sc, _ := f.store.GetCase(single)
	if _, loc, _ := quickPost(t, f, "a", sc.UID()); loc != answerPath(single, srec["b"].ID)+"?proxy=1" {
		t.Errorf("single proxy %q", loc)
	}
	_ = f.store.UpdateRecipientStatus(srec["b"].ID, model.RecipientReviewing)
	if _, loc, _ := quickPost(t, f, "b", sc.UID()); loc != fmt.Sprintf("/cases/%d", single) {
		t.Errorf("reviewing %q", loc)
	}
	formID, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal, Title: "数値",
		SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], Status: model.CaseSent,
		ResponseMethod: model.ResponseForm, RecipientOrg: []int64{f.org["b"]},
		Questions: []model.Question{{Label: "数", Type: model.QuestionNumber}}})
	if err != nil {
		t.Fatal(err)
	}
	fc, _ := f.store.GetCase(formID)
	frec := f.recs(t, formID)
	if _, loc, _ := quickPost(t, f, "b", fc.UID()); loc != answerPath(formID, frec["b"].ID) {
		t.Errorf("form recipient %q", loc)
	}
	if _, loc, _ := quickPost(t, f, "a", fc.UID()); loc != fmt.Sprintf("/cases/%d", formID) {
		t.Errorf("form consolidator %q", loc)
	}

	// External outgoing: replies are proxy-recorded by the
	// consolidator, one directly and several in bulk.
	ext, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindExternalOutgoing, Title: "取引先",
		SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], Status: model.CaseSent,
		ResponseMethod: model.ResponseFile, RecipientOrg: []int64{f.org["x"], f.org["y"]}})
	if err != nil {
		t.Fatal(err)
	}
	ec, _ := f.store.GetCase(ext)
	if _, loc, _ := quickPost(t, f, "a", "Re: ["+ec.UID()+"] 取引先"); loc != "/bulk-references?case="+ec.UID() {
		t.Errorf("external bulk %q", loc)
	}

	// Periodic masked UID: b cannot see the root, so the export
	// form works for b; a sees the root, so for a it is not a UID.
	root, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal, Title: "月次 初回",
		SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], Status: model.CaseClosed,
		Cadence: model.CadenceMonthly, Deadline: "2026-01-15",
		ResponseMethod: model.ResponseFile, RecipientOrg: []int64{f.org["c"]}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE cases SET series_id=? WHERE id=?`, root, root); err != nil {
		t.Fatal(err)
	}
	edition, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal, Title: "月次 次回",
		SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], Status: model.CaseSent,
		Cadence: model.CadenceMonthly, Deadline: "2026-02-15", PreviousCaseID: root,
		SeriesID: root, ResponseMethod: model.ResponseFile, RecipientOrg: []int64{f.org["b"]}})
	if err != nil {
		t.Fatal(err)
	}
	masked := fmt.Sprintf("SHK-P%d-%06d", edition, edition)
	erec := f.recs(t, edition)
	if _, loc, _ := quickPost(t, f, "b", masked); loc != answerPath(edition, erec["b"].ID) {
		t.Errorf("masked %q", loc)
	}
	_, _, wantA := quickPost(t, f, "a", "SHK-999999")
	wantA = strings.ReplaceAll(wantA, "SHK-999999", "<pasted>")
	if code, _, body := quickPost(t, f, "a", masked); code != http.StatusNotFound ||
		strings.ReplaceAll(body, masked, "<pasted>") != wantA {
		t.Errorf("masked with visible root: %d %q", code, body)
	}

	// Discoverable: nav key and the page itself.
	_, body := get(t, f.cl["b"], f.base+"/quick")
	for _, s := range []string{"クイック記録", `data-nav-key="q"`, "/bulk-references"} {
		if !strings.Contains(body, s) {
			t.Errorf("quick page missing %s", s)
		}
	}
}

func TestBulkReferenceScreens(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseTo(t, "一括案件", "b", "c")
	c, _ := f.store.GetCase(id)
	header := store.BulkReferenceColumns()
	table := header + "\n" +
		c.UID() + ",b,approval_system,DOC-B,,b.xlsx,123,," + "2026-12-10 09:30,other,\n" +
		c.UID() + ",c,email,MAIL-C,,c.xlsx,,,2026-12-10 10:00,mail,\n"

	// Scoped entry validates like any case access.
	code, body := get(t, f.cl["a"], f.base+"/bulk-references?case="+c.UID())
	if code != 200 || !strings.Contains(body, "一括案件") || !strings.Contains(body, "日本時間") {
		t.Fatalf("scoped form %d %s", code, body)
	}
	codeD, bodyD := get(t, f.cl["d"], f.base+"/bulk-references?case="+c.UID())
	codeN, bodyN := get(t, f.cl["d"], f.base+"/bulk-references?case=SHK-999999")
	if codeD != 404 || codeN != 404 || bodyD != bodyN {
		t.Fatalf("scoped oracle %d %q / %d %q", codeD, bodyD, codeN, bodyN)
	}

	code, body = f.post(t, "a", "/bulk-references/preview", url.Values{"table": {table}})
	want(t, "preview", code, 200, body)
	for _, s := range []string{"新規の受領 2件", "DOC-B", "第1版", "内容未固定"} {
		if !strings.Contains(body, s) {
			t.Errorf("preview missing %s:\n%s", s, body)
		}
	}
	token := importTokenRe.FindStringSubmatch(body)
	if token == nil {
		t.Fatalf("no token:\n%s", body)
	}
	if subs, _ := f.store.ListSubmissionsForRecipient(rec["b"].ID); len(subs) != 0 {
		t.Fatal("preview wrote")
	}
	// The preview belongs to its user and session.
	_, body = f.post(t, "b", "/bulk-references/apply", url.Values{"token": {token[1]}})
	if !strings.Contains(body, "すでに使われています") {
		t.Fatalf("other user's token: %s", body)
	}
	code, body = f.post(t, "a", "/bulk-references/apply", url.Values{"token": {token[1]}})
	want(t, "apply", code, 200, body)
	if !strings.Contains(body, "記録した受領") {
		t.Errorf("result:\n%s", body)
	}
	if subs, _ := f.store.ListSubmissionsForRecipient(rec["b"].ID); len(subs) != 1 || !subs[0].Proxy {
		t.Fatalf("subs %+v", subs)
	}
	// The token is single-use, and the same table re-entered is
	// already recorded rather than a second version.
	code, body = f.post(t, "a", "/bulk-references/apply", url.Values{"token": {token[1]}})
	if code != 200 || !strings.Contains(body, "すでに使われています") {
		t.Fatalf("token reuse %d %s", code, body)
	}
	_, body = f.post(t, "a", "/bulk-references/preview", url.Values{"table": {table}})
	if !strings.Contains(body, "記録済み 2件") {
		t.Fatalf("re-entered:\n%s", body)
	}
	token = importTokenRe.FindStringSubmatch(body)
	f.post(t, "a", "/bulk-references/apply", url.Values{"token": {token[1]}})
	if subs, _ := f.store.ListSubmissionsForRecipient(rec["b"].ID); len(subs) != 1 {
		t.Fatal("re-apply duplicated")
	}

	// An uploaded TSV, and a row the recipient may not record.
	id2, rec2 := f.caseTo(t, "アップロード", "b")
	c2, _ := f.store.GetCase(id2)
	tsv := strings.ReplaceAll(header, ",", "\t") + "\n" +
		strings.Join([]string{c2.UID(), "b", "shared_folder", "", `\\server\share\u.xlsx`,
			"u.xlsx", "", "", "2026-12-10 11:00", "shared_storage", ""}, "\t") + "\n"
	code, body = f.upload(t, "a", "/bulk-references/preview", nil,
		[]excFile{{"file", "export.tsv", tsv}})
	want(t, "tsv preview", code, 200, body)
	if !strings.Contains(body, "TSV") {
		t.Errorf("tsv:\n%s", body)
	}
	token = importTokenRe.FindStringSubmatch(body)
	f.post(t, "a", "/bulk-references/apply", url.Values{"token": {token[1]}})
	if subs, _ := f.store.ListSubmissionsForRecipient(rec2["b"].ID); len(subs) != 1 {
		t.Fatal("tsv apply")
	}
	_, body = f.post(t, "b", "/bulk-references/preview", url.Values{"table": {table}})
	if !strings.Contains(body, "取りまとめ部署の案件ではありません") || importTokenRe.MatchString(body) {
		t.Fatalf("recipient bulk:\n%s", body)
	}
}

func TestQuickViewerAndBulkBodyLimit(t *testing.T) {
	c := model.Case{ID: 3, Kind: model.CaseKindInternal, OwnerOrgID: 1,
		Status: model.CaseSent, ResponseMethod: model.ResponseFile}
	recs := []model.Recipient{{ID: 9, CaseID: 3, OrgID: 2, Status: model.RecipientSent}}
	viewer := model.User{ID: 5, OrgID: 2, Role: model.RoleViewer}
	if got := quickDestination(c, recs, viewer, 9); got != "/cases/3" {
		t.Errorf("viewer %q", got)
	}
	limits := defaultBodyLimits()
	if n, _ := limits.bodyLimitFor("/bulk-references/preview"); n != limits.csvImport {
		t.Errorf("bulk body limit %d, want the CSV import limit %d", n, limits.csvImport)
	}
}
