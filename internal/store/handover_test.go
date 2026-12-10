package store

import (
	"errors"
	"strings"
	"testing"

	"shokai/internal/model"
)

// Handover store tests: owner eligibility, the unit-scoped lists
// (open only, overdue, draft periodic, people who no longer hold
// work legitimately), bulk transfer, and the watcher inventory.

type hoFixture struct {
	a, b, c, ext                      int64
	a1, a2, aViewer, aDisabled        int64
	b1, b2, c1                        int64
	sent, draftPeriodic, closed       int64
	answered, incoming, fromB         int64
	draftFromB, doneRow, answeredRow  int64
	disabledOwner, leftOwner, noOwner int64
}

func hoOrg(t *testing.T, st *Store, name, code string) int64 {
	t.Helper()
	id, err := st.CreateOrganization(name, code)
	if err != nil {
		t.Fatalf("CreateOrganization(%s): %v", name, err)
	}
	return id
}

func hoUser(t *testing.T, st *Store, org int64, name, email, role string) int64 {
	t.Helper()
	id, err := st.CreateUser(org, name, email, role, "x", false)
	if err != nil {
		t.Fatalf("CreateUser(%s): %v", email, err)
	}
	return id
}

func hoCase(t *testing.T, st *Store, nc NewCase) int64 {
	t.Helper()
	id, err := st.CreateCase(nc)
	if err != nil {
		t.Fatalf("CreateCase(%s): %v", nc.Title, err)
	}
	return id
}

func hoRecipient(t *testing.T, st *Store, caseID, orgID int64) model.Recipient {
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
	t.Fatalf("case %d has no recipient org %d", caseID, orgID)
	return model.Recipient{}
}

func newHOFixture(t *testing.T, st *Store) hoFixture {
	t.Helper()
	var f hoFixture
	f.a = hoOrg(t, st, "甲課", "a")
	f.b = hoOrg(t, st, "乙課", "b")
	f.c = hoOrg(t, st, "丙課", "c")
	f.ext = hoOrg(t, st, "外部団体", "ext")
	if _, err := st.db.Exec(`UPDATE organizations SET kind='external' WHERE id=?`, f.ext); err != nil {
		t.Fatal(err)
	}
	f.a1 = hoUser(t, st, f.a, "甲 一郎", "a1@example.jp", model.RoleStaff)
	f.a2 = hoUser(t, st, f.a, "甲 二郎", "a2@example.jp", model.RoleStaff)
	f.aViewer = hoUser(t, st, f.a, "甲 閲覧", "av@example.jp", model.RoleViewer)
	f.aDisabled = hoUser(t, st, f.a, "甲 退職", "ad@example.jp", model.RoleStaff)
	f.b1 = hoUser(t, st, f.b, "乙 一郎", "b1@example.jp", model.RoleStaff)
	f.b2 = hoUser(t, st, f.b, "乙 二郎", "b2@example.jp", model.RoleStaff)
	f.c1 = hoUser(t, st, f.c, "丙 一郎", "c1@example.jp", model.RoleStaff)
	if err := st.SetUserDisabled(f.aDisabled, true); err != nil {
		t.Fatal(err)
	}

	// 甲課 consolidates: open overdue, draft periodic, closed,
	// answered incoming, open incoming, and the three problem owners.
	f.sent = hoCase(t, st, NewCase{Kind: model.CaseKindInternal, Title: "発出済・超過",
		SenderOrgID: f.a, OwnerOrgID: f.a, OwnerUserID: f.a1, Deadline: "2026-12-01",
		Status: model.CaseSent, RecipientOrg: []int64{f.b}})
	if err := st.AssignRecipientUser(hoRecipient(t, st, f.sent, f.b).ID, f.b1); err != nil {
		t.Fatal(err)
	}
	f.draftPeriodic = hoCase(t, st, NewCase{Kind: model.CaseKindInternal, Title: "年次・下書き",
		SenderOrgID: f.a, OwnerOrgID: f.a, OwnerUserID: f.a1, Deadline: "2027-01-31",
		Status: model.CaseDraft, Cadence: model.CadenceAnnual, RecipientOrg: []int64{f.b}})
	f.closed = hoCase(t, st, NewCase{Kind: model.CaseKindInternal, Title: "締切済",
		SenderOrgID: f.a, OwnerOrgID: f.a, OwnerUserID: f.a1, Deadline: "2026-11-01",
		Status: model.CaseClosed, RecipientOrg: []int64{f.b}})
	f.answered = hoCase(t, st, NewCase{Kind: model.CaseKindExternalIncoming, Title: "提出済",
		SenderOrgID: f.ext, OwnerOrgID: f.a, OwnerUserID: f.a1, Deadline: "2026-11-01",
		Status: model.CaseAnswered, RecipientOrg: []int64{f.b}})
	f.incoming = hoCase(t, st, NewCase{Kind: model.CaseKindExternalIncoming, Title: "受照会・内部期限超過",
		SenderOrgID: f.ext, OwnerOrgID: f.a, OwnerUserID: f.a2, Deadline: "2027-01-10",
		InternalDeadline: "2026-12-05", Status: model.CaseInProgress, RecipientOrg: []int64{f.a, f.b}})
	if err := st.AssignRecipientUser(hoRecipient(t, st, f.incoming, f.a).ID, f.aDisabled); err != nil {
		t.Fatal(err)
	}
	f.disabledOwner = hoCase(t, st, NewCase{Kind: model.CaseKindInternal, Title: "担当者無効化",
		SenderOrgID: f.a, OwnerOrgID: f.a, OwnerUserID: f.aDisabled,
		Status: model.CaseSent, RecipientOrg: []int64{f.b}})
	f.leftOwner = hoCase(t, st, NewCase{Kind: model.CaseKindInternal, Title: "担当者異動",
		SenderOrgID: f.a, OwnerOrgID: f.a, OwnerUserID: f.b1,
		Status: model.CaseSent, RecipientOrg: []int64{f.b}})
	f.noOwner = hoCase(t, st, NewCase{Kind: model.CaseKindInternal, Title: "担当者未指定",
		SenderOrgID: f.a, OwnerOrgID: f.a, Status: model.CaseSent, RecipientOrg: []int64{f.b}})

	// 乙課 consolidates, 甲課 answers: open overdue row for a1, a draft
	// (owes nothing), a done row, and an answered row past deadline.
	f.fromB = hoCase(t, st, NewCase{Kind: model.CaseKindInternal, Title: "乙から甲へ・超過",
		SenderOrgID: f.b, OwnerOrgID: f.b, OwnerUserID: f.b1, Deadline: "2026-12-02",
		Status: model.CaseSent, RecipientOrg: []int64{f.a}})
	if err := st.AssignRecipientUser(hoRecipient(t, st, f.fromB, f.a).ID, f.a1); err != nil {
		t.Fatal(err)
	}
	f.draftFromB = hoCase(t, st, NewCase{Kind: model.CaseKindInternal, Title: "乙の下書き",
		SenderOrgID: f.b, OwnerOrgID: f.b, OwnerUserID: f.b1,
		Status: model.CaseDraft, RecipientOrg: []int64{f.a}})
	f.doneRow = hoCase(t, st, NewCase{Kind: model.CaseKindInternal, Title: "甲の行は完了",
		SenderOrgID: f.b, OwnerOrgID: f.b, OwnerUserID: f.b1,
		Status: model.CaseSent, RecipientOrg: []int64{f.a}})
	if err := st.UpdateRecipientStatus(hoRecipient(t, st, f.doneRow, f.a).ID, model.RecipientDone); err != nil {
		t.Fatal(err)
	}
	f.answeredRow = hoCase(t, st, NewCase{Kind: model.CaseKindInternal, Title: "回答済の行",
		SenderOrgID: f.b, OwnerOrgID: f.b, OwnerUserID: f.b1, Deadline: "2026-12-01",
		Status: model.CaseSent, RecipientOrg: []int64{f.a}})
	rec := hoRecipient(t, st, f.answeredRow, f.a)
	if err := st.AssignRecipientUser(rec.ID, f.a2); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRecipientStatus(rec.ID, model.RecipientAnswered); err != nil {
		t.Fatal(err)
	}
	return f
}

func hoIDs(items []HandoverItem) map[int64]HandoverItem {
	out := map[int64]HandoverItem{}
	for _, it := range items {
		out[it.Case.ID] = it
	}
	return out
}

const hoToday = "2026-12-11"

func TestSetCaseOwnerEligibilityAndAnyStage(t *testing.T) {
	st := newTestStore(t)
	f := newHOFixture(t, st)
	for name, uid := range map[string]int64{
		"viewer": f.aViewer, "disabled": f.aDisabled, "other unit": f.b1, "missing": 999999,
	} {
		if err := st.SetCaseOwner(f.sent, uid); !errors.Is(err, ErrInvalidPerson) {
			t.Errorf("SetCaseOwner(%s) err = %v, want ErrInvalidPerson", name, err)
		}
	}
	// Any stage: a closed case still gets a living contact.
	if err := st.SetCaseOwner(f.closed, f.a2); err != nil {
		t.Fatalf("SetCaseOwner(closed): %v", err)
	}
	if c, _ := st.GetCase(f.closed); c.OwnerUserID != f.a2 {
		t.Errorf("closed owner = %d, want %d", c.OwnerUserID, f.a2)
	}
	if err := st.SetCaseOwner(f.sent, 0); err != nil {
		t.Fatalf("SetCaseOwner(clear): %v", err)
	}
	if c, _ := st.GetCase(f.sent); c.OwnerUserID != 0 {
		t.Errorf("cleared owner = %d, want 0", c.OwnerUserID)
	}
}

func TestHandoverListsUnitScope(t *testing.T) {
	st := newTestStore(t)
	f := newHOFixture(t, st)
	h, err := st.HandoverLists(f.a, 0, hoToday)
	if err != nil {
		t.Fatalf("HandoverLists: %v", err)
	}
	owned, assigned := hoIDs(h.Owned), hoIDs(h.Assigned)
	for _, id := range []int64{f.sent, f.draftPeriodic, f.incoming, f.disabledOwner, f.leftOwner, f.noOwner} {
		if _, ok := owned[id]; !ok {
			t.Errorf("owned misses case %d", id)
		}
	}
	for _, id := range []int64{f.closed, f.answered, f.fromB} {
		if _, ok := owned[id]; ok {
			t.Errorf("owned must not contain case %d (terminal or another unit's)", id)
		}
	}
	// Assigned: own rows only — not 乙's draft, not the done row, and
	// never the row 甲 addressed to 乙.
	for _, id := range []int64{f.incoming, f.fromB, f.answeredRow} {
		if _, ok := assigned[id]; !ok {
			t.Errorf("assigned misses case %d", id)
		}
	}
	for _, id := range []int64{f.draftFromB, f.doneRow, f.sent, f.closed} {
		if _, ok := assigned[id]; ok {
			t.Errorf("assigned must not contain case %d", id)
		}
	}

	overdue := hoIDs(h.Overdue())
	if _, ok := overdue[f.sent]; !ok {
		t.Error("sent past deadline is not overdue")
	}
	if it, ok := overdue[f.incoming]; !ok || it.Case.EffectiveDeadline() != "2026-12-05" {
		t.Error("incoming case must be overdue by its internal deadline")
	}
	if _, ok := overdue[f.answeredRow]; ok {
		t.Error("an answered row is waiting on the sender, not overdue here")
	}
	if dp := h.DraftPeriodic(); len(dp) != 1 || dp[0].Case.ID != f.draftPeriodic {
		t.Errorf("DraftPeriodic = %+v, want just the annual draft", dp)
	}

	problems := h.Problems()
	byCaseRole := map[string]string{}
	for _, it := range problems {
		byCaseRole[it.Case.Title+"/"+it.Role] = it.Problem
	}
	if !strings.Contains(byCaseRole["担当者無効化/owner"], "無効化") {
		t.Errorf("disabled owner problem = %q", byCaseRole["担当者無効化/owner"])
	}
	if !strings.Contains(byCaseRole["担当者異動/owner"], "別の部署") {
		t.Errorf("left owner problem = %q", byCaseRole["担当者異動/owner"])
	}
	if byCaseRole["担当者未指定/owner"] == "" {
		t.Error("unassigned case not flagged")
	}
	if !strings.Contains(byCaseRole["受照会・内部期限超過/assignee"], "無効化") {
		t.Errorf("disabled assignee problem = %q", byCaseRole["受照会・内部期限超過/assignee"])
	}
	if _, bad := byCaseRole["発出済・超過/owner"]; bad {
		t.Error("a legitimately held case was flagged")
	}

	// Person scope: only what a1 holds in this unit.
	mine, err := st.HandoverLists(f.a, f.a1, hoToday)
	if err != nil {
		t.Fatal(err)
	}
	if len(mine.Owned) != 2 || len(mine.Assigned) != 1 || mine.Assigned[0].Case.ID != f.fromB {
		t.Errorf("a1 handover = %d owned / %+v assigned", len(mine.Owned), mine.Assigned)
	}
	// The same person seen from 乙: a1 holds nothing of 乙's (the row
	// a1 answers belongs to 甲's handover), so nothing leaks.
	other, err := st.HandoverLists(f.b, f.a1, hoToday)
	if err != nil {
		t.Fatal(err)
	}
	if len(other.All()) != 0 {
		t.Errorf("乙's view of a1 = %+v, want empty", other.All())
	}
}

func TestHandoverPeople(t *testing.T) {
	st := newTestStore(t)
	f := newHOFixture(t, st)
	people, err := st.HandoverPeople(f.a)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[int64]HandoverPerson{}
	for _, p := range people {
		byID[p.ID] = p
	}
	if _, ok := byID[f.aDisabled]; !ok {
		t.Error("disabled member missing")
	}
	if p, ok := byID[f.b1]; !ok || p.InUnit {
		t.Errorf("former holder b1 = %+v, want present and not in unit", p)
	}
	if _, ok := byID[f.c1]; ok {
		t.Error("an unrelated person is listed")
	}
	if _, ok := byID[f.b2]; ok {
		t.Error("a person holding none of this unit's work is listed")
	}
}

func TestTransferOpenOwnedCases(t *testing.T) {
	st := newTestStore(t)
	f := newHOFixture(t, st)

	// A stale confirmation moves nothing.
	if _, err := st.TransferOpenOwnedCases(f.a, f.a1, f.a2, f.a2, 99); !errors.Is(err, ErrTransferChanged) {
		t.Fatalf("stale transfer err = %v, want ErrTransferChanged", err)
	}
	if c, _ := st.GetCase(f.sent); c.OwnerUserID != f.a1 {
		t.Fatal("stale transfer moved a case")
	}
	for name, to := range map[string]int64{"viewer": f.aViewer, "disabled": f.aDisabled, "other unit": f.b1, "self": f.a1} {
		if _, err := st.TransferOpenOwnedCases(f.a, f.a1, to, f.a2, 2); !errors.Is(err, ErrInvalidPerson) {
			t.Errorf("transfer to %s err = %v, want ErrInvalidPerson", name, err)
		}
	}

	moved, err := st.TransferOpenOwnedCases(f.a, f.a1, f.a2, f.a2, 2)
	if err != nil {
		t.Fatalf("TransferOpenOwnedCases: %v", err)
	}
	if len(moved) != 2 {
		t.Fatalf("moved %d cases, want 2 open ones", len(moved))
	}
	for _, id := range []int64{f.sent, f.draftPeriodic} {
		if c, _ := st.GetCase(id); c.OwnerUserID != f.a2 {
			t.Errorf("case %d owner = %d, want successor", id, c.OwnerUserID)
		}
		logs, _ := st.ListAuditForCase(id)
		found := false
		for _, e := range logs {
			if e.Action == "case.owner_change" && strings.Contains(e.Detail, "甲 一郎→甲 二郎") {
				found = true
			}
		}
		if !found {
			t.Errorf("case %d has no owner-change history: %+v", id, logs)
		}
	}
	for _, id := range []int64{f.closed, f.answered} {
		if c, _ := st.GetCase(id); c.OwnerUserID != f.a1 {
			t.Errorf("terminal case %d was transferred", id)
		}
	}
	// Recipient-row assignments are not bulk-moved.
	if rec := hoRecipient(t, st, f.fromB, f.a); rec.AssignedUserID != f.a1 {
		t.Errorf("assigned row moved to %d, want it left for case-by-case decisions", rec.AssignedUserID)
	}
}

func TestWatcherSummaryAndUnitChange(t *testing.T) {
	st := newTestStore(t)
	f := newHOFixture(t, st)
	// a1 watches a case 甲 can see and one only 乙・丙 are involved in.
	hidden := hoCase(t, st, NewCase{Kind: model.CaseKindInternal, Title: "乙丙だけの案件",
		SenderOrgID: f.b, OwnerOrgID: f.b, OwnerUserID: f.b1,
		Status: model.CaseSent, RecipientOrg: []int64{f.c}})
	for _, id := range []int64{f.sent, hidden} {
		if _, err := st.AddWatcher(id, f.a1, f.a2); err != nil {
			t.Fatal(err)
		}
	}
	visible, nHidden, err := st.UserWatcherSummary(f.a1, f.a, f.a2)
	if err != nil {
		t.Fatal(err)
	}
	if len(visible) != 1 || visible[0].ID != f.sent || nHidden != 1 {
		t.Fatalf("summary = %+v / %d hidden, want the visible case and a bare count", visible, nHidden)
	}

	// Keep: profile moves, registrations stay.
	removed, err := st.UpdateUserProfileWatchers(f.a1, f.b, "甲 一郎", "a1@example.jp", model.RoleStaff, false)
	if err != nil || len(removed) != 0 {
		t.Fatalf("keep: removed=%v err=%v", removed, err)
	}
	if w, _ := st.ListWatchers(hidden); len(w) != 1 {
		t.Fatal("keep dropped a watcher")
	}
	// Remove: both registrations go, IDs returned for audit.
	removed, err = st.UpdateUserProfileWatchers(f.a1, f.c, "甲 一郎", "a1@example.jp", model.RoleStaff, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 2 {
		t.Fatalf("removed = %v, want both cases", removed)
	}
	if u, _ := st.GetUser(f.a1); u.OrgID != f.c {
		t.Errorf("unit = %d, want 丙", u.OrgID)
	}
	if w, _ := st.ListWatchers(f.sent); len(w) != 0 {
		t.Fatal("watcher registration survived removal")
	}
}
