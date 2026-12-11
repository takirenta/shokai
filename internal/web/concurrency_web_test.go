package web

import (
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Congestion is not a failed password: a full hashing semaphore
// refuses (after queueing) without touching the limiter, for login
// and for password change alike.
func TestArgon2CongestionDoesNotLock(t *testing.T) {
	f := newExcFixture(t)
	oldWait := argon2Wait
	argon2Wait = 20 * time.Millisecond
	defer func() { argon2Wait = oldWait }()
	for i := 0; i < cap(argon2Sem); i++ {
		argon2Sem <- struct{}{}
	}
	release := func() {
		for i := 0; i < cap(argon2Sem); i++ {
			<-argon2Sem
		}
	}
	jar, _ := cookiejar.New(nil)
	cl := &http.Client{Jar: jar}
	_, body := get(t, cl, f.base+"/login")
	tok := csrfFieldRe.FindStringSubmatch(body)[1]
	password := testPassword
	login := func() int {
		resp, err := cl.PostForm(f.base+"/login", url.Values{"login_id": {"a@x.jp"},
			"password": {password}, "csrf_token": {tok}})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.ReadAll(resp.Body)
		return resp.StatusCode
	}
	for i := 0; i < 6; i++ { // more than the lock threshold
		if code := login(); code != http.StatusTooManyRequests {
			release()
			t.Fatalf("congested login %d = %d", i, code)
		}
		// Password change, same full semaphore.
		code, _ := f.post(t, "a", "/password", url.Values{"current_password": {testPassword},
			"new_password": {"another-password-456"}, "new_password_confirm": {"another-password-456"}})
		if code != http.StatusTooManyRequests {
			release()
			t.Fatalf("congested password change %d = %d", i, code)
		}
	}
	release()
	// The password change first, on the fixture's own session: a
	// successful login reissues the account's session and would cut
	// that client off, so doing it the other way round only ever
	// proved the login page renders. Then the login, with the new
	// password. Neither was locked by the congestion.
	code, body := f.post(t, "a", "/password", url.Values{"current_password": {testPassword},
		"new_password": {"another-password-456"}, "new_password_confirm": {"another-password-456"}})
	if code != http.StatusOK || strings.Contains(body, "一時的にロックされています") {
		t.Fatalf("password change after congestion %d", code)
	}
	password = "another-password-456"
	if code := login(); code != http.StatusOK {
		t.Fatalf("correct password locked out by congestion: %d", code)
	}
}

func TestLoginLimiterCapEvicts(t *testing.T) {
	l := newLoginLimiter()
	now := time.Now()
	for i := 0; i < 10000; i++ {
		l.attempts[fmt.Sprintf("k%d", i)] = &loginAttempt{failures: 1,
			firstFailed: now.Add(-time.Duration(i) * time.Millisecond)}
	}
	if !l.reserve("new-person|x") {
		t.Fatal("a full attempts map refused a new account")
	}
	if len(l.attempts) != 10000 {
		t.Fatalf("map grew to %d", len(l.attempts))
	}
	// All locked: the earliest-expiring lock goes, not the newcomer.
	for k := range l.attempts {
		l.attempts[k].lockedUntil = now.Add(time.Hour)
	}
	if !l.reserve("another|x") {
		t.Fatal("an all-locked map refused a new account")
	}
}

func TestStaleScreensAndDoubleSubmitOverHTTP(t *testing.T) {
	f := newExcFixture(t)
	// Stale case edit: 409, typed values kept, other editor intact.
	draft, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal, Title: "元の題",
		SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"],
		Status: model.CaseDraft, ResponseMethod: model.ResponseFile, RecipientOrg: []int64{f.org["b"]}})
	if err != nil {
		t.Fatal(err)
	}
	shown, _ := f.store.CaseEditToken(draft)
	if err := f.store.UpdateCaseBasics(draft, store.CaseBasics{Title: "相手の題",
		OwnerUserID: f.user["a"], ResponseMethod: model.ResponseFile}); err != nil {
		t.Fatal(err)
	}
	code, body := f.post(t, "a", fmt.Sprintf("/cases/%d/edit", draft), url.Values{
		"title": {"自分の題"}, "response_method": {"file"}, "edit_token": {shown},
		"recipient_org_id": {itoa(f.org["b"])}, "owner_user_id": {itoa(f.user["a"])}})
	if code != http.StatusConflict {
		t.Fatalf("stale edit %d", code)
	}
	if !strings.Contains(body, "自分の題") {
		t.Fatal("conflict screen lost the typed title")
	}
	if c, _ := f.store.GetCase(draft); c.Title != "相手の題" {
		t.Fatalf("stale edit overwrote %q", c.Title)
	}

	// Stale draft: 409 with the typed value kept.
	id, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal, Title: "定型",
		SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"],
		Status: model.CaseSent, ResponseMethod: model.ResponseForm, RecipientOrg: []int64{f.org["b"]},
		Questions: []model.Question{{Label: "件数", Type: model.QuestionText}}})
	if err != nil {
		t.Fatal(err)
	}
	rec := f.recs(t, id)["b"]
	qs, _ := f.store.ListQuestions(id)
	token, _ := f.store.AnswerToken(rec.ID)
	if err := f.store.SaveDraftAnswersGuarded(rec.ID, map[int64]string{qs[0].ID: "相手の値"}, token, false, nil); err != nil {
		t.Fatal(err)
	}
	code, body = f.post(t, "b", answerPath(id, rec.ID), url.Values{"action": {"draft"},
		fmt.Sprintf("q_%d", qs[0].ID): {"自分の値"}, "answer_token": {token}})
	if code != http.StatusConflict || !strings.Contains(body, "自分の値") {
		t.Fatalf("stale draft %d, typed value kept=%v", code, strings.Contains(body, "自分の値"))
	}

	// Unseen version 2 cannot be completed from the old screen.
	fileCase, recs := f.caseTo(t, "ファイル", "b")
	f.submitRow(t, recs["b"], model.RecipientAnswered)
	states, _ := f.store.CaseRecipientStates(fileCase)
	f.submitRow(t, recs["b"], model.RecipientAnswered) // v2
	code, _ = f.post(t, "a", statusPath(fileCase, recs["b"].ID), url.Values{
		"status": {"done"}, "expected_state": {states[recs["b"].ID].Token()}})
	if code != http.StatusConflict {
		t.Fatalf("unseen v2 completed: %d", code)
	}
	if r, _ := f.store.GetRecipient(recs["b"].ID); r.Status != model.RecipientAnswered {
		t.Fatalf("row moved anyway %s", r.Status)
	}

	// The same creation form twice is one case.
	form := func() url.Values {
		return url.Values{"kind": {"internal"}, "response_method": {"file"},
			"title": {"二重送信の照会"}, "deadline": {"2027-01-31"},
			"recipient_org_id": {itoa(f.org["b"])}, "creation_token": {"one-form-token"}}
	}
	if code, body := f.post(t, "a", "/cases", form()); code != http.StatusOK {
		t.Fatalf("create %d %s", code, body)
	}
	if code, _ := f.post(t, "a", "/cases", form()); code != http.StatusOK {
		t.Fatalf("double create %d", code)
	}
	cases, _ := f.store.ListCases("", f.org["a"], f.user["a"])
	n := 0
	for _, c := range cases {
		if c.Title == "二重送信の照会" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("double submit made %d cases", n)
	}
}

func TestCasesCSVBehindHeavySemaphore(t *testing.T) {
	f := newExcFixture(t)
	for i := 0; i < cap(heavyExportSem); i++ {
		heavyExportSem <- struct{}{}
	}
	code, _ := get(t, f.cl["a"], f.base+"/export/cases.csv")
	for i := 0; i < cap(heavyExportSem); i++ {
		<-heavyExportSem
	}
	if code != http.StatusTooManyRequests {
		t.Fatalf("cases CSV ran beside the heavy exports: %d", code)
	}
	if code, _ := get(t, f.cl["a"], f.base+"/export/cases.csv"); code != http.StatusOK {
		t.Fatalf("cases CSV after release %d", code)
	}
}
