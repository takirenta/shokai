package web

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

// Exceptions and complete submission sets, end to end over HTTP:
// who may declare 該当なし and who may decide 対象外, reasons
// everywhere the ledger would otherwise assert something unchecked,
// 中止・無効, recipients added after issuance, proxy registration
// with its received facts, and a version that is always the whole
// set.

type excFixture struct {
	base  string
	store *store.Store
	org   map[string]int64
	user  map[string]int64
	cl    map[string]*http.Client
}

func newExcFixture(t *testing.T) *excFixture {
	t.Helper()
	t.Setenv("SHOKAI_DEV_AUTH", "")
	st, err := store.Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	hash, _ := auth.HashPassword(testPassword)
	f := &excFixture{store: st, org: map[string]int64{}, user: map[string]int64{}, cl: map[string]*http.Client{}}
	for _, o := range []struct{ key, name, kind string }{
		{"a", "企画係", "internal"}, {"b", "廃棄物対策課", "internal"}, {"c", "人事課", "internal"},
		{"d", "総務課", "internal"}, {"e", "新規課", "internal"}, {"w", "監査課", "internal"},
		{"x", "さくら市", "external"}, {"y", "みどり市", "external"},
	} {
		id, err := st.CreateOrganizationFull(model.Organization{Name: o.name, Code: o.key, Kind: o.kind, Active: true})
		if err != nil {
			t.Fatal(err)
		}
		f.org[o.key] = id
	}
	inactive, _ := st.CreateOrganizationFull(model.Organization{Name: "廃止課", Code: "i", Kind: "internal", Active: false})
	f.org["i"] = inactive
	for _, k := range []string{"a", "b", "c", "d", "e", "w"} {
		id, err := st.CreateUser(f.org[k], "担当"+k, k+"@x.jp", model.RoleStaff, hash, false)
		if err != nil {
			t.Fatal(err)
		}
		f.user[k] = id
	}
	srv, _ := New(st)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	f.base = ts.URL
	for _, k := range []string{"a", "b", "c", "d", "e", "w"} {
		jar, _ := cookiejar.New(nil)
		cl := &http.Client{Jar: jar}
		_, body := get(t, cl, ts.URL+"/login")
		tok := csrfFieldRe.FindStringSubmatch(body)[1]
		resp, _ := cl.PostForm(ts.URL+"/login", url.Values{"login_id": {k + "@x.jp"}, "password": {testPassword}, "csrf_token": {tok}})
		resp.Body.Close()
		f.cl[k] = cl
	}
	return f
}

func (f *excFixture) token(t *testing.T, cl *http.Client) string {
	t.Helper()
	_, body := get(t, cl, f.base+"/cases")
	return csrfFieldRe.FindStringSubmatch(body)[1]
}

// freshScreenTokens fills the state tokens a just-rendered screen
// would carry, for tests that post straight at a handler. A test
// that sets a token itself (the stale-screen regressions) keeps it.
var (
	tokenStatusPath = regexp.MustCompile(`^/cases/(\d+)/recipients/(\d+)/status$`)
	tokenAnswerPath = regexp.MustCompile(`^/cases/(\d+)/recipients/(\d+)/answer(/copy-previous)?$`)
	tokenCasePath   = regexp.MustCompile(`^/cases/(\d+)/(edit|final-submission|recipients/bulk-status)$`)
)

func freshScreenTokens(st *store.Store, path string, form url.Values) {
	num := func(x string) int64 { n, _ := strconv.ParseInt(x, 10, 64); return n }
	if m := tokenStatusPath.FindStringSubmatch(path); m != nil && form.Get("expected_state") == "" {
		states, _ := st.CaseRecipientStates(num(m[1]))
		form.Set("expected_state", states[num(m[2])].Token())
	}
	if m := tokenAnswerPath.FindStringSubmatch(path); m != nil && form.Get("answer_token") == "" {
		if tok, err := st.AnswerToken(num(m[2])); err == nil {
			form.Set("answer_token", tok)
		}
	}
	if m := tokenCasePath.FindStringSubmatch(path); m != nil {
		switch m[2] {
		case "edit":
			if form.Get("edit_token") == "" {
				tok, _ := st.CaseEditToken(num(m[1]))
				form.Set("edit_token", tok)
			}
		case "final-submission":
			if form.Get("expected_final_version") == "" {
				v, _ := st.LatestFinalSubmissionVersion(num(m[1]))
				form.Set("expected_final_version", strconv.Itoa(v))
			}
		case "recipients/bulk-status":
			states, _ := st.CaseRecipientStates(num(m[1]))
			for _, x := range form["recipient_id"] {
				if form.Get("expected_"+x) == "" {
					form.Set("expected_"+x, states[num(x)].Token())
				}
			}
		}
	}
}

func (f *excFixture) post(t *testing.T, who, path string, v url.Values) (int, string) {
	t.Helper()
	if v == nil {
		v = url.Values{}
	}
	v.Set("csrf_token", f.token(t, f.cl[who]))
	freshScreenTokens(f.store, path, v)
	resp, err := f.cl[who].PostForm(f.base+path, v)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	x, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(x)
}

type excFile struct{ field, name, body string }

func (f *excFixture) upload(t *testing.T, who, path string, fields url.Values, files []excFile) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("csrf_token", f.token(t, f.cl[who]))
	if fields == nil {
		fields = url.Values{}
	}
	freshScreenTokens(f.store, path, fields)
	for k, vs := range fields {
		for _, v := range vs {
			_ = mw.WriteField(k, v)
		}
	}
	for _, file := range files {
		w, _ := mw.CreateFormFile(file.field, file.name)
		_, _ = w.Write([]byte(file.body))
	}
	mw.Close()
	req, _ := http.NewRequest("POST", f.base+path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := f.cl[who].Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	x, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(x)
}

func (f *excFixture) caseTo(t *testing.T, title string, orgs ...string) (int64, map[string]model.Recipient) {
	t.Helper()
	var ids []int64
	for _, o := range orgs {
		ids = append(ids, f.org[o])
	}
	id, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal, Title: title,
		SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"],
		Deadline: time.Now().AddDate(0, 0, 30).Format("2006-01-02"), Status: model.CaseSent,
		ResponseMethod: model.ResponseFile, RecipientOrg: ids})
	if err != nil {
		t.Fatal(err)
	}
	return id, f.recs(t, id)
}

func (f *excFixture) caseToUpload(t *testing.T, title string, orgs ...string) (int64, map[string]model.Recipient) {
	t.Helper()
	id, rec := f.caseTo(t, title, orgs...)
	c, _ := f.store.GetCase(id)
	b := store.CaseBasics{Title: c.Title, Description: c.Description, OwnerUserID: c.OwnerUserID,
		ResponseMethod: c.ResponseMethod, FileHandoff: model.FileHandoffUpload, Cadence: c.EffectiveCadence()}
	if err := f.store.UpdateCaseBasics(id, b); err != nil {
		t.Fatal(err)
	}
	return id, rec
}

func (f *excFixture) recs(t *testing.T, caseID int64) map[string]model.Recipient {
	t.Helper()
	recs, err := f.store.ListRecipients(caseID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]model.Recipient{}
	for k, id := range f.org {
		for _, r := range recs {
			if r.OrgID == id {
				out[k] = r
			}
		}
	}
	return out
}

func statusPath(caseID, rid int64) string {
	return fmt.Sprintf("/cases/%d/recipients/%d/status", caseID, rid)
}
func answerPath(caseID, rid int64) string {
	return fmt.Sprintf("/cases/%d/recipients/%d/answer", caseID, rid)
}

func want(t *testing.T, what string, got, code int, body string) {
	t.Helper()
	if got != code {
		t.Fatalf("%s: %d, want %d (%s)", what, got, code, body)
	}
}

func TestExceptionsAuthorityProgressAndClosure(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseTo(t, "例外の照会", "b", "c", "d")
	_ = f.store.AssignRecipientUser(rec["b"].ID, f.user["b"])

	// 該当なし is the unit's own declaration, with a reason.
	code, body := f.post(t, "b", statusPath(id, rec["b"].ID), url.Values{"status": {"not_applicable"}})
	want(t, "NA without reason", code, 400, body)
	code, _ = f.post(t, "a", statusPath(id, rec["b"].ID), url.Values{"status": {"not_applicable"}, "reason": {"たぶん無い"}})
	want(t, "owner declaring another unit NA", code, 404, "")
	code, _ = f.post(t, "c", statusPath(id, rec["b"].ID), url.Values{"status": {"not_applicable"}, "reason": {"x"}})
	want(t, "third unit NA", code, 404, "")
	code, body = f.post(t, "b", statusPath(id, rec["b"].ID), url.Values{"status": {"not_applicable"}, "reason": {"対象施設を持っていない"}})
	want(t, "own NA", code, 200, body)

	// 対象外 is the consolidating unit's decision, with a reason.
	code, _ = f.post(t, "c", statusPath(id, rec["c"].ID), url.Values{"status": {"excluded"}, "reason": {"外れたい"}})
	want(t, "unit excluding itself", code, 404, "")
	code, body = f.post(t, "a", statusPath(id, rec["c"].ID), url.Values{"status": {"excluded"}})
	want(t, "excluded without reason", code, 400, body)
	code, body = f.post(t, "a", statusPath(id, rec["c"].ID), url.Values{"status": {"excluded"}, "reason": {"発出時の宛先誤り"}})
	want(t, "excluded", code, 200, body)

	got, _ := f.store.GetCase(id)
	if got.ProgressNotApplicable != 1 || got.ProgressExcluded != 1 || got.ProgressUnsubmitted != 1 ||
		got.RecipientDone != 0 || got.ApplicableRecipients() != 1 ||
		got.ProgressBreakdown() != "未提出1・該当なし1・対象外1" {
		t.Fatalf("progress %+v %q", got, got.ProgressBreakdown())
	}
	row, _ := f.store.GetRecipient(rec["b"].ID)
	if row.StatusReason != "対象施設を持っていない" || row.StatusSetBy != f.user["b"] || row.StatusSetAt.IsZero() {
		t.Fatalf("NA record %+v", row)
	}
	// Neither row is missing work: not waiting, not remindable, not
	// in the handover, not in the reminder text.
	_, body = get(t, f.cl["b"], f.base+"/dashboard")
	if strings.Contains(body, "例外の照会") {
		t.Fatal("NA case still on the unit's dashboard")
	}
	if targets, _ := f.store.ListReminderTargets(f.org["a"], "2999-01-01"); len(targets) != 1 || targets[0].Recipient.OrgID != f.org["d"] {
		t.Fatalf("reminder targets %+v", targets)
	}
	if h, _ := f.store.HandoverLists(f.org["b"], 0, "2026-12-11"); len(h.Assigned) != 0 {
		t.Fatalf("handover %+v", h.Assigned)
	}
	_, body = get(t, f.cl["a"], f.base+"/board")
	if !strings.Contains(body, "該当なし1・対象外1") || !strings.Contains(body, "0 / 1 件（対象分。全3件）") {
		t.Fatal("board progress")
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/aggregate", f.base, id))
	if !strings.Contains(body, "該当なしのため集約対象外") || !strings.Contains(body, "発出時の宛先誤り") {
		t.Fatal("aggregate exceptions")
	}
	_, body = get(t, f.cl["a"], f.base+"/notifications")
	if !strings.Contains(body, "該当なし") || !strings.Contains(body, "対象施設を持っていない") {
		t.Fatal("NA notification")
	}
	_, body = get(t, f.cl["c"], f.base+"/notifications")
	if !strings.Contains(body, "対象外") || !strings.Contains(body, "発出時の宛先誤り") {
		t.Fatal("excluded notification")
	}

	// Completion with nothing submitted needs a reason; then the
	// whole case is resolved and closes without one.
	code, body = f.post(t, "a", statusPath(id, rec["d"].ID), url.Values{"status": {"done"}})
	want(t, "empty done", code, 400, body)
	code, body = f.post(t, "a", statusPath(id, rec["d"].ID), url.Values{"status": {"done"}, "reason": {"電話でゼロ件を確認"}})
	want(t, "empty done with reason", code, 200, body)
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/package.json", f.base, id))
	for _, s := range []string{`"version": 11`, `"progress_not_applicable": 1`, `"progress_excluded": 1`,
		`"recipient_applicable": 1`, "電話でゼロ件を確認", `"status": "not_applicable"`} {
		if !strings.Contains(body, s) {
			t.Errorf("package JSON missing %s", s)
		}
	}
	_, body = get(t, f.cl["a"], f.base+"/export/cases.csv")
	if !strings.Contains(body, "該当なし数") || !strings.Contains(body, "完了1・該当なし1・対象外1") {
		t.Fatal("cases CSV")
	}
	logs, _ := f.store.ListAuditForCase(id)
	var audit string
	for _, e := range logs {
		audit += e.Detail + "\n"
	}
	if !strings.Contains(audit, "提出物・回答なし") || !strings.Contains(audit, "対象施設を持っていない") {
		t.Fatalf("audit %s", audit)
	}
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", id), url.Values{"status": {"closed"}})
	want(t, "close resolved", code, 200, body)

	// Form input: an excluded row's numbers leave the sum, and a
	// draft is not a response.
	formID, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal, Title: "定型",
		SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"], Status: model.CaseSent,
		ResponseMethod: model.ResponseForm, RecipientOrg: []int64{f.org["b"], f.org["c"], f.org["d"]},
		Questions: []model.Question{{Label: "件数", Type: model.QuestionNumber, Required: true}}})
	if err != nil {
		t.Fatal(err)
	}
	frec := f.recs(t, formID)
	qs, _ := f.store.ListQuestions(formID)
	q := fmt.Sprintf("q_%d", qs[0].ID)
	f.post(t, "b", answerPath(formID, frec["b"].ID), url.Values{"action": {"submit"}, q: {"10"}})
	f.post(t, "c", answerPath(formID, frec["c"].ID), url.Values{"action": {"submit"}, q: {"100"}})
	f.post(t, "d", answerPath(formID, frec["d"].ID), url.Values{"action": {"draft"}, q: {"7"}})
	code, body = f.post(t, "a", statusPath(formID, frec["d"].ID), url.Values{"status": {"done"}})
	want(t, "done on a draft only", code, 400, body)
	f.post(t, "a", statusPath(formID, frec["c"].ID), url.Values{"status": {"excluded"}, "reason": {"重複計上"}})
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/aggregate?scope=all", f.base, formID))
	if !strings.Contains(body, "合計：10") || strings.Contains(body, "合計：110") {
		t.Fatal("excluded row still in the sum")
	}
}

func TestCancelledReasonedClosureAndRecipientAddition(t *testing.T) {
	f := newExcFixture(t)
	id, _ := f.caseTo(t, "追加と締切", "b")

	// Recipients added after issuance: valid active parties only.
	code, body := f.post(t, "a", fmt.Sprintf("/cases/%d/recipients", id), url.Values{"recipient_org_id": {itoa(f.org["c"]), itoa(f.org["e"])}})
	want(t, "add recipients", code, 200, body)
	rec := f.recs(t, id)
	if rec["c"].Status != model.RecipientSent || rec["e"].Status != model.RecipientSent {
		t.Fatalf("added rows %+v", rec)
	}
	_, body = get(t, f.cl["c"], f.base+"/notifications")
	if !strings.Contains(body, "担当先に人事課が追加") {
		t.Fatal("addition notification")
	}
	for what, org := range map[string]int64{"again": f.org["c"], "external": f.org["x"], "inactive": f.org["i"], "sender": f.org["a"]} {
		code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/recipients", id), url.Values{"recipient_org_id": {itoa(org)}})
		want(t, "add "+what, code, 400, body)
	}
	code, _ = f.post(t, "b", fmt.Sprintf("/cases/%d/recipients", id), url.Values{"recipient_org_id": {itoa(f.org["d"])}})
	want(t, "recipient adding recipients", code, 404, "")

	// Closing with unresolved rows needs a reason, kept on the case.
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", id), url.Values{"status": {"closed"}})
	want(t, "unresolved close", code, 400, body)
	if !strings.Contains(body, "廃棄物対策課") {
		t.Fatalf("unresolved names missing: %s", body)
	}
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", id), url.Values{"status": {"closed"}, "reason": {"国の提出期限が来たため未着分は除いて提出"}})
	want(t, "reasoned close", code, 200, body)
	got, _ := f.store.GetCase(id)
	if got.StatusReason == "" || got.StatusSetBy != f.user["a"] {
		t.Fatalf("closure reason %+v", got)
	}
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", id), url.Values{"status": {"sent"}})
	want(t, "reopen without reason", code, 400, body)

	// 中止・無効: terminal, visible, searchable, never reopened.
	cid, crec := f.caseTo(t, "取りやめ照会", "b")
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", cid), url.Values{"status": {"cancelled"}})
	want(t, "cancel without reason", code, 400, body)
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", cid), url.Values{"status": {"cancelled"}, "reason": {"国が照会を取り下げた"}})
	want(t, "cancel", code, 200, body)
	_, body = get(t, f.cl["b"], f.base+"/cases?status=cancelled&q="+url.QueryEscape("取りやめ"))
	if !strings.Contains(body, "取りやめ照会") || !strings.Contains(body, "中止・無効") {
		t.Fatal("cancelled not searchable")
	}
	_, body = get(t, f.cl["a"], f.base+"/board")
	if !strings.Contains(body, "中止・無効") || !strings.Contains(body, "取りやめ照会") {
		t.Fatal("cancelled not on board")
	}
	_, body = get(t, f.cl["b"], f.base+"/dashboard")
	if strings.Contains(body, "取りやめ照会") {
		t.Fatal("cancelled still asking for work")
	}
	_, body = get(t, f.cl["b"], f.base+"/notifications")
	if !strings.Contains(body, "国が照会を取り下げた") {
		t.Fatal("cancel notification")
	}
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", cid), url.Values{"status": {"sent"}, "reason": {"やっぱり"}})
	want(t, "reopen cancelled", code, 400, body)
	code, _ = f.post(t, "b", answerPath(cid, crec["b"].ID), url.Values{"link_location": {"https://example.jp/a.xlsx"}})
	want(t, "submit to cancelled", code, 403, "")
	code, body = f.post(t, "a", statusPath(cid, crec["b"].ID), url.Values{"status": {"excluded"}, "reason": {"x"}})
	want(t, "row move on cancelled", code, 400, body)
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/recipients", cid), url.Values{"recipient_org_id": {itoa(f.org["c"])}})
	want(t, "add to cancelled", code, 400, body)
	// A revived inquiry is a new case.
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/duplicate", cid), nil)
	want(t, "duplicate cancelled", code, 200, body)

	// An incoming case submitted with rows open needs a reason too.
	inID, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindExternalIncoming, Title: "国照会",
		SenderOrgID: f.org["x"], OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"],
		Status: model.CaseInProgress, ResponseMethod: model.ResponseFile, RecipientOrg: []int64{f.org["b"]}})
	if err != nil {
		t.Fatal(err)
	}
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", inID), url.Values{"status": {"answered"}})
	want(t, "incoming unresolved submit", code, 400, body)
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", inID), url.Values{"status": {"answered"}, "reason": {"未着分は該当なしとして国へ説明済み"}})
	want(t, "incoming reasoned submit", code, 200, body)
}

func TestSubmissionSetsSelfCorrectionDuplicateAndZIP(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseToUpload(t, "一式の照会", "b", "c", "d")
	_, _ = f.store.AddWatcher(id, f.user["w"], f.user["a"])
	path := answerPath(id, rec["b"].ID)

	code, body := f.upload(t, "b", path,
		url.Values{"link_location": {`\\server\share\keep.xlsx`}, "link_label": {"共有"}},
		[]excFile{{"files", "a.csv", "a,1\n"}, {"files", "b.txt", "old"}})
	want(t, "v1", code, 200, body)
	for _, s := range []string{"受領：第1版を固定しました", "a.csv", "b.txt", "keep.xlsx", "提出日時"} {
		if !strings.Contains(body, s) {
			t.Errorf("receipt missing %s", s)
		}
	}
	subs, _ := f.store.ListSubmissionsForRecipient(rec["b"].ID)
	var a1, b1 model.SubmissionFile
	for _, file := range subs[0].Files {
		if file.FileName == "a.csv" {
			a1 = file
		} else {
			b1 = file
		}
	}

	// Self-correction while 回答済: keep a.csv, replace b.txt, add
	// c.txt, keep the link. The new version is the whole set.
	_, body = get(t, f.cl["b"], f.base+path)
	if !strings.Contains(body, "前版（第1版）の提出物") || !strings.Contains(body, "自己訂正") {
		t.Fatal("resubmission screen")
	}
	code, body = f.upload(t, "b", path, url.Values{
		"submission_set": {"1"}, "keep_file_id": {itoa(a1.ID), itoa(b1.ID)},
		"keep_link_id": {itoa(subs[0].Links[0].ID)},
	}, []excFile{{fmt.Sprintf("replace_file_%d", b1.ID), "b.txt", "new"}, {"files", "c.txt", "cee"}})
	want(t, "self-correction", code, 200, body)
	subs, _ = f.store.ListSubmissionsForRecipient(rec["b"].ID)
	if len(subs) != 2 || len(subs[1].Files) != 3 || len(subs[1].Links) != 1 || !subs[1].Links[0].Carried {
		t.Fatalf("v2 set %+v", subs[1])
	}
	byName := map[string]model.SubmissionFile{}
	for _, file := range subs[1].Files {
		byName[file.FileName] = file
	}
	if !byName["a.csv"].Carried || byName["a.csv"].StorageName != a1.StorageName || byName["a.csv"].SHA256 != a1.SHA256 {
		t.Fatalf("carried file %+v vs %+v", byName["a.csv"], a1)
	}
	if byName["b.txt"].Carried || byName["b.txt"].SHA256 == b1.SHA256 {
		t.Fatal("replacement not new")
	}
	if !strings.Contains(body, "受領：第2版") || !strings.Contains(body, "前版から引き継ぎ") {
		t.Fatal("v2 receipt")
	}

	// Duplicate content warns and needs an explicit confirmation.
	cpath := answerPath(id, rec["c"].ID)
	code, body = f.upload(t, "c", cpath, nil, []excFile{{"files", "x.txt", "same"}, {"files", "y.txt", "same"}})
	want(t, "duplicate in one set", code, 400, body)
	if !strings.Contains(body, "SHA-256一致") {
		t.Fatal("duplicate warning text")
	}
	code, body = f.upload(t, "c", cpath, url.Values{"confirm_duplicates": {"1"}},
		[]excFile{{"files", "x.txt", "same"}, {"files", "y.txt", "same"}})
	want(t, "confirmed duplicate", code, 200, body)
	code, body = f.upload(t, "c", cpath, nil, []excFile{{"files", "x2.txt", "same"}})
	want(t, "duplicate of previous version", code, 400, body)
	if !strings.Contains(body, "前版") {
		t.Fatal("previous-version duplicate text")
	}

	// 確認中 closes self-correction; 差し戻し needs a reason and the
	// reason lands in the thread, the history and the notice.
	f.post(t, "a", statusPath(id, rec["b"].ID), url.Values{"status": {"reviewing"}})
	code, _ = f.upload(t, "b", path, nil, []excFile{{"files", "z.txt", "z"}})
	want(t, "submit while reviewing", code, 403, "")
	code, body = f.post(t, "a", statusPath(id, rec["b"].ID), url.Values{"status": {"returned"}})
	want(t, "return without reason", code, 400, body)
	f.post(t, "a", statusPath(id, rec["b"].ID), url.Values{"status": {"returned"}, "reason": {"c.txtは不要です"}})
	_, body = get(t, f.cl["b"], fmt.Sprintf("%s/cases/%d", f.base, id))
	if !strings.Contains(body, "差し戻し理由：c.txtは不要です") {
		t.Fatal("return reason not in thread/history")
	}
	_, body = get(t, f.cl["b"], f.base+"/notifications")
	if !strings.Contains(body, "c.txtは不要です") {
		t.Fatal("return notification reason")
	}
	// Remove c.txt, keep the rest.
	subs, _ = f.store.ListSubmissionsForRecipient(rec["b"].ID)
	var keep []string
	for _, file := range subs[1].Files {
		if file.FileName != "c.txt" {
			keep = append(keep, itoa(file.ID))
		}
	}
	code, body = f.post(t, "b", path, url.Values{"submission_set": {"1"}, "keep_file_id": keep,
		"keep_link_id": {itoa(subs[1].Links[0].ID)}})
	want(t, "remove one file", code, 200, body)
	subs, _ = f.store.ListSubmissionsForRecipient(rec["b"].ID)
	if len(subs) != 3 || len(subs[2].Files) != 2 || len(subs[2].Links) != 1 {
		t.Fatalf("v3 %+v", subs[2])
	}
	f.post(t, "a", statusPath(id, rec["b"].ID), url.Values{"status": {"done"}})
	code, _ = f.upload(t, "b", path, nil, []excFile{{"files", "z.txt", "z"}})
	want(t, "submit while done", code, 403, "")
	f.post(t, "d", statusPath(id, rec["d"].ID), url.Values{"status": {"not_applicable"}, "reason": {"対象なし"}})

	// ZIP: the complete latest set, exceptions as manifest lines.
	resp, _ := f.cl["a"].Get(fmt.Sprintf("%s/cases/%d/export/submissions.zip", f.base, id))
	zb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(zb), int64(len(zb)))
	if err != nil {
		t.Fatal(err)
	}
	var names, manifest string
	for _, file := range zr.File {
		names += file.Name + "\n"
		if file.Name == "manifest.csv" {
			rc, _ := file.Open()
			x, _ := io.ReadAll(rc)
			rc.Close()
			manifest = string(x)
		}
	}
	if !strings.Contains(names, "a.csv") || !strings.Contains(names, "b.txt") || strings.Contains(names, "c.txt") {
		t.Fatalf("zip set %s", names)
	}
	if !strings.Contains(manifest, "keep.xlsx") || !strings.Contains(manifest, "該当なし（集約対象外）") ||
		!strings.Contains(manifest, "引き継ぎ") {
		t.Fatalf("manifest %s", manifest)
	}
	// Privacy is unchanged: watcher and other recipient see status,
	// never the set.
	for _, who := range []string{"w", "c"} {
		_, body = get(t, f.cl[who], fmt.Sprintf("%s/cases/%d", f.base, id))
		if strings.Contains(body, "keep.xlsx") || strings.Contains(body, a1.SHA256) {
			t.Fatalf("%s sees the submission", who)
		}
		code, _ = get(t, f.cl[who], f.base+path)
		want(t, who+" on the submission screen", code, 404, "")
	}
	// A missing file fails the ZIP whole.
	if err := os.Remove(f.store.AttachmentFilePath(id, a1.StorageName)); err != nil {
		t.Fatal(err)
	}
	code, _ = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/submissions.zip", f.base, id))
	want(t, "zip with a missing file", code, 500, "")
}

func TestProxyInternalAndExternal(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseToUpload(t, "代理の照会", "b", "c")
	path := answerPath(id, rec["b"].ID) + "?proxy=1"
	proxy := url.Values{"received_at": {"2026-12-10T09:30"}, "received_method": {"mail"}}

	code, body := f.upload(t, "a", path, nil, []excFile{{"files", "mailed.csv", "m"}})
	want(t, "proxy without received facts", code, 400, body)
	code, _ = f.upload(t, "c", path, proxy, []excFile{{"files", "x.csv", "m"}})
	want(t, "third unit proxy", code, 404, "")
	code, _ = f.upload(t, "b", path, proxy, []excFile{{"files", "x.csv", "m"}})
	want(t, "proxying oneself", code, 404, "")
	code, body = f.upload(t, "a", path, url.Values{"received_at": {"2999-01-01T09:30"}, "received_method": {"mail"}},
		[]excFile{{"files", "x.csv", "m"}})
	want(t, "future received", code, 400, body)

	code, body = f.upload(t, "a", path, proxy, []excFile{{"files", "mailed.csv", "m"}})
	want(t, "internal proxy", code, 200, body)
	for _, s := range []string{"代理記録", "登録者：担当a", "受領日時：2026-12-10 09:30（メール）", "mailed.csv"} {
		if !strings.Contains(body, s) {
			t.Errorf("proxy receipt missing %s", s)
		}
	}
	subs, _ := f.store.ListSubmissionsForRecipient(rec["b"].ID)
	if !subs[0].Proxy || subs[0].ReceivedMethod != "mail" || subs[0].ReceivedAt.UTC().Format("2006-01-02T15:04") != "2026-12-10T00:30" {
		t.Fatalf("proxy record %+v", subs[0])
	}
	_, body = get(t, f.cl["b"], f.base+"/notifications")
	if !strings.Contains(body, "代理記録") || !strings.Contains(body, "2026-12-10 09:30") {
		t.Fatal("named unit not told")
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/answers.csv", f.base, id))
	if !strings.Contains(body, "代理記録") || !strings.Contains(body, "2026-12-10 09:30") || !strings.Contains(body, "メール") {
		t.Fatal("proxy CSV")
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/package.json", f.base, id))
	if !strings.Contains(body, `"received_method": "mail"`) || !strings.Contains(body, "2026-12-10T00:30:00Z") {
		t.Fatal("proxy JSON")
	}
	// A proxy correction while 回答済 carries the set; 確認中 closes it.
	code, body = f.upload(t, "a", path, url.Values{"received_at": {"2026-12-10T16:00"}, "received_method": {"shared_storage"}},
		[]excFile{{"files", "extra.txt", "e"}})
	want(t, "proxy correction", code, 200, body)
	subs, _ = f.store.ListSubmissionsForRecipient(rec["b"].ID)
	if len(subs[1].Files) != 2 {
		t.Fatalf("proxy set dropped a file: %+v", subs[1].Files)
	}
	f.post(t, "a", statusPath(id, rec["b"].ID), url.Values{"status": {"reviewing"}})
	code, _ = f.upload(t, "a", path, proxy, []excFile{{"files", "z.txt", "z"}})
	want(t, "proxy while reviewing", code, 403, "")

	// Legacy external record: the same received facts, and the consolidating unit
	// records an external 該当なし.
	extID, err := insertLegacyOutgoingCase(f.store, store.NewCase{Kind: model.CaseKindExternalOutgoing, Title: "市調査",
		SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"], Status: model.CaseSent,
		ResponseMethod: model.ResponseFile, RecipientOrg: []int64{f.org["x"], f.org["y"]}})
	if err != nil {
		t.Fatal(err)
	}
	erec := f.recs(t, extID)
	code, body = f.post(t, "a", answerPath(extID, erec["x"].ID),
		url.Values{"received_at": {"2026-12-09T15:00"}, "received_method": {"paper"},
			"ref_route": {"other"}, "ref_document_number": {"市文書-1"}, "ref_file_name": {"city.csv"}})
	want(t, "external proxy", code, 200, body)
	if !strings.Contains(body, "紙・対面") || !strings.Contains(body, "代理記録") {
		t.Fatal("external proxy receipt")
	}
	code, body = f.post(t, "a", statusPath(extID, erec["y"].ID), url.Values{"status": {"not_applicable"}, "reason": {"対象事業なしと文書で回答"}})
	want(t, "external NA recorded", code, 200, body)
	// Internal form input has no proxy.
	formID, _ := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal, Title: "定型2",
		SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"], Status: model.CaseSent,
		ResponseMethod: model.ResponseForm, RecipientOrg: []int64{f.org["b"]},
		Questions: []model.Question{{Label: "件数", Type: model.QuestionNumber}}})
	frec := f.recs(t, formID)
	code, _ = get(t, f.cl["a"], f.base+answerPath(formID, frec["b"].ID)+"?proxy=1")
	want(t, "internal form proxy", code, 404, "")
}
