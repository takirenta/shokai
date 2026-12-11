package web

import (
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

// The shared /cases/{id}/submit link of the copy-ready texts:
// own unit straight to its screen, everyone else who may see the
// case to the case page, invisible exactly like nonexistent, and
// the login wall in between.

func noRedirectAs(cl *http.Client) *http.Client {
	return &http.Client{Jar: cl.Jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func TestSubmitLinkResolvesOwnUnit(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseTo(t, "共通リンクの照会", "b", "c")
	if _, err := f.store.AddWatcher(id, f.user["w"], f.user["a"]); err != nil {
		t.Fatal(err)
	}
	submit := fmt.Sprintf("/cases/%d/submit", id)
	detail := fmt.Sprintf("/cases/%d", id)

	// Each assignee unit lands on its own row, never the other's,
	// and a query cannot smuggle proxy entry in.
	for who, want := range map[string]string{
		"b": answerPath(id, rec["b"].ID),
		"c": answerPath(id, rec["c"].ID),
		// The consolidating unit's work is the whole case, and a
		// watcher only reads: both get the case page.
		"a": detail,
		"w": detail,
	} {
		code, loc, _ := doNoRedirect(t, noRedirectAs(f.cl[who]), http.MethodGet, f.base+submit, nil)
		if code != http.StatusSeeOther || loc != want {
			t.Errorf("%s: %d %q, want 303 %q", who, code, loc, want)
		}
	}
	for who, want := range map[string]string{"b": answerPath(id, rec["b"].ID), "a": detail} {
		code, loc, _ := doNoRedirect(t, noRedirectAs(f.cl[who]), http.MethodGet, f.base+submit+"?proxy=1", nil)
		if code != http.StatusSeeOther || loc != want {
			t.Errorf("%s ?proxy=1: %d %q, want 303 %q", who, code, loc, want)
		}
	}

	// A viewer in an assignee unit gets the case page, as on the
	// dashboard, not a form they cannot submit.
	hash, _ := auth.HashPassword(testPassword)
	if _, err := f.store.CreateUser(f.org["b"], "閲覧者", "viewer@x.jp", model.RoleViewer, hash, false); err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	viewer := &http.Client{Jar: jar}
	_, body := get(t, viewer, f.base+"/login")
	resp, err := viewer.PostForm(f.base+"/login", url.Values{
		"login_id": {"viewer@x.jp"}, "password": {testPassword},
		"csrf_token": {csrfFieldRe.FindStringSubmatch(body)[1]}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if code, loc, _ := doNoRedirect(t, noRedirectAs(viewer), http.MethodGet, f.base+submit, nil); code != http.StatusSeeOther || loc != detail {
		t.Errorf("viewer assignee: %d %q, want 303 %q", code, loc, detail)
	}

	// Invisible and nonexistent: same status, same words, and the
	// case does not leak through either.
	codeInv, _, bodyInv := doNoRedirect(t, noRedirectAs(f.cl["d"]), http.MethodGet, f.base+submit, nil)
	codeNone, _, bodyNone := doNoRedirect(t, noRedirectAs(f.cl["d"]), http.MethodGet, f.base+"/cases/999999/submit", nil)
	if codeInv != http.StatusNotFound || codeNone != http.StatusNotFound ||
		!strings.Contains(bodyInv, "案件が見つかりません") || bodyInv != bodyNone ||
		strings.Contains(bodyInv, "共通リンクの照会") {
		t.Errorf("invisible %d / nonexistent %d, bodies equal: %v", codeInv, codeNone, bodyInv == bodyNone)
	}

	// The consolidating unit assigned to itself still gets its own
	// screen from the submission link.
	ownID, ownRec := f.caseTo(t, "自部署も担当の照会", "a", "b")
	if code, loc, _ := doNoRedirect(t, noRedirectAs(f.cl["a"]), http.MethodGet,
		fmt.Sprintf("%s/cases/%d/submit", f.base, ownID), nil); code != http.StatusSeeOther || loc != answerPath(ownID, ownRec["a"].ID) {
		t.Errorf("consolidator-assignee: %d %q", code, loc)
	}

	// A closed window is explained on the unit's own screen, with
	// its own record, so the link still lands there.
	if err := f.store.UpdateCaseStatus(id, model.CaseClosed); err != nil {
		t.Fatal(err)
	}
	if code, loc, _ := doNoRedirect(t, noRedirectAs(f.cl["b"]), http.MethodGet, f.base+submit, nil); code != http.StatusSeeOther || loc != answerPath(id, rec["b"].ID) {
		t.Errorf("closed case assignee: %d %q", code, loc)
	}
}

func TestSubmitLinkLegacyOutgoing(t *testing.T) {
	f := newExcFixture(t)
	id, err := insertLegacyOutgoingCase(f.store, store.NewCase{
		Title: "旧い市調査", SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"],
		OwnerUserID: f.user["a"], Status: model.CaseSent, Deadline: "2027-03-01",
		ResponseMethod: model.ResponseFile, RecipientOrg: []int64{f.org["x"]}})
	if err != nil {
		t.Fatal(err)
	}
	submit := fmt.Sprintf("%s/cases/%d/submit", f.base, id)
	detail := fmt.Sprintf("/cases/%d", id)

	// The owner gets the case page: this link never picks an
	// external row, and proxy recording stays explicit there.
	if code, loc, _ := doNoRedirect(t, noRedirectAs(f.cl["a"]), http.MethodGet, submit, nil); code != http.StatusSeeOther || loc != detail {
		t.Errorf("legacy owner: %d %q, want 303 %q", code, loc, detail)
	}
	// An internal user who cannot see it gets the plain 404; one
	// who watches it gets the case page, with no recipient URL.
	if code, _, body := doNoRedirect(t, noRedirectAs(f.cl["b"]), http.MethodGet, submit, nil); code != http.StatusNotFound || strings.Contains(body, "旧い市調査") {
		t.Errorf("legacy invisible: %d", code)
	}
	if _, err := f.store.AddWatcher(id, f.user["b"], f.user["a"]); err != nil {
		t.Fatal(err)
	}
	if code, loc, _ := doNoRedirect(t, noRedirectAs(f.cl["b"]), http.MethodGet, submit, nil); code != http.StatusSeeOther || loc != detail || strings.Contains(loc, "recipients") {
		t.Errorf("legacy watcher: %d %q", code, loc)
	}
}

func TestSubmitLinkThroughLogin(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseTo(t, "ログイン越しの照会", "b")
	submit := fmt.Sprintf("/cases/%d/submit", id)

	if got := safeReturnTo(submit); got != submit {
		t.Errorf("safeReturnTo(%q) = %q", submit, got)
	}
	for _, bad := range []string{submit + "/extra", "/cases/abc/submit", "//evil.example" + submit} {
		if got := safeReturnTo(bad); got != "" {
			t.Errorf("safeReturnTo(%q) = %q, want rejected", bad, got)
		}
	}

	client := noRedirectClient(t)
	code, loc, _ := doNoRedirect(t, client, http.MethodGet, f.base+submit, nil)
	if code != http.StatusSeeOther || loc != "/login?next="+url.QueryEscape(submit) {
		t.Fatalf("unauthenticated submit link = %d %q", code, loc)
	}
	_, _, body := doNoRedirect(t, client, http.MethodGet, f.base+loc, nil)
	if !strings.Contains(body, `name="next" value="`+submit+`"`) {
		t.Fatal("login form does not carry the submit link")
	}
	code, loc, _ = doNoRedirect(t, client, http.MethodPost, f.base+"/login", url.Values{
		"login_id": {"b@x.jp"}, "password": {testPassword},
		"csrf_token": {csrfFrom(t, body)}, "next": {submit},
	})
	if code != http.StatusSeeOther || loc != submit {
		t.Fatalf("login landed on %d %q, want the submit link", code, loc)
	}
	// And the link itself then resolves to the unit's own screen.
	if code, loc, _ = doNoRedirect(t, client, http.MethodGet, f.base+loc, nil); code != http.StatusSeeOther || loc != answerPath(id, rec["b"].ID) {
		t.Errorf("after login: %d %q, want own answer screen", code, loc)
	}
}

func TestHandoffTextsCarrySubmitLink(t *testing.T) {
	recipients := []model.Recipient{
		{ID: 31, OrgName: "営業課", OrgKind: model.OrgKindInternal, Status: model.RecipientSent, AssignedUserName: "SECRET-ASSIGNEE"},
		{ID: 32, OrgName: "経理課", OrgKind: model.OrgKindInternal, Status: model.RecipientDrafting},
	}
	file := model.Case{ID: 7, Kind: model.CaseKindInternal, Direction: model.DirectionOutgoing,
		Title: "実績の照会", Status: model.CaseSent, Deadline: "2027-01-31",
		ResponseMethod: model.ResponseFile, FileHandoff: model.FileHandoffReference}

	// The operator's public URL wins over Host and every forwarded
	// header, for the submit link exactly as for the case page.
	r := httptest.NewRequest("GET", "http://internal-host:8080/cases/7", nil)
	r.Header.Set("X-Forwarded-Host", "evil.example")
	r.Header.Set("X-Forwarded-Proto", "https")
	srv := &Server{deployment: Deployment{PublicURL: "https://shokai.example.jp"}}
	h := buildHandoffTexts(file, recipients, srv.caseURL(r, 7))
	for name, text := range map[string]string{"announcement": h.Announcement, "reminder": h.Reminder} {
		for _, want := range []string{
			"■提出記録はこちら\nhttps://shokai.example.jp/cases/7/submit\n",
			"先に既存の経路で提出し、その後に開いて記録してください",
			"案件ページ：https://shokai.example.jp/cases/7（様式・原本・詳細はこちら）",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s missing %q:\n%s", name, want, text)
			}
		}
		if strings.Index(text, "/cases/7/submit") > strings.Index(text, "案件ページ：") {
			t.Errorf("%s: submit link is not ahead of the case page:\n%s", name, text)
		}
		for _, absent := range []string{"evil", "internal-host", "/recipients/", "SECRET-ASSIGNEE"} {
			if strings.Contains(text, absent) {
				t.Errorf("%s leaks %q:\n%s", name, absent, text)
			}
		}
	}

	// No public URL and a host that does not parse back to itself:
	// both links fall back to the relative path.
	r = httptest.NewRequest("GET", "/cases/7", nil)
	r.Host = "user@evil.example.jp"
	h = buildHandoffTexts(file, recipients, (&Server{}).caseURL(r, 7))
	if !strings.Contains(h.Announcement, "\n/cases/7/submit\n") ||
		!strings.Contains(h.Reminder, "\n/cases/7/submit\n") ||
		strings.Contains(h.Announcement+h.Reminder, "evil") {
		t.Errorf("relative fallback:\n%s\n---\n%s", h.Announcement, h.Reminder)
	}

	// A form case goes straight to the input screen; there is no
	// existing route to use first.
	form := file
	form.ResponseMethod, form.FileHandoff = model.ResponseForm, ""
	h = buildHandoffTexts(form, recipients, "http://intranet/cases/7")
	for name, text := range map[string]string{"announcement": h.Announcement, "reminder": h.Reminder} {
		if !strings.Contains(text, "■回答入力はこちら\nhttp://intranet/cases/7/submit\n") ||
			!strings.Contains(text, "自部署の入力画面が直接開きます") ||
			strings.Contains(text, "先に既存の経路") {
			t.Errorf("form %s:\n%s", name, text)
		}
	}

	// The upload exception says both halves: record what went by an
	// existing route, place only what has no route.
	upload := file
	upload.FileHandoff = model.FileHandoffUpload
	h = buildHandoffTexts(upload, recipients, "/cases/7")
	if !strings.Contains(h.Announcement, "■提出・提出記録はこちら\n/cases/7/submit\n") ||
		!strings.Contains(h.Announcement, "既存の経路で提出した分は、提出後に開いて記録してください。経路がない分は、この画面へ置いてください") ||
		!strings.Contains(h.Reminder, "/cases/7/submit") {
		t.Errorf("upload exception:\n%s\n---\n%s", h.Announcement, h.Reminder)
	}

	// External origin: same internal link, final submission still
	// the consolidating unit's existing route.
	incoming := file
	incoming.Kind, incoming.Direction, incoming.Status = model.CaseKindExternalIncoming, model.DirectionIncoming, model.CaseInProgress
	incoming.InternalDeadline, incoming.SenderOrgName = "2027-01-20", "監査法人"
	h = buildHandoffTexts(incoming, recipients, "/cases/7")
	if !strings.Contains(h.Announcement, "\n/cases/7/submit\n") ||
		!strings.Contains(h.Announcement, "内部期限までに対応してください") ||
		!strings.Contains(h.Announcement, "外部への最終提出は取りまとめ部署が既存の経路で行います") ||
		!strings.Contains(h.Reminder, "\n/cases/7/submit\n") {
		t.Errorf("external incoming:\n%s\n---\n%s", h.Announcement, h.Reminder)
	}

	// Nothing is asked of anyone once the case is over: no link, no
	// instruction, no reminder. A draft keeps the link it will be
	// sent with, under its do-not-send-yet warning.
	for _, over := range []model.Case{
		func() model.Case { c := file; c.Status = model.CaseClosed; return c }(),
		func() model.Case { c := file; c.Status = model.CaseCancelled; return c }(),
		func() model.Case { c := file; c.ArchivedAt = time.Now(); return c }(),
	} {
		h = buildHandoffTexts(over, recipients, "/cases/7")
		if strings.Contains(h.Announcement, "/submit") || strings.Contains(h.Announcement, "対応してください") || h.Reminder != "" {
			t.Errorf("finished case still asks:\n%s / %q", h.Announcement, h.Reminder)
		}
	}
	draft := file
	draft.Status = model.CaseDraft
	h = buildHandoffTexts(draft, recipients, "/cases/7")
	if !strings.Contains(h.Announcement, "まだ下書き") || !strings.Contains(h.Announcement, "\n/cases/7/submit\n") {
		t.Errorf("draft:\n%s", h.Announcement)
	}
}
