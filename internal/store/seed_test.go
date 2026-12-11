package store

import (
	"strings"
	"testing"

	"shokai/internal/auth"
	"shokai/internal/model"
)

func seedCaseByTitle(t *testing.T, cases []model.Case, part string) model.Case {
	t.Helper()
	for _, c := range cases {
		if strings.Contains(c.Title, part) {
			return c
		}
	}
	t.Fatalf("no seeded case title contains %q (cases: %v)", part, cases)
	return model.Case{}
}

func seedRecipient(t *testing.T, st *Store, caseID, orgID int64) model.Recipient {
	t.Helper()
	recs, err := st.ListRecipients(caseID)
	if err != nil {
		t.Fatalf("ListRecipients: %v", err)
	}
	for _, r := range recs {
		if r.OrgID == orgID {
			return r
		}
	}
	t.Fatalf("org %d is not a recipient of case %d", orgID, caseID)
	return model.Recipient{}
}

func TestSeedCompany(t *testing.T) {
	st := newTestStore(t)
	inserted, err := st.SeedDemo(DemoCompany)
	if err != nil || !inserted {
		t.Fatalf("SeedDemo(company) = %v, %v", inserted, err)
	}

	orgs := map[string]model.Organization{}
	all, err := st.ListOrganizations()
	if err != nil {
		t.Fatalf("ListOrganizations: %v", err)
	}
	for _, o := range all {
		orgs[o.Code] = o
	}
	for _, code := range []string{"demo-company", "hq", "planning", "accounting", "it", "east", "west", "factory"} {
		if o, ok := orgs[code]; !ok || o.Kind != model.OrgKindInternal {
			t.Errorf("internal unit %s = %+v, %v", code, o, ok)
		}
	}
	for _, code := range []string{"auditor", "customer"} {
		if o, ok := orgs[code]; !ok || o.Kind != model.OrgKindExternal || !strings.Contains(o.Name, "デモ") {
			t.Errorf("external record %s = %+v, %v", code, o, ok)
		}
	}
	if got := orgs["planning"].DisplayName(); got != "デモ製造株式会社／本社／経営企画部" {
		t.Errorf("planning path = %q", got)
	}

	users, err := st.ListUsers()
	if err != nil {
		t.Fatalf("ListUsers: %v", err)
	}
	if len(users) != 6 {
		t.Fatalf("company demo users = %d, want 6", len(users))
	}
	for _, u := range users {
		if !strings.HasSuffix(u.Email, "@example.com") {
			t.Errorf("demo login %q is not on example.com", u.Email)
		}
		for _, code := range []string{"auditor", "customer"} {
			if u.OrgID == orgs[code].ID {
				t.Errorf("external %s holds an account (%s); external bodies never log in", code, u.Email)
			}
		}
	}
	owner, err := st.GetUserByLoginID("planning@example.com")
	if err != nil {
		t.Fatalf("planning user: %v", err)
	}
	if owner.Role != model.RoleAdmin || owner.OrgID != orgs["planning"].ID {
		t.Errorf("planning user = %+v", owner)
	}
	if ok, err := auth.VerifyPassword(SeedPassword, owner.PasswordHash); err != nil || !ok {
		t.Errorf("SeedPassword does not verify for the company demo: %v, %v", ok, err)
	}

	// The head-office owner sees and manages every main case.
	cases, err := st.ListCases("", owner.OrgID, owner.ID)
	if err != nil {
		t.Fatalf("ListCases(owner): %v", err)
	}
	if len(cases) != 6 {
		t.Fatalf("owner sees %d cases, want 6", len(cases))
	}
	for _, c := range cases {
		if c.OwnerOrgID != orgs["planning"].ID || c.OwnerUserID != owner.ID {
			t.Errorf("case %q owner org/user = %d/%d", c.Title, c.OwnerOrgID, c.OwnerUserID)
		}
		recs, err := st.ListRecipients(c.ID)
		if err != nil {
			t.Fatalf("ListRecipients(%q): %v", c.Title, err)
		}
		var ids []int64
		for _, r := range recs {
			ids = append(ids, r.OrgID)
		}
		if err := st.ValidateCaseParties(c.Kind, c.SenderOrgID, c.OwnerOrgID, ids, nil); err != nil {
			t.Errorf("case %q is not a valid Phase 1 shape: %v", c.Title, err)
		}
	}

	// Annual periodic collection: external template, approval and
	// shared-folder references, one site still missing.
	security := seedCaseByTitle(t, cases, "情報セキュリティ点検")
	if security.Kind != model.CaseKindInternal || security.ResponseMethod != model.ResponseFile || security.FileHandoff != model.FileHandoffReference || !security.IsPeriodic {
		t.Errorf("security case = kind %s method %s periodic %v", security.Kind, security.ResponseMethod, security.IsPeriodic)
	}
	if atts, _ := st.ListAttachments(security.ID); len(atts) != 1 || !strings.Contains(atts[0].FileName, "様式") {
		t.Errorf("security template attachments = %+v", atts)
	}
	subs, err := st.ListSubmissionsForCase(security.ID)
	if err != nil {
		t.Fatalf("ListSubmissionsForCase: %v", err)
	}
	byRecipient := map[int64]model.Submission{}
	for _, s := range subs {
		byRecipient[s.CaseRecipientID] = s
	}
	east := seedRecipient(t, st, security.ID, orgs["east"].ID)
	if east.Status != model.RecipientAnswered || len(byRecipient[east.ID].Files) != 0 || len(byRecipient[east.ID].Links) != 1 || byRecipient[east.ID].Links[0].Route != model.ReferenceApprovalSystem || byRecipient[east.ID].Links[0].SHA256 == "" || byRecipient[east.ID].Proxy {
		t.Errorf("east security submission = status %s %+v", east.Status, byRecipient[east.ID])
	}
	west := seedRecipient(t, st, security.ID, orgs["west"].ID)
	links := byRecipient[west.ID].Links
	if west.Status != model.RecipientAnswered || len(links) != 1 || !strings.HasPrefix(links[0].Location, `\\fileserver\`) {
		t.Errorf("west security submission = status %s links %+v", west.Status, links)
	}
	factory := seedRecipient(t, st, security.ID, orgs["factory"].ID)
	if factory.Status != model.RecipientSent {
		t.Errorf("factory should still be missing, status %s", factory.Status)
	}
	if _, ok := byRecipient[factory.ID]; ok {
		t.Errorf("factory has a submission but is meant to be the missing site")
	}

	// The monthly report is a real monthly series: this month is
	// the next edition of a closed last month with submissions.
	monthly := seedCaseByTitle(t, cases, "月次業務報告")
	if monthly.Kind != model.CaseKindInternal || monthly.ResponseMethod != model.ResponseFile ||
		monthly.FileHandoff != model.FileHandoffUpload || monthly.Cadence != model.CadenceMonthly || monthly.PreviousCaseID == 0 || monthly.Status != model.CaseSent {
		t.Errorf("monthly case = %+v", monthly)
	}
	if prev, err := st.GetCase(monthly.PreviousCaseID); err != nil || prev.Cadence != model.CadenceMonthly || prev.Status != model.CaseClosed {
		t.Errorf("monthly previous = %+v, %v", prev, err)
	} else if subs, _ := st.ListSubmissionsForCase(prev.ID); len(subs) != 2 {
		t.Errorf("monthly previous submissions = %d, want 2", len(subs))
	}
	if atts, _ := st.ListAttachments(monthly.ID); len(atts) != 1 {
		t.Errorf("monthly template attachments = %+v", atts)
	}
	// A branch user has this case of their own still to submit.
	westUser, err := st.GetUserByLoginID("west@example.com")
	if err != nil {
		t.Fatalf("west user: %v", err)
	}
	if visible, _ := st.CaseVisibleTo(monthly.ID, westUser.OrgID, westUser.ID); !visible {
		t.Errorf("monthly case is not visible to the branch user")
	}
	westMonthly := seedRecipient(t, st, monthly.ID, orgs["west"].ID)
	if westMonthly.Status != model.RecipientSent || westMonthly.AssignedUserID != westUser.ID {
		t.Errorf("west monthly recipient = %+v", westMonthly)
	}

	// External request split internally, internal deadline first.
	audit := seedCaseByTitle(t, cases, "監査証憑")
	if audit.Kind != model.CaseKindExternalIncoming || audit.SenderOrgID != orgs["auditor"].ID ||
		audit.ResponseMethod != model.ResponseFile || audit.InternalDeadline == "" ||
		audit.InternalDeadline >= audit.Deadline {
		t.Errorf("audit case = %+v", audit)
	}
	for _, code := range []string{"planning", "accounting", "it"} {
		seedRecipient(t, st, audit.ID, orgs[code].ID)
	}
	if r := seedRecipient(t, st, audit.ID, orgs["accounting"].ID); r.Status != model.RecipientAnswered {
		t.Errorf("accounting evidence status = %s", r.Status)
	}

	// Customer-origin survey, consolidated internally: one site has
	// submitted its share, another is still missing, and the
	// customer is the origin, never an assignee.
	customer := seedCaseByTitle(t, cases, "サステナビリティ調査")
	if customer.Kind != model.CaseKindExternalIncoming || customer.SenderOrgID != orgs["customer"].ID ||
		customer.ResponseMethod != model.ResponseFile || customer.InternalDeadline == "" ||
		customer.InternalDeadline >= customer.Deadline {
		t.Errorf("customer case = %+v", customer)
	}
	subs, _ = st.ListSubmissionsForCase(customer.ID)
	if len(subs) != 1 || subs[0].Proxy || len(subs[0].Files) != 0 || len(subs[0].Links) != 1 || subs[0].Links[0].Route != model.ReferenceApprovalSystem {
		t.Errorf("customer-case site submission = %+v", subs)
	}
	if r := seedRecipient(t, st, customer.ID, orgs["west"].ID); r.Status != model.RecipientSent {
		t.Errorf("west should still be missing, status %s", r.Status)
	}

	// The one small form case.
	form := seedCaseByTitle(t, cases, "電力使用量")
	if form.Kind != model.CaseKindInternal || form.ResponseMethod != model.ResponseForm || form.Cadence != model.CadenceQuarterly {
		t.Errorf("form case = kind %s method %s periodic %v", form.Kind, form.ResponseMethod, form.IsPeriodic)
	}
	if qs, _ := st.ListQuestions(form.ID); len(qs) != 2 || qs[0].Unit != "kWh" {
		t.Errorf("form questions = %+v", qs)
	}
	if r := seedRecipient(t, st, form.ID, orgs["east"].ID); r.Status != model.RecipientAnswered {
		t.Errorf("east form status = %s", r.Status)
	}
	if r := seedRecipient(t, st, form.ID, orgs["west"].ID); r.Status != model.RecipientSent {
		t.Errorf("west form status = %s, want still to enter", r.Status)
	}

	// Empty-database only: a second seed of either kind changes nothing.
	for _, kind := range []string{DemoCompany, DemoGovernment} {
		if inserted, err := st.SeedDemo(kind); err != nil || inserted {
			t.Errorf("second SeedDemo(%s) = %v, %v", kind, inserted, err)
		}
	}
	if after, _ := st.ListOrganizations(); len(after) != len(all) {
		t.Errorf("organizations grew from %d to %d on re-seed", len(all), len(after))
	}
}

func TestSeedGovernmentStaysTheDefault(t *testing.T) {
	st := newTestStore(t)
	inserted, err := st.Seed()
	if err != nil || !inserted {
		t.Fatalf("Seed() = %v, %v", inserted, err)
	}
	owner, err := st.GetUserByLoginID("yamada@aozora-city.example.com")
	if err != nil {
		t.Fatalf("government demo user: %v", err)
	}
	cases, err := st.ListCases("", owner.OrgID, owner.ID)
	if err != nil {
		t.Fatalf("ListCases: %v", err)
	}
	if len(cases) != 4 {
		t.Fatalf("government demo cases = %d, want 4", len(cases))
	}
	seedCaseByTitle(t, cases, "組織内食品ロス削減取組状況調査")
	seedCaseByTitle(t, cases, "環境省 食品ロス削減取組状況調査（県内取りまとめ）")
	if inserted, err := st.SeedDemo(DemoCompany); err != nil || inserted {
		t.Errorf("company seed over government data = %v, %v", inserted, err)
	}
}

func TestSeedDemoUnknownKind(t *testing.T) {
	st := newTestStore(t)
	for _, kind := range []string{"", "school", "Company"} {
		if _, err := st.SeedDemo(kind); err == nil || !strings.Contains(err.Error(), "government") {
			t.Errorf("SeedDemo(%q) error = %v, want a clear unknown-demo error", kind, err)
		}
	}
	if orgs, _ := st.ListOrganizations(); len(orgs) != 0 {
		t.Fatalf("unknown demo inserted %d organizations", len(orgs))
	}
	// A mistyped flag is an error even when the database already has data.
	if _, err := st.SeedDemo(DemoCompany); err != nil {
		t.Fatalf("SeedDemo(company): %v", err)
	}
	if _, err := st.SeedDemo("compny"); err == nil {
		t.Errorf("unknown demo on a non-empty database was silently ignored")
	}
}

// Neither demo may mint a legacy external-outgoing case or put an
// external organization on a case as an assignee; the external
// master names origins only.
func TestSeedDemosHaveNoLegacyOrExternalRecipients(t *testing.T) {
	for _, demo := range []string{DemoGovernment, DemoCompany} {
		st := newTestStore(t)
		if _, err := st.SeedDemo(demo); err != nil {
			t.Fatal(err)
		}
		if n := countRows(t, st, `SELECT COUNT(*) FROM cases WHERE kind = 'external_outgoing'`); n != 0 {
			t.Errorf("%s demo has %d legacy external-outgoing cases", demo, n)
		}
		if n := countRows(t, st, `SELECT COUNT(*) FROM case_recipients r
			JOIN organizations o ON o.id = r.org_id WHERE o.kind <> 'internal'`); n != 0 {
			t.Errorf("%s demo has %d external recipients", demo, n)
		}
		if n := countRows(t, st, `SELECT COUNT(*) FROM organizations o WHERE o.kind = 'external'
			AND NOT EXISTS (SELECT 1 FROM cases c WHERE c.sender_org_id = o.id AND c.kind = 'external_incoming')`); n != 0 {
			t.Errorf("%s demo has %d external master rows that are no case's origin", demo, n)
		}
	}
}
