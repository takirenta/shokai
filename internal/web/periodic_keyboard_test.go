package web

import (
	"shokai/internal/model"
	"strings"
	"testing"
)

func TestKeyboardMarkersAndPeriodicExport(t *testing.T) {
	f := newWebFixture(t)
	admin, _ := f.store.GetUserByLoginID(f.adminEmail)
	recs, _ := f.store.ListRecipients(f.visibleCaseID)
	f.store.AddAssignmentComment(f.visibleCaseID, recs[0].ID, admin.ID, "PRIVATE-THREAD")
	next, err := f.store.CreateNextEdition(f.visibleCaseID, admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	nextCase, _ := f.store.GetCase(next)
	uid := nextCase.UID()
	c := f.login(t, f.adminEmail)
	_, body := get(t, c, f.base+"/cases")
	for _, s := range []string{`id="shortcut-help"`, `data-case-search`, `data-kbd-item`, `data-nav-key="d"`, `isComposing`, `keyCode===229`, `本文へ移動`} {
		if !strings.Contains(body, s) {
			t.Errorf("missing %s", s)
		}
	}
	if !strings.Contains(body, uid) {
		t.Fatal("list missing UID " + uid)
	}
	_, body = get(t, c, f.base+"/cases/"+itoa(next))
	for _, s := range []string{"定期照会・過去の回", uid, `data-shortcut="p"`, `data-shortcut="a"`} {
		if !strings.Contains(body, s) {
			t.Errorf("detail missing %s", s)
		}
	}
	_, body = get(t, c, f.base+"/export/all.json")
	if strings.Contains(body, "PRIVATE-THREAD") {
		t.Fatal("thread leaked")
	}
	if !strings.Contains(body, `"previous_case_id": `+itoa(f.visibleCaseID)) {
		t.Fatal("linkage missing")
	}
	if !strings.Contains(body, `"uid": "`+uid+`"`) {
		t.Fatal("JSON missing UID")
	}
	_, body = get(t, c, f.base+"/export/cases.csv")
	if !strings.Contains(body, "UID") || !strings.Contains(body, uid) {
		t.Fatal("CSV missing UID")
	}
	_, body = get(t, c, f.base+"/dashboard")
	if !strings.Contains(body, "そろそろ定期照会") {
		t.Fatal("dashboard section")
	}
}

func TestExportUIDMasksInvisibleSeries(t *testing.T) {
	c := model.Case{ID: 123, PreviousCaseID: 99, SeriesID: 42}
	if got := exportCaseUID(c, map[int64]bool{123: true}); got != "SHK-P123-000123" {
		t.Fatal(got)
	}
	if got := exportCaseUID(c, map[int64]bool{123: true, 42: true}); got != "SHK-P42-000123" {
		t.Fatal(got)
	}
}

func TestCadenceInUIAndExports(t *testing.T) {
	f := newWebFixture(t)
	if err := f.store.SetCadence(f.visibleCaseID, model.CadenceMonthly); err != nil {
		t.Fatal(err)
	}
	c := f.login(t, f.adminEmail)
	_, body := get(t, c, f.base+"/cases/new")
	for _, s := range []string{`name="cadence"`, `value="monthly"`, `value="quarterly"`, `value="annual"`, "単発"} {
		if !strings.Contains(body, s) {
			t.Errorf("new case missing %s", s)
		}
	}
	_, body = get(t, c, f.base+"/cases/"+itoa(f.visibleCaseID))
	if !strings.Contains(body, "定期・月次") || !strings.Contains(body, `value="monthly" selected`) {
		t.Fatal("detail missing monthly cadence")
	}
	_, body = get(t, c, f.base+"/export/all.json")
	for _, s := range []string{`"version": 11`, `"cadence": "monthly"`, `"cadence_label": "月次"`} {
		if !strings.Contains(body, s) {
			t.Errorf("JSON missing %s", s)
		}
	}
	_, body = get(t, c, f.base+"/export/cases.csv")
	if !strings.Contains(body, "定期区分") || !strings.Contains(body, "月次") {
		t.Fatal("CSV missing cadence")
	}
}
