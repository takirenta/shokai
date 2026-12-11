package store

import (
	"errors"
	"strings"
	"testing"

	"shokai/internal/model"
)

// insertLegacyExternalOutgoing writes a pre-correction
// external-outgoing case straight into the database, the way an old
// database already holds one. Production code has no path that
// creates this kind; tests that need legacy data must not get one.
func insertLegacyExternalOutgoing(t *testing.T, st *Store, nc NewCase) int64 {
	t.Helper()
	if nc.ResponseMethod == "" {
		nc.ResponseMethod = model.ResponseFile
	}
	if nc.FileHandoff == "" {
		nc.FileHandoff = model.FileHandoffReference
	}
	if nc.OwnerOrgID == 0 {
		nc.OwnerOrgID = nc.SenderOrgID
	}
	var owner, deadline, internalDeadline any
	if nc.OwnerUserID > 0 {
		owner = nc.OwnerUserID
	}
	if nc.Deadline != "" {
		deadline = nc.Deadline
	}
	if nc.InternalDeadline != "" {
		internalDeadline = nc.InternalDeadline
	}
	periodic := 0
	if nc.Cadence != "" {
		periodic = 1
	}
	res, err := st.db.Exec(`INSERT INTO cases (direction, kind, owner_org_id, title, description,
		sender_org_id, owner_user_id, deadline, internal_deadline, status, basis, doc_number,
		is_periodic, response_method, cadence, file_handoff)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		model.DirectionOutgoing, model.CaseKindExternalOutgoing, nc.OwnerOrgID, nc.Title,
		nc.Description, nc.SenderOrgID, owner, deadline, internalDeadline, nc.Status,
		nc.Basis, nc.DocNumber, periodic, nc.ResponseMethod, nc.Cadence, nc.FileHandoff)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	initial := model.RecipientSent
	if nc.Status == model.CaseDraft {
		initial = model.RecipientNotSent
	}
	for _, orgID := range nc.RecipientOrg {
		if _, err := st.db.Exec(`INSERT INTO case_recipients (case_id, org_id, status) VALUES (?, ?, ?)`,
			id, orgID, initial); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func TestLegacyExternalOutgoingCannotBeCreatedButCanFinish(t *testing.T) {
	w := newBulkWorld(t)
	nc := NewCase{Kind: model.CaseKindExternalOutgoing, Title: "旧調査",
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], OwnerUserID: w.user["a"],
		Status: model.CaseSent, ResponseMethod: model.ResponseFile,
		Deadline: "2026-12-20", Cadence: model.CadenceAnnual,
		RecipientOrg: []int64{w.org["x"]}}
	if _, err := w.st.CreateCase(nc); !errors.Is(err, ErrLegacyExternalOutgoing) {
		t.Fatalf("CreateCase legacy err = %v", err)
	}
	if _, err := w.st.CreateCaseAudited(nc, w.user["a"], "x"); !errors.Is(err, ErrLegacyExternalOutgoing) {
		t.Fatalf("CreateCaseAudited legacy err = %v", err)
	}
	if n := countRows(t, w.st, `SELECT COUNT(*) FROM cases`); n != 0 {
		t.Fatalf("refused creation wrote %d cases", n)
	}

	id := insertLegacyExternalOutgoing(t, w.st, nc)
	// No new case spawns from it, by any continuation path.
	if _, err := w.st.DuplicateCase(id, w.user["a"]); !errors.Is(err, ErrLegacyExternalOutgoing) {
		t.Errorf("DuplicateCase legacy err = %v", err)
	}
	if _, err := w.st.PlanNextEdition(id, w.user["a"]); !errors.Is(err, ErrLegacyExternalOutgoing) {
		t.Errorf("PlanNextEdition legacy err = %v", err)
	}
	if _, err := w.st.CreateNextEdition(id, w.user["a"]); !errors.Is(err, ErrLegacyExternalOutgoing) {
		t.Errorf("CreateNextEdition legacy err = %v", err)
	}
	if _, err := w.st.CreateNextEditionWithChoices(id, w.user["a"], NextEditionChoices{}); !errors.Is(err, ErrLegacyExternalOutgoing) {
		t.Errorf("CreateNextEditionWithChoices legacy err = %v", err)
	}
	if n := countRows(t, w.st, `SELECT COUNT(*) FROM cases`); n != 1 {
		t.Fatalf("a continuation path wrote a case: %d", n)
	}

	// The existing record stays visible under its legacy label,
	// findable by kind filter, and present in export data.
	c, err := w.st.GetCaseVisible(id, w.org["a"], w.user["a"])
	if err != nil || c.KindLabel() != "旧・外部への発照会（記録）" {
		t.Fatalf("legacy visible = %+v, %v", c, err)
	}
	found, err := w.st.SearchCases(CaseFilter{Kind: model.CaseKindExternalOutgoing}, w.org["a"], w.user["a"])
	if err != nil || len(found) != 1 || found[0].ID != id {
		t.Errorf("legacy kind filter = %+v, %v", found, err)
	}
	recs, err := w.st.ListAllRecipients(w.org["a"], w.user["a"])
	if err != nil || len(recs) != 1 || recs[0].CaseID != id || recs[0].OrgID != w.org["x"] {
		t.Errorf("legacy export recipients = %+v, %v", recs, err)
	}
	// Editing is not trapped: the party shape still validates.
	if err := w.st.ValidateCaseParties(c.Kind, c.SenderOrgID, c.OwnerOrgID, []int64{w.org["x"]}, nil); err != nil {
		t.Errorf("legacy party shape rejected on edit: %v", err)
	}
	if err := w.st.UpdateCaseBasics(id, CaseBasics{Title: "旧調査（訂正）",
		OwnerUserID: w.user["a"], Cadence: model.CadenceAnnual,
		ResponseMethod: model.ResponseFile}); err != nil {
		t.Errorf("legacy edit: %v", err)
	}
	// And it can be finished and archived, not deleted or hidden.
	if err := w.st.UpdateCaseStatus(id, model.CaseClosed); err != nil {
		t.Fatal(err)
	}
	if err := w.st.ArchiveCase(w.user["a"], id); err != nil {
		t.Fatal(err)
	}
	c, err = w.st.GetCase(id)
	if err != nil || c.Status != model.CaseClosed || !c.IsArchived() || !strings.Contains(c.Title, "訂正") {
		t.Errorf("legacy after archive = %+v, %v", c, err)
	}
	found, err = w.st.SearchCases(CaseFilter{Kind: model.CaseKindExternalOutgoing, Archived: "all"}, w.org["a"], w.user["a"])
	if err != nil || len(found) != 1 {
		t.Errorf("archived legacy export filter = %+v, %v", found, err)
	}
}

func TestBulkCasesKindCompatibilityAndLegacyRefusal(t *testing.T) {
	w := newBulkWorld(t)
	for _, kind := range []string{"internal", "起点：組織内", "組織内照会"} {
		row := bulkCaseRow()
		row[0] = kind
		plan, err := w.st.PreviewBulkCases(bulkCaseTable(t, ',', row), w.actor)
		if err != nil || plan.HasErrors() || plan.Rows[0].Kind != model.CaseKindInternal {
			t.Errorf("bulk kind %q = %v %+v", kind, err, plan.Rows)
		}
	}
	for _, kind := range []string{"external_outgoing", "旧・外部への発照会（記録）", "外部への発照会（記録）"} {
		row := bulkCaseRow()
		row[0], row[5] = kind, "x"
		data := bulkCaseTable(t, ',', row)
		plan, err := w.st.PreviewBulkCases(data, w.actor)
		if err != nil || !plan.HasErrors() ||
			!strings.Contains(strings.Join(plan.Rows[0].Errors, " "), "新規に作成できません") {
			t.Errorf("bulk legacy %q = %v %+v", kind, err, plan.Rows)
			continue
		}
		if _, err := w.st.ApplyBulkCases(data, w.actor, plan.Fingerprint()); !errors.Is(err, ErrImportInvalid) {
			t.Errorf("bulk legacy %q apply err = %v", kind, err)
		}
	}
	// External origin stays one-by-one, under its new and old labels.
	for _, kind := range []string{"external_incoming", "起点：外部", "外部からの受照会"} {
		row := bulkCaseRow()
		row[0] = kind
		plan, _ := w.st.PreviewBulkCases(bulkCaseTable(t, ',', row), w.actor)
		if !plan.HasErrors() || !strings.Contains(strings.Join(plan.Rows[0].Errors, " "), "1件ずつ") {
			t.Errorf("bulk external origin %q = %+v", kind, plan.Rows)
		}
	}
	if n := countRows(t, w.st, `SELECT COUNT(*) FROM cases`); n != 0 {
		t.Fatalf("refused bulk rows wrote %d cases", n)
	}
}
