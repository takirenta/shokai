package store

import (
	"testing"

	"shokai/internal/model"
)

// The remembered route: precedence, and the attribution rules that
// keep one unit's (or one registrar's) habit out of another's form.

type routeWorld struct {
	st   *Store
	org  map[string]int64
	user map[string]model.User
}

func newRouteWorld(t *testing.T) *routeWorld {
	t.Helper()
	w := &routeWorld{st: newTestStore(t), org: map[string]int64{}, user: map[string]model.User{}}
	for _, k := range []string{"a", "b", "c"} {
		id, err := w.st.CreateOrganization("組織"+k, k)
		if err != nil {
			t.Fatal(err)
		}
		w.org[k] = id
	}
	for _, u := range []struct{ key, org string }{{"a", "a"}, {"a2", "a"}, {"b", "b"}, {"b2", "b"}, {"c", "c"}} {
		id, err := w.st.CreateUser(w.org[u.org], "担当"+u.key, u.key+"@x.jp", model.RoleStaff, "x", false)
		if err != nil {
			t.Fatal(err)
		}
		w.user[u.key] = model.User{ID: id, OrgID: w.org[u.org]}
	}
	return w
}

func (w *routeWorld) caseTo(t *testing.T, owner, title, recip string) (model.Case, model.Recipient) {
	t.Helper()
	id, err := w.st.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: title,
		SenderOrgID: w.org[owner], OwnerOrgID: w.org[owner], OwnerUserID: w.user[owner].ID,
		Deadline: "2027-12-31", Status: model.CaseSent, ResponseMethod: model.ResponseFile,
		RecipientOrg: []int64{w.org[recip]}})
	if err != nil {
		t.Fatal(err)
	}
	return w.load(t, id, recip)
}

func (w *routeWorld) load(t *testing.T, caseID int64, recip string) (model.Case, model.Recipient) {
	t.Helper()
	c, err := w.st.GetCase(caseID)
	if err != nil {
		t.Fatal(err)
	}
	recs, _ := w.st.ListRecipients(caseID)
	for _, r := range recs {
		if r.OrgID == w.org[recip] {
			return c, r
		}
	}
	t.Fatalf("no recipient %s on case %d", recip, caseID)
	return c, model.Recipient{}
}

func (w *routeWorld) submit(t *testing.T, rec model.Recipient, who string, proxy bool, routes ...string) {
	t.Helper()
	var links []model.SubmissionLink
	for i, route := range routes {
		links = append(links, model.SubmissionLink{ExternalFileReference: model.ExternalFileReference{
			Route: route, DocumentNumber: route + "-doc-" + string(rune('1'+i)),
			SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}})
	}
	if _, err := w.st.CreateSubmission(rec.ID, w.user[who].ID, "", proxy, nil, links); err != nil {
		t.Fatal(err)
	}
}

func (w *routeWorld) want(t *testing.T, what string, c model.Case, rec model.Recipient, who string, proxy bool, route, source string) {
	t.Helper()
	got, err := w.st.RememberedSubmissionRoute(c, rec, w.user[who], proxy)
	if err != nil {
		t.Fatal(err)
	}
	if got.Route != route || got.Source != source {
		t.Errorf("%s: got %+v, want %s/%s", what, got, route, source)
	}
}

func TestRememberedRoutePrecedence(t *testing.T) {
	w := newRouteWorld(t)
	target, trec := w.caseTo(t, "a", "対象", "b")
	w.want(t, "no history", target, trec, "b", false, "", "")

	_, r1 := w.caseTo(t, "a", "一", "b")
	w.submit(t, r1, "b2", false, model.ReferenceEmail)
	w.want(t, "unit recent", target, trec, "b", false, model.ReferenceEmail, "unit_recent")

	_, r2 := w.caseTo(t, "a", "二", "b")
	w.submit(t, r2, "b", false, model.ReferenceApprovalSystem)
	_, r3 := w.caseTo(t, "a", "三", "b")
	w.submit(t, r3, "b2", false, model.ReferenceNationalSystem)
	w.want(t, "person beats newer unit", target, trec, "b", false, model.ReferenceApprovalSystem, "person_recent")

	// Previous edition beats the person, the row itself beats both,
	// and a latest version that mixed routes says nothing.
	prev, prec := w.caseTo(t, "a", "2026年度 月例", "b")
	w.submit(t, prec, "b2", false, model.ReferenceSharedFolder)
	nextID, err := w.st.CreateNextEdition(prev.ID, w.user["a"].ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.st.IssueCase(nextID); err != nil {
		t.Fatal(err)
	}
	next, nrec := w.load(t, nextID, "b")
	w.want(t, "previous edition", next, nrec, "b", false, model.ReferenceSharedFolder, "previous_edition")
	w.submit(t, nrec, "b2", false, model.ReferenceOther)
	w.want(t, "current row", next, nrec, "b", false, model.ReferenceOther, "current_row")
	w.submit(t, nrec, "b2", false, model.ReferenceEmail, model.ReferenceApprovalSystem)
	w.want(t, "mixed latest skipped", next, nrec, "b", false, model.ReferenceSharedFolder, "previous_edition")

	// Series: the previous edition never submitted, an earlier one did.
	e1, e1rec := w.caseTo(t, "a", "2025年度 年例", "b")
	w.submit(t, e1rec, "b2", false, model.ReferenceNationalSystem)
	e2ID, err := w.st.CreateNextEdition(e1.ID, w.user["a"].ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.st.IssueCase(e2ID)
	e3ID, err := w.st.CreateNextEdition(e2ID, w.user["a"].ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.st.IssueCase(e3ID)
	e3, e3rec := w.load(t, e3ID, "b")
	w.want(t, "series", e3, e3rec, "b", false, model.ReferenceNationalSystem, "series")

	// An accident-hidden reference contributes nothing.
	_, r4 := w.caseTo(t, "a", "四", "b")
	w.submit(t, r4, "b", false, model.ReferenceOther)
	if _, err := w.st.db.Exec(`UPDATE submission_links SET hidden_at='2026-12-11T00:00:00Z'
		WHERE submission_id IN (SELECT id FROM submissions WHERE case_recipient_id=?)`, r4.ID); err != nil {
		t.Fatal(err)
	}
	w.want(t, "hidden ignored", target, trec, "b", false, model.ReferenceApprovalSystem, "person_recent")
}

func TestRememberedRouteAttribution(t *testing.T) {
	w := newRouteWorld(t)
	// b submits directly; a's registrar has a habit of their own;
	// c proxy-registers b in c's case. None of that may default a's
	// proxy form for b.
	_, r1 := w.caseTo(t, "a", "直接", "b")
	w.submit(t, r1, "b", false, model.ReferenceApprovalSystem)
	_, rOwn := w.caseTo(t, "c", "登録者自身", "a")
	w.submit(t, rOwn, "a", false, model.ReferenceNationalSystem)
	_, rC := w.caseTo(t, "c", "他部署の代理", "b")
	w.submit(t, rC, "c", true, model.ReferenceSharedFolder)

	target, trec := w.caseTo(t, "a", "対象", "b")
	w.want(t, "proxy sees no one else's habit", target, trec, "a", true, "", "")
	w.want(t, "direct ignores proxy rows", target, trec, "b", false, model.ReferenceApprovalSystem, "person_recent")
	w.want(t, "outsider direct", target, trec, "c", false, "", "")
	w.want(t, "non-owner proxy", target, trec, "c", true, "", "")

	// Once a has proxy-registered b, that route — and only that
	// kind — is remembered, for another registrar of a too.
	_, r2 := w.caseTo(t, "a", "代理済み", "b")
	w.submit(t, r2, "a", true, model.ReferenceEmail)
	w.want(t, "proxy person", target, trec, "a", true, model.ReferenceEmail, "person_recent")
	w.want(t, "proxy unit", target, trec, "a2", true, model.ReferenceEmail, "unit_recent")
	w.want(t, "direct still own habit", target, trec, "b", false, model.ReferenceApprovalSystem, "person_recent")
}
