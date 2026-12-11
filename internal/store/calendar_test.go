package store

import (
	"testing"

	"shokai/internal/model"
)

func TestCalendarScope(t *testing.T) {
	w := newBulkWorld(t)
	mk := func(nc NewCase) int64 { return w.mk(t, nc) }
	base := func(title string) NewCase {
		return NewCase{Kind: model.CaseKindInternal, Title: title, Status: model.CaseSent,
			ResponseMethod: model.ResponseFile, Deadline: "2026-12-20"}
	}
	// Waiting on a, with a recorded exception deadline.
	nc := base("例外期限の回答")
	nc.SenderOrgID, nc.OwnerOrgID, nc.RecipientOrg = w.org["b"], w.org["b"], []int64{w.org["a"]}
	nc.Description = "SECRET依頼文"
	waiting := mk(nc)
	rec := w.rec(t, waiting, "a")
	if _, err := w.st.db.Exec(`UPDATE case_recipients SET deadline_override='2026-12-25',
		deadline_override_time='15:00', deadline_override_reason='SECRET理由' WHERE id=?`, rec.ID); err != nil {
		t.Fatal(err)
	}
	_ = w.st.AssignRecipientUser(rec.ID, w.actor.ID)
	// Rows that owe nothing, and cases that are not open work.
	for title, status := range map[string]string{
		"提出済の行": model.RecipientAnswered, "確認中の行": model.RecipientReviewing,
		"完了の行": model.RecipientDone, "該当なしの行": model.RecipientNotApplicable,
		"対象外の行": model.RecipientExcluded,
	} {
		nc := base(title)
		nc.SenderOrgID, nc.OwnerOrgID, nc.RecipientOrg = w.org["b"], w.org["b"], []int64{w.org["a"]}
		id := mk(nc)
		_ = w.st.UpdateRecipientStatus(w.rec(t, id, "a").ID, status)
	}
	for _, status := range []string{model.CaseDraft, model.CaseClosed, model.CaseCancelled} {
		nc := base("対象外 " + status)
		nc.Status = status
		nc.SenderOrgID, nc.OwnerOrgID, nc.RecipientOrg = w.org["a"], w.org["a"], []int64{w.org["b"]}
		mk(nc)
	}
	// No deadline, watcher-only, and invisible: no event.
	nc = base("期限なし")
	nc.Deadline = ""
	nc.SenderOrgID, nc.OwnerOrgID, nc.RecipientOrg = w.org["a"], w.org["a"], []int64{w.org["b"]}
	mk(nc)
	nc = base("関係者だけ")
	nc.SenderOrgID, nc.OwnerOrgID, nc.RecipientOrg = w.org["b"], w.org["b"], []int64{w.org["c"]}
	watched := mk(nc)
	_, _ = w.st.AddWatcher(watched, w.actor.ID, w.user["b"])
	nc = base("見えない案件")
	nc.SenderOrgID, nc.OwnerOrgID, nc.RecipientOrg = w.org["b"], w.org["b"], []int64{w.org["c"]}
	mk(nc)
	// Consolidating outgoing, owned by somebody else in the unit.
	nc = base("取りまとめ発照会")
	nc.SenderOrgID, nc.OwnerOrgID, nc.RecipientOrg = w.org["a"], w.org["a"], []int64{w.org["b"], w.org["c"]}
	nc.DeadlineTime = "17:00"
	outgoing := mk(nc)
	// Incoming the unit both consolidates and answers: the internal
	// date appears once, the external date separately. Every row
	// resolved would still owe the final submission, so the
	// consolidating events do not depend on the rows.
	incoming := mk(NewCase{Kind: model.CaseKindExternalIncoming, Title: "外部からの照会",
		SenderOrgID: w.org["x"], OwnerOrgID: w.org["a"], OwnerUserID: w.actor.ID,
		Status: model.CaseInProgress, ResponseMethod: model.ResponseFile,
		Deadline: "2027-01-15", DeadlineTime: "15:00",
		InternalDeadline: "2027-01-08", RecipientOrg: []int64{w.org["a"], w.org["b"]}})

	events, err := w.st.CalendarEvents(CalendarUnit, w.actor)
	if err != nil {
		t.Fatal(err)
	}
	byCase := map[int64][]CalendarEvent{}
	for _, e := range events {
		byCase[e.CaseID] = append(byCase[e.CaseID], e)
	}
	if len(events) != 4 || len(byCase[waiting]) != 1 || len(byCase[outgoing]) != 1 ||
		len(byCase[incoming]) != 2 {
		t.Fatalf("unit events %+v", events)
	}
	if e := byCase[waiting][0]; e.Role != CalendarRoleRecipient || e.Date != "2026-12-25" ||
		e.Time != "15:00" || e.OrgID != w.org["a"] || e.Label != "回答期限（例外期限）" {
		t.Errorf("override event %+v", e)
	}
	if e := byCase[outgoing][0]; e.Role != CalendarRoleConsolidating || e.Time != "17:00" {
		t.Errorf("consolidating event %+v", e)
	}
	var recipient, external *CalendarEvent
	for i := range byCase[incoming] {
		switch byCase[incoming][i].Role {
		case CalendarRoleRecipient:
			recipient = &byCase[incoming][i]
		case CalendarRoleExternal:
			external = &byCase[incoming][i]
		}
	}
	if recipient == nil || recipient.Date != "2027-01-08" || !recipient.AlsoConsolidating ||
		external == nil || external.Date != "2027-01-15" || external.Time != "15:00" {
		t.Errorf("incoming events %+v", byCase[incoming])
	}

	// Mine: the assigned row and the case I own, not the unit's
	// other consolidating case and not my unit's unassigned row.
	mine, err := w.st.CalendarEvents(CalendarMine, w.actor)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[int64]int{}
	for _, e := range mine {
		ids[e.CaseID]++
	}
	// The incoming case: internal + external as consolidator (the
	// unit's row is not assigned to me, so no recipient event).
	if len(mine) != 3 || ids[waiting] != 1 || ids[incoming] != 2 || ids[outgoing] != 0 {
		t.Fatalf("mine events %+v", mine)
	}

	// All rows resolved: the incoming case still owes its final
	// submission.
	for _, r := range mustRecipients(t, w, incoming) {
		_ = w.st.UpdateRecipientStatus(r.ID, model.RecipientDone)
	}
	events, _ = w.st.CalendarEvents(CalendarUnit, w.actor)
	found := 0
	for _, e := range events {
		if e.CaseID == incoming {
			found++
			if e.Role == CalendarRoleRecipient {
				t.Errorf("resolved row kept an event %+v", e)
			}
		}
	}
	if found != 2 {
		t.Errorf("resolved incoming events %d (%+v)", found, events)
	}
}

func mustRecipients(t *testing.T, w *bulkWorld, caseID int64) []model.Recipient {
	t.Helper()
	recs, err := w.st.ListRecipients(caseID)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}
