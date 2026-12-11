package web

import (
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"testing"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Regression: the external-incoming edit screen offered external
// organizations as responsible departments while validation
// demanded internal units, so departments could not be added and
// the title and internal deadline could not be edited either (any
// save failed validation). All three kinds are pinned here: the
// candidates offered are exactly what ValidateCaseParties accepts.

var recipientCheckboxRe = regexp.MustCompile(`name="recipient_org_id" value="([0-9]+)"`)

func recipientCandidates(body string) []int64 {
	var out []int64
	for _, m := range recipientCheckboxRe.FindAllStringSubmatch(body, -1) {
		id, _ := strconv.ParseInt(m[1], 10, 64)
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func sameIDs(got []int64, want ...int64) bool {
	sort.Slice(want, func(i, j int) bool { return want[i] < want[j] })
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestCaseEditRecipientCandidatesAllKinds(t *testing.T) {
	f := newWebFixture(t)
	st := f.store
	admin, err := st.GetUserByLoginID(f.adminEmail)
	if err != nil {
		t.Fatal(err)
	}
	responder, err := st.GetUserByLoginID(f.responderEmail)
	if err != nil {
		t.Fatal(err)
	}
	own, unitB := admin.OrgID, responder.OrgID
	orgs, err := st.ListOrganizations()
	if err != nil {
		t.Fatal(err)
	}
	var unitC int64
	for _, o := range orgs {
		if o.ID != own && o.ID != unitB {
			unitC = o.ID
		}
	}
	mkUnit := func(name, code string) int64 {
		id, err := st.CreateOrganization(name, code)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	unitD := mkUnit("新設課", "d")
	retiredOnCase := mkUnit("廃止課（割当済み）", "retired-on-case")
	retiredElsewhere := mkUnit("廃止課（無関係）", "retired-elsewhere")
	mkExt := func(name, code string) int64 {
		id, err := st.CreateOrganizationFull(model.Organization{Name: name, Code: code, Kind: model.OrgKindExternal, Active: true})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	ext1, ext2 := mkExt("外部機関", "ext1"), mkExt("相手先企業", "ext2")
	deactivate := func(id int64) {
		o, err := st.GetOrganization(id)
		if err != nil {
			t.Fatal(err)
		}
		o.Active = false
		if err := st.UpdateOrganizationFull(o); err != nil {
			t.Fatal(err)
		}
	}

	mkCase := func(nc store.NewCase) int64 {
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
	internal := mkCase(store.NewCase{Kind: model.CaseKindInternal, Title: "組織内",
		SenderOrgID: own, OwnerOrgID: own, Status: model.CaseDraft, RecipientOrg: []int64{unitB}})
	incoming := mkCase(store.NewCase{Kind: model.CaseKindExternalIncoming, Title: "外部からの照会",
		SenderOrgID: ext1, OwnerOrgID: own, Status: model.CaseInProgress,
		Deadline: "2027-02-01", InternalDeadline: "2027-01-20",
		RecipientOrg: []int64{unitB, retiredOnCase}})
	outgoing := mkCase(store.NewCase{Kind: model.CaseKindExternalOutgoing, Title: "外部への記録",
		SenderOrgID: own, OwnerOrgID: own, Status: model.CaseDraft, RecipientOrg: []int64{ext1}})
	deactivate(retiredOnCase)
	deactivate(retiredElsewhere)

	client := f.login(t, f.adminEmail)
	editPage := func(id int64) string {
		status, body := get(t, client, f.base+"/cases/"+itoa(id)+"/edit")
		if status != http.StatusOK {
			t.Fatalf("GET edit %d = %d", id, status)
		}
		return body
	}
	// Internal: internal units, sender excluded, unrelated retired
	// unit absent.
	if got := recipientCandidates(editPage(internal)); !sameIDs(got, unitB, unitC, unitD) {
		t.Errorf("internal candidates = %v, want internal units without the sender", got)
	}
	// Incoming: internal units including the consolidating unit and
	// the retired unit already on the case; no external rows.
	incomingBody := editPage(incoming)
	if got := recipientCandidates(incomingBody); !sameIDs(got, own, unitB, unitC, unitD, retiredOnCase) {
		t.Errorf("incoming candidates = %v, want internal units incl. consolidating and existing retired", got)
	}
	// External outgoing: external organizations only.
	if got := recipientCandidates(editPage(outgoing)); !sameIDs(got, ext1, ext2) {
		t.Errorf("external outgoing candidates = %v, want the external organizations", got)
	}

	post := func(id int64, form url.Values) int {
		form.Set("csrf_token", csrfFrom(t, editPage(id)))
		form.Set("response_method", "file")
		freshScreenTokens(st, "/cases/"+itoa(id)+"/edit", form)
		resp, err := client.PostForm(f.base+"/cases/"+itoa(id)+"/edit", form)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.ReadAll(resp.Body)
		return resp.StatusCode
	}
	ids := func(list ...int64) []string {
		out := make([]string, len(list))
		for i, id := range list {
			out[i] = itoa(id)
		}
		return out
	}

	// The save that used to be impossible: retitle the incoming
	// case, move its internal deadline, add the consolidating unit
	// and another department, keep the retired one.
	if status := post(incoming, url.Values{
		"title": {"外部からの照会（訂正）"}, "deadline": {"2027-02-01"},
		"internal_deadline": {"2027-01-25"},
		"recipient_org_id":  ids(own, unitB, unitD, retiredOnCase),
	}); status != http.StatusOK {
		t.Fatalf("incoming edit POST = %d, want the case page after redirect", status)
	}
	c, err := st.GetCase(incoming)
	if err != nil {
		t.Fatal(err)
	}
	if c.Title != "外部からの照会（訂正）" || c.InternalDeadline != "2027-01-25" {
		t.Errorf("incoming after edit = %q, internal deadline %q", c.Title, c.InternalDeadline)
	}
	recs, _ := st.ListRecipients(incoming)
	var recOrgs []int64
	for _, r := range recs {
		recOrgs = append(recOrgs, r.OrgID)
	}
	sort.Slice(recOrgs, func(i, j int) bool { return recOrgs[i] < recOrgs[j] })
	if !sameIDs(recOrgs, own, unitB, unitD, retiredOnCase) {
		t.Errorf("incoming recipients after edit = %v", recOrgs)
	}

	// The other two kinds save through the same screen.
	if status := post(internal, url.Values{
		"title": {"組織内（訂正）"}, "recipient_org_id": ids(unitB, unitC),
	}); status != http.StatusOK {
		t.Errorf("internal edit POST = %d", status)
	}
	if status := post(outgoing, url.Values{
		"title": {"外部への記録（訂正）"}, "recipient_org_id": ids(ext1, ext2),
	}); status != http.StatusOK {
		t.Errorf("external outgoing edit POST = %d", status)
	}

	// Validation still refuses the wrong shape, hand-posted.
	for name, bad := range map[string]struct {
		id   int64
		form url.Values
	}{
		"incoming with an external department": {incoming, url.Values{
			"title": {"x"}, "deadline": {"2027-02-01"}, "recipient_org_id": ids(unitB, ext2)}},
		"internal with the sender": {internal, url.Values{
			"title": {"x"}, "recipient_org_id": ids(own, unitB)}},
		"internal with an external org": {internal, url.Values{
			"title": {"x"}, "recipient_org_id": ids(ext1)}},
		"external outgoing with a unit": {outgoing, url.Values{
			"title": {"x"}, "recipient_org_id": ids(unitB)}},
		"newly adding a retired unit": {internal, url.Values{
			"title": {"x"}, "recipient_org_id": ids(unitB, retiredElsewhere)}},
		"no recipients at all": {incoming, url.Values{
			"title": {"x"}, "deadline": {"2027-02-01"}}},
	} {
		if status := post(bad.id, bad.form); status != http.StatusBadRequest {
			t.Errorf("%s: POST = %d, want 400", name, status)
		}
	}
}
