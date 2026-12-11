package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"shokai/internal/model"
	"shokai/internal/store"
)

// insertLegacyOutgoingCase writes a legacy external-outgoing case
// straight into the database, the way a pre-correction installation
// already holds it. Production code has no such path: the store
// refuses to create this kind, and this helper exists only so web
// tests can prove existing records stay viewable and finishable.
func insertLegacyOutgoingCase(st *store.Store, nc store.NewCase) (int64, error) {
	if nc.ResponseMethod == "" {
		nc.ResponseMethod = model.ResponseFile
		if len(nc.Questions) > 0 {
			nc.ResponseMethod = model.ResponseForm
		}
	}
	if nc.ResponseMethod == model.ResponseFile {
		nc.Questions = nil
	}
	if nc.FileHandoff == "" {
		nc.FileHandoff = model.FileHandoffReference
	}
	if nc.OwnerOrgID == 0 {
		nc.OwnerOrgID = nc.SenderOrgID
	}
	if nc.Cadence == "" && nc.IsPeriodic {
		nc.Cadence = model.CadenceAnnual
	}
	day := func(d string) int {
		if len(d) == 10 {
			n, _ := strconv.Atoi(d[8:])
			return n
		}
		return 0
	}
	nullable := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	nullableID := func(id int64) any {
		if id <= 0 {
			return nil
		}
		return id
	}
	periodic, links := 0, 1
	if nc.Cadence != "" {
		periodic = 1
	}
	if nc.LinksAllowed != nil && !*nc.LinksAllowed {
		links = 0
	}
	tx, err := st.DB().Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO cases (direction, kind, owner_org_id, title, description, sender_org_id, owner_user_id, deadline, internal_deadline, status,
		basis, doc_number, sent_date, approver_user_id, previous_case_id, series_id, is_periodic, response_method, cadence, deadline_anchor_day, internal_deadline_anchor_day,
		deadline_time, internal_deadline_time, links_allowed, file_handoff)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		model.DirectionOutgoing, model.CaseKindExternalOutgoing, nc.OwnerOrgID, nc.Title, nc.Description,
		nc.SenderOrgID, nullableID(nc.OwnerUserID), nullable(nc.Deadline), nullable(nc.InternalDeadline), nc.Status,
		nc.Basis, nc.DocNumber, nullable(nc.SentDate), nullableID(nc.ApproverUserID),
		nullableID(nc.PreviousCaseID), nullableID(nc.SeriesID), periodic, nc.ResponseMethod, nc.Cadence,
		day(nc.Deadline), day(nc.InternalDeadline), nc.DeadlineTime, nc.InternalDeadlineTime, links, nc.FileHandoff)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	for i, q := range nc.Questions {
		required := 0
		if q.Required {
			required = 1
		}
		if _, err := tx.Exec(`INSERT INTO questions (case_id, position, label, type, options, required,
			section, help_text, example, unit, decimal_places, min_value, max_value, previous_question_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, i+1, q.Label, q.Type, q.Options, required, q.Section, q.HelpText, q.Example, q.Unit,
			q.DecimalPlaces, q.MinValue, q.MaxValue, nullableID(q.PreviousQuestionID)); err != nil {
			return 0, err
		}
	}
	initial := model.RecipientSent
	if nc.Status == model.CaseDraft {
		initial = model.RecipientNotSent
	}
	for _, orgID := range nc.RecipientOrg {
		if _, err := tx.Exec(`INSERT INTO case_recipients (case_id, org_id, status) VALUES (?, ?, ?)`,
			id, orgID, initial); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

// Phase 1 is one internal-consolidation concept with two origins.
// The creation screen offers exactly those, a direct legacy-kind
// GET or POST is refused without creating or converting anything,
// and an existing legacy record stays findable, viewable and
// exportable — clearly marked, with no copy-ready text (so no
// internal URL can ride in an external-facing message), no
// duplicate and no next edition.
func TestLegacyOutgoingRefusedNewButKeptExisting(t *testing.T) {
	f := newExcFixture(t)

	_, body := get(t, f.cl["a"], f.base+"/cases/new")
	for _, s := range []string{"起点：組織内", "起点：外部", "担当先は組織内部署だけです"} {
		if !strings.Contains(body, s) {
			t.Errorf("creation screen missing %q", s)
		}
	}
	if strings.Contains(body, "external_outgoing") || strings.Contains(body, "外部への発照会") {
		t.Errorf("creation screen still offers the legacy shape:\n%s", body)
	}
	if code, _ := get(t, f.cl["a"], f.base+"/cases/new?kind=external_outgoing"); code != http.StatusBadRequest {
		t.Errorf("legacy creation GET = %d, want 400", code)
	}
	code, body := f.post(t, "a", "/cases", url.Values{
		"kind": {"external_outgoing"}, "title": {"作れてはいけない"},
		"recipient_org_id": {itoa(f.org["x"])}, "response_method": {"file"}})
	if code != http.StatusBadRequest || !strings.Contains(body, "新規作成できません") {
		t.Fatalf("legacy creation POST = %d:\n%s", code, body)
	}
	if cases, _ := f.store.ListCases("", f.org["a"], f.user["a"]); len(cases) != 0 {
		t.Fatalf("refused POST created or converted something: %+v", cases)
	}

	id, err := insertLegacyOutgoingCase(f.store, store.NewCase{
		Title: "旧い市調査", SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"],
		OwnerUserID: f.user["a"], Status: model.CaseSent, Deadline: "2027-03-01",
		ResponseMethod: model.ResponseFile, RecipientOrg: []int64{f.org["x"]}})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/cases?kind=external_outgoing", "/board?kind=external_outgoing", "/dashboard",
		fmt.Sprintf("/cases/%d", id),
	} {
		_, body = get(t, f.cl["a"], f.base+path)
		if !strings.Contains(body, "旧い市調査") || !strings.Contains(body, "旧・外部への発照会（記録）") {
			t.Errorf("%s does not show the legacy record marked as such", path)
		}
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d", f.base, id))
	for _, absent := range []string{
		"連絡文をコピー", "handoff-announcement", "handoff-reminder",
		fmt.Sprintf("/cases/%d/duplicate", id), fmt.Sprintf("/cases/%d/next-edition", id),
	} {
		if strings.Contains(body, absent) {
			t.Errorf("legacy detail offers %q", absent)
		}
	}
	if !strings.Contains(body, "連絡文は生成しません") {
		t.Error("legacy banner missing")
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/package.json", f.base, id))
	if !strings.Contains(body, `"kind": "external_outgoing"`) || !strings.Contains(body, "旧い市調査") {
		t.Errorf("legacy export:\n%s", body)
	}
	if code, body := f.post(t, "a", fmt.Sprintf("/cases/%d/duplicate", id), nil); code != http.StatusBadRequest ||
		!strings.Contains(body, "複写できません") {
		t.Errorf("legacy duplicate = %d:\n%s", code, body)
	}
	if code, body := get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/next-edition", f.base, id)); code != http.StatusBadRequest ||
		!strings.Contains(body, "次回分は作成できません") {
		t.Errorf("legacy next edition = %d:\n%s", code, body)
	}
	if cases, _ := f.store.ListCases("", f.org["a"], f.user["a"]); len(cases) != 1 {
		t.Fatalf("legacy spawn attempts created cases: %+v", cases)
	}

	// Finishing stays open: close it (with the reason an unresolved
	// row needs), then archive it.
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/status", id),
		url.Values{"status": {"closed"}, "reason": {"旧記録の整理"}, "confirm": {"1"}})
	want(t, "close legacy", code, 200, body)
	if c, _ := f.store.GetCase(id); c.Status != model.CaseClosed {
		t.Fatalf("legacy status %s", c.Status)
	}
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/archive", id), url.Values{"confirm": {"1"}})
	want(t, "archive legacy", code, 200, body)
	if c, _ := f.store.GetCase(id); !c.IsArchived() {
		t.Fatal("legacy case not archived")
	}
	_, body = get(t, f.cl["a"], f.base+"/cases?kind=external_outgoing&archived=only")
	if !strings.Contains(body, "旧い市調査") {
		t.Error("archived legacy record not findable")
	}
}
