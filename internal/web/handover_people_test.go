package web

import (
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Handover handler tests. They call the handlers directly (with
// SetPathValue and an authenticated context) because the routes are
// registered in server.go by the round that owns that file; the
// authority, visibility and history rules under test are the
// handlers' own. The handover template is likewise registered here
// only when server.go has not done it yet.

type hoWeb struct {
	srv                           *Server
	st                            *store.Store
	a, b, c, ext                  int64
	aAdmin, a1, a2, aViewer       model.User
	bAdmin, b1, b2, c1            model.User
	caseAB, closed, draftPeriodic int64
	hidden, externalOut           int64
	recB, recC, recExt            int64
}

func hoWebOrg(t *testing.T, st *store.Store, name, code string) int64 {
	t.Helper()
	id, err := st.CreateOrganization(name, code)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func hoWebUser(t *testing.T, st *store.Store, org int64, name, email, role string) model.User {
	t.Helper()
	id, err := st.CreateUser(org, name, email, role, "x", false)
	if err != nil {
		t.Fatal(err)
	}
	u, err := st.GetUser(id)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func newHOWeb(t *testing.T) hoWeb {
	t.Helper()
	t.Setenv("SHOKAI_DEV_AUTH", "")
	st, err := store.Open(filepath.Join(t.TempDir(), "handover.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	var f hoWeb
	f.st = st
	f.a = hoWebOrg(t, st, "甲課", "a")
	f.b = hoWebOrg(t, st, "乙課", "b")
	f.c = hoWebOrg(t, st, "丙課", "c")
	f.ext = hoWebOrg(t, st, "外部団体", "ext")
	if _, err := st.DB().Exec(`UPDATE organizations SET kind='external' WHERE id=?`, f.ext); err != nil {
		t.Fatal(err)
	}
	f.aAdmin = hoWebUser(t, st, f.a, "甲 管理", "aadmin@example.jp", model.RoleAdmin)
	f.a1 = hoWebUser(t, st, f.a, "甲 一郎", "a1@example.jp", model.RoleStaff)
	f.a2 = hoWebUser(t, st, f.a, "甲 二郎", "a2@example.jp", model.RoleStaff)
	f.aViewer = hoWebUser(t, st, f.a, "甲 閲覧", "av@example.jp", model.RoleViewer)
	f.bAdmin = hoWebUser(t, st, f.b, "乙 管理", "badmin@example.jp", model.RoleAdmin)
	f.b1 = hoWebUser(t, st, f.b, "乙 一郎", "b1@example.jp", model.RoleStaff)
	f.b2 = hoWebUser(t, st, f.b, "乙 二郎", "b2@example.jp", model.RoleStaff)
	f.c1 = hoWebUser(t, st, f.c, "丙 一郎", "c1@example.jp", model.RoleStaff)

	mk := func(nc store.NewCase) int64 {
		// A legacy external-outgoing fixture is pre-existing data,
		// inserted directly; production creation refuses it.
		create := st.CreateCase
		if nc.Kind == model.CaseKindExternalOutgoing {
			create = func(nc store.NewCase) (int64, error) { return insertLegacyOutgoingCase(st, nc) }
		}
		id, err := create(nc)
		if err != nil {
			t.Fatalf("CreateCase(%s): %v", nc.Title, err)
		}
		return id
	}
	f.caseAB = mk(store.NewCase{Kind: model.CaseKindInternal, Title: "甲から乙丙へ",
		SenderOrgID: f.a, OwnerOrgID: f.a, OwnerUserID: f.a1.ID, Deadline: "2020-01-01",
		Status: model.CaseSent, RecipientOrg: []int64{f.b, f.c}})
	f.draftPeriodic = mk(store.NewCase{Kind: model.CaseKindInternal, Title: "年次下書き",
		SenderOrgID: f.a, OwnerOrgID: f.a, OwnerUserID: f.a1.ID, Deadline: "2999-01-01",
		Status: model.CaseDraft, Cadence: model.CadenceAnnual, RecipientOrg: []int64{f.b}})
	f.closed = mk(store.NewCase{Kind: model.CaseKindInternal, Title: "締切済案件",
		SenderOrgID: f.a, OwnerOrgID: f.a, OwnerUserID: f.a1.ID,
		Status: model.CaseClosed, RecipientOrg: []int64{f.b}})
	f.hidden = mk(store.NewCase{Kind: model.CaseKindInternal, Title: "SECRET-乙丙案件",
		SenderOrgID: f.b, OwnerOrgID: f.b, OwnerUserID: f.b1.ID,
		Status: model.CaseSent, RecipientOrg: []int64{f.c}})
	f.externalOut = mk(store.NewCase{Kind: model.CaseKindExternalOutgoing, Title: "外部への記録",
		SenderOrgID: f.a, OwnerOrgID: f.a, OwnerUserID: f.a1.ID,
		Status: model.CaseSent, RecipientOrg: []int64{f.ext}})
	recOf := func(caseID, orgID int64) int64 {
		recs, _ := st.ListRecipients(caseID)
		for _, r := range recs {
			if r.OrgID == orgID {
				return r.ID
			}
		}
		t.Fatalf("no recipient %d on case %d", orgID, caseID)
		return 0
	}
	f.recB, f.recC, f.recExt = recOf(f.caseAB, f.b), recOf(f.caseAB, f.c), recOf(f.externalOut, f.ext)

	srv, err := New(st)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if srv.tmpl["handover.html"] == nil {
		tmpl, err := template.New("handover.html").Funcs(template.FuncMap{
			"canWork":   func(u model.User) bool { return model.EffectiveRole(u.Role) != model.RoleViewer },
			"roleLabel": model.RoleLabel,
			"caseLabel": func(c model.Case) string { return model.CaseStatusLabel(c.Direction, c.Status) },
		}).ParseFS(templatesFS, "templates/layout.html", "templates/handover.html")
		if err != nil {
			t.Fatalf("parse handover.html: %v", err)
		}
		srv.tmpl["handover.html"] = tmpl
	}
	f.srv = srv
	return f
}

// hoCall invokes one handler as user, with form values and path values.
func hoCall(user model.User, h http.HandlerFunc, method, target string, form url.Values, path map[string]int64) *httptest.ResponseRecorder {
	var r *http.Request
	if form != nil {
		r = httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	for k, v := range path {
		r.SetPathValue(k, strconv.FormatInt(v, 10))
	}
	r = withAuthCtx(r, user, "csrf", "")
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func hoForm(pairs ...string) url.Values {
	v := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		v.Set(pairs[i], pairs[i+1])
	}
	return v
}

func hoID(id int64) string { return strconv.FormatInt(id, 10) }

func hoAuditHas(t *testing.T, st *store.Store, caseID int64, action, substr string) bool {
	t.Helper()
	logs, err := st.ListAuditForCase(caseID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range logs {
		if e.Action == action && strings.Contains(e.Detail, substr) {
			return true
		}
	}
	return false
}

func hoNotified(t *testing.T, st *store.Store, userID, caseID int64) bool {
	t.Helper()
	ns, err := st.ListNotifications(userID, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range ns {
		if n.CaseID == caseID && n.Kind == notifyAssignmentChanged {
			return true
		}
	}
	return false
}

func TestChangeCaseOwnerAuthorityAndHistory(t *testing.T) {
	f := newHOWeb(t)
	post := func(user model.User, caseID int64, owner string) *httptest.ResponseRecorder {
		return hoCall(user, f.srv.changeCaseOwner, "POST", "/cases/x/owner",
			hoForm("owner_user_id", owner), map[string]int64{"id": caseID})
	}
	// Recipient staff, a recipient unit's administrator, and an
	// uninvolved case all look the same: 404. Admin is not global
	// for case work.
	if w := post(f.b1, f.caseAB, hoID(f.a2.ID)); w.Code != 404 {
		t.Errorf("recipient staff = %d, want 404", w.Code)
	}
	if w := post(f.bAdmin, f.caseAB, hoID(f.a2.ID)); w.Code != 404 {
		t.Errorf("other unit's admin = %d, want 404", w.Code)
	}
	if w := post(f.a1, f.hidden, hoID(f.a2.ID)); w.Code != 404 {
		t.Errorf("invisible case = %d, want 404", w.Code)
	}
	if w := post(f.aViewer, f.caseAB, hoID(f.a2.ID)); w.Code != 403 {
		t.Errorf("viewer = %d, want 403", w.Code)
	}
	if w := post(f.a1, f.caseAB, hoID(f.b1.ID)); w.Code != 400 {
		t.Errorf("owner in another unit = %d, want 400", w.Code)
	}
	if w := post(f.a1, f.caseAB, hoID(f.aViewer.ID)); w.Code != 400 {
		t.Errorf("viewer as owner = %d, want 400", w.Code)
	}

	if w := post(f.a1, f.caseAB, hoID(f.a2.ID)); w.Code != 303 {
		t.Fatalf("owner change = %d: %s", w.Code, w.Body)
	}
	if c, _ := f.st.GetCase(f.caseAB); c.OwnerUserID != f.a2.ID {
		t.Fatalf("owner = %d, want a2", c.OwnerUserID)
	}
	if !hoAuditHas(t, f.st, f.caseAB, "case.owner_change", "甲 一郎→甲 二郎") {
		t.Error("no owner-change entry in the case history")
	}
	if !hoNotified(t, f.st, f.a2.ID, f.caseAB) {
		t.Error("new owner not notified")
	}
	// Any stage, and clearing is allowed (flagged in the handover).
	if w := post(f.aAdmin, f.closed, hoID(f.a2.ID)); w.Code != 303 {
		t.Errorf("closed case owner change = %d", w.Code)
	}
	if w := post(f.a2, f.caseAB, "0"); w.Code != 303 {
		t.Errorf("clear owner = %d", w.Code)
	}
	if c, _ := f.st.GetCase(f.caseAB); c.OwnerUserID != 0 {
		t.Errorf("owner after clear = %d", c.OwnerUserID)
	}
}

func TestAssignRecipientOwnUnitAndConsolidating(t *testing.T) {
	f := newHOWeb(t)
	post := func(user model.User, caseID, rid int64, uid string) *httptest.ResponseRecorder {
		return hoCall(user, f.srv.assignRecipient, "POST", "/assign",
			hoForm("assigned_user_id", uid), map[string]int64{"id": caseID, "rid": rid})
	}
	// The recipient unit sets its own row.
	if w := post(f.b1, f.caseAB, f.recB, hoID(f.b2.ID)); w.Code != 303 {
		t.Fatalf("own-unit assign = %d: %s", w.Code, w.Body)
	}
	if rec, _ := f.st.GetRecipient(f.recB); rec.AssignedUserID != f.b2.ID {
		t.Fatalf("assignee = %d, want b2", rec.AssignedUserID)
	}
	if !hoAuditHas(t, f.st, f.caseAB, "recipient.assign", "未指定→乙 二郎") {
		t.Error("no assignee history")
	}
	if !hoNotified(t, f.st, f.b2.ID, f.caseAB) {
		t.Error("new assignee not notified")
	}
	// …but not another recipient's row, and not with another unit's person.
	if w := post(f.b1, f.caseAB, f.recC, hoID(f.c1.ID)); w.Code != 404 {
		t.Errorf("another row = %d, want 404", w.Code)
	}
	if w := post(f.b1, f.caseAB, f.recB, hoID(f.a1.ID)); w.Code != 400 {
		t.Errorf("assignee from another unit = %d, want 400", w.Code)
	}
	// The consolidating unit keeps its ability, including clearing.
	if w := post(f.a1, f.caseAB, f.recB, hoID(f.b1.ID)); w.Code != 303 {
		t.Errorf("consolidating assign = %d", w.Code)
	}
	if w := post(f.bAdmin, f.caseAB, f.recB, "0"); w.Code != 303 {
		t.Errorf("own-unit clear = %d", w.Code)
	}
	// External rows have no assignee; viewers do not write.
	if w := post(f.a1, f.externalOut, f.recExt, hoID(f.a2.ID)); w.Code != 404 {
		t.Errorf("external row = %d, want 404", w.Code)
	}
	if w := post(f.aViewer, f.caseAB, f.recB, hoID(f.b1.ID)); w.Code != 403 {
		t.Errorf("viewer = %d, want 403", w.Code)
	}
}

func TestHandoverPageAndCSVVisibility(t *testing.T) {
	f := newHOWeb(t)
	w := hoCall(f.a1, f.srv.handoverPage, "GET", "/handover", nil, nil)
	if w.Code != 200 {
		t.Fatalf("handover = %d: %s", w.Code, w.Body)
	}
	body := w.Body.String()
	for _, want := range []string{"甲から乙丙へ", "年次下書き", "期限超過", "下書きの定期案件", "担当者の要確認"} {
		if !strings.Contains(body, want) {
			t.Errorf("page misses %q", want)
		}
	}
	if strings.Contains(body, "SECRET") || strings.Contains(body, "締切済案件") {
		t.Error("page leaks an invisible or terminal case")
	}
	// A viewer of the unit may read its lists; a person of another
	// unit holding none of its work is a 404.
	if w := hoCall(f.aViewer, f.srv.handoverPage, "GET", "/handover", nil, nil); w.Code != 200 {
		t.Errorf("viewer page = %d", w.Code)
	}
	if w := hoCall(f.a1, f.srv.handoverPage, "GET", "/handover?user="+hoID(f.c1.ID), nil, nil); w.Code != 404 {
		t.Errorf("unrelated person = %d, want 404", w.Code)
	}
	// 乙's administrator sees 乙's handover, not 甲's cases as owner.
	w = hoCall(f.bAdmin, f.srv.handoverPage, "GET", "/handover?user="+hoID(f.a1.ID), nil, nil)
	if w.Code != 404 {
		t.Errorf("other unit's admin asking for a1 = %d, want 404", w.Code)
	}

	w = hoCall(f.a1, f.srv.handoverCSV, "GET", "/handover/export.csv?user="+hoID(f.a1.ID), nil, nil)
	if w.Code != 200 {
		t.Fatalf("csv = %d", w.Code)
	}
	csvBody := w.Body.Bytes()
	if len(csvBody) < 3 || csvBody[0] != 0xEF || csvBody[1] != 0xBB || csvBody[2] != 0xBF {
		t.Error("CSV has no UTF-8 BOM")
	}
	if !strings.Contains(string(csvBody), "\r\n") {
		t.Error("CSV lines are not CRLF")
	}
	for _, want := range []string{"役割,UID,件名", "甲から乙丙へ", "年次下書き", "取りまとめ担当"} {
		if !strings.Contains(string(csvBody), want) {
			t.Errorf("CSV misses %q", want)
		}
	}
	if strings.Contains(string(csvBody), "SECRET") || strings.Contains(string(csvBody), "締切済案件") {
		t.Error("CSV leaks an invisible or terminal case")
	}
}

func TestBulkTransferConfirmationAndExclusions(t *testing.T) {
	f := newHOWeb(t)
	// a1 owns three open cases for 甲 (sent, draft periodic, external
	// record) and one closed.
	w := hoCall(f.a2, f.srv.handoverPage, "GET",
		"/handover?user="+hoID(f.a1.ID)+"&transfer_to="+hoID(f.a2.ID), nil, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "一括移管の確認") ||
		!strings.Contains(w.Body.String(), "3 件") {
		t.Fatalf("confirmation = %d:\n%s", w.Code, w.Body)
	}
	post := func(user model.User, form url.Values) *httptest.ResponseRecorder {
		return hoCall(user, f.srv.bulkTransferOwner, "POST", "/handover/transfer", form, nil)
	}
	base := func() url.Values {
		return hoForm("from_user_id", hoID(f.a1.ID), "to_user_id", hoID(f.a2.ID),
			"expected", "3", "confirm", "1")
	}
	noConfirm := base()
	noConfirm.Del("confirm")
	if w := post(f.a2, noConfirm); w.Code != 400 {
		t.Errorf("without confirmation = %d, want 400", w.Code)
	}
	stale := base()
	stale.Set("expected", "2")
	if w := post(f.a2, stale); w.Code != 409 {
		t.Errorf("stale count = %d, want 409", w.Code)
	}
	if w := post(f.aViewer, base()); w.Code != 403 {
		t.Errorf("viewer transfer = %d, want 403", w.Code)
	}
	if w := post(f.bAdmin, base()); w.Code != 404 {
		t.Errorf("other unit's admin = %d, want 404", w.Code)
	}
	if c, _ := f.st.GetCase(f.caseAB); c.OwnerUserID != f.a1.ID {
		t.Fatal("a refused transfer moved a case")
	}

	if w := post(f.aAdmin, base()); w.Code != 303 {
		t.Fatalf("transfer = %d: %s", w.Code, w.Body)
	}
	for _, id := range []int64{f.caseAB, f.draftPeriodic, f.externalOut} {
		if c, _ := f.st.GetCase(id); c.OwnerUserID != f.a2.ID {
			t.Errorf("case %d owner = %d, want successor", id, c.OwnerUserID)
		}
		if !hoAuditHas(t, f.st, id, "case.owner_change", "引き継ぎで案件担当者を変更") {
			t.Errorf("case %d has no transfer history", id)
		}
		if !hoNotified(t, f.st, f.a2.ID, id) {
			t.Errorf("successor not notified about case %d", id)
		}
	}
	if c, _ := f.st.GetCase(f.closed); c.OwnerUserID != f.a1.ID {
		t.Error("closed case was bulk-transferred")
	}
}

func TestAdminUnitChangeWatcherDecision(t *testing.T) {
	f := newHOWeb(t)
	for _, id := range []int64{f.caseAB, f.hidden} {
		if _, err := f.st.AddWatcher(id, f.a1.ID, f.aAdmin.ID); err != nil {
			t.Fatal(err)
		}
	}
	w := hoCall(f.aAdmin, f.srv.adminEditUserForm, "GET", "/admin/users/x/edit", nil,
		map[string]int64{"id": f.a1.ID})
	if w.Code != 200 {
		t.Fatalf("edit form = %d: %s", w.Code, w.Body)
	}
	body := w.Body.String()
	if !strings.Contains(body, "甲から乙丙へ") || !strings.Contains(body, "閲覧できない案件が 1 件") {
		t.Errorf("inventory incomplete:\n%s", body)
	}
	if strings.Contains(body, "SECRET") {
		t.Error("inventory names a case the administrator cannot read")
	}

	post := func(org int64, action string) *httptest.ResponseRecorder {
		form := hoForm("org_id", hoID(org), "name", f.a1.Name, "email", f.a1.Email, "role", model.RoleStaff)
		if action != "" {
			form.Set("watcher_action", action)
		}
		return hoCall(f.aAdmin, f.srv.adminUpdateUser, "POST", "/admin/users/x", form,
			map[string]int64{"id": f.a1.ID})
	}
	// No silent trap: a unit change without a decision does not save.
	w = post(f.b, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "維持するか外すか") {
		t.Fatalf("undecided unit change = %d:\n%s", w.Code, w.Body)
	}
	if u, _ := f.st.GetUser(f.a1.ID); u.OrgID != f.a {
		t.Fatal("undecided unit change saved anyway")
	}
	// Keep is explicit and keeps.
	if w := post(f.b, "keep"); w.Code != 303 {
		t.Fatalf("keep = %d: %s", w.Code, w.Body)
	}
	if watchers, _ := f.st.ListWatchers(f.hidden); len(watchers) != 1 {
		t.Fatal("keep dropped a watcher")
	}
	// Remove drops every registration, with case history.
	if w := post(f.c, "remove"); w.Code != 303 {
		t.Fatalf("remove = %d: %s", w.Code, w.Body)
	}
	for _, id := range []int64{f.caseAB, f.hidden} {
		if watchers, _ := f.st.ListWatchers(id); len(watchers) != 0 {
			t.Errorf("case %d watcher survived", id)
		}
		if !hoAuditHas(t, f.st, id, "case.watcher_remove", "所属変更に伴い") {
			t.Errorf("case %d has no watcher-removal history", id)
		}
	}
	// A name-only edit needs no watcher decision.
	form := hoForm("org_id", hoID(f.c), "name", "甲 一郎改", "email", f.a1.Email, "role", model.RoleStaff)
	if w := hoCall(f.aAdmin, f.srv.adminUpdateUser, "POST", "/admin/users/x", form,
		map[string]int64{"id": f.a1.ID}); w.Code != 303 {
		t.Errorf("name-only edit = %d: %s", w.Code, w.Body)
	}
}

func TestCaseDetailOwnerAndOwnRowForms(t *testing.T) {
	f := newHOWeb(t)
	// The consolidating unit gets the owner form at any stage.
	w := hoCall(f.a1, f.srv.caseDetail, "GET", "/cases/x", nil, map[string]int64{"id": f.closed})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "案件担当者の変更") {
		t.Errorf("closed case detail has no owner form (%d)", w.Code)
	}
	// A recipient gets an assignee form for its own row only: one
	// assign form, and no owner form.
	w = hoCall(f.b1, f.srv.caseDetail, "GET", "/cases/x", nil, map[string]int64{"id": f.caseAB})
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("recipient detail = %d", w.Code)
	}
	if n := strings.Count(body, "/assign\""); n != 1 {
		t.Errorf("recipient sees %d assign forms, want its own row only", n)
	}
	if strings.Contains(body, "案件担当者の変更") {
		t.Error("recipient sees the owner form")
	}
}
