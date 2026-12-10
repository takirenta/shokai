package web

import (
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
	c := f.login(t, f.adminEmail)
	_, body := get(t, c, f.base+"/cases")
	for _, s := range []string{`id="shortcut-help"`, `data-case-search`, `data-kbd-item`, `data-nav-key="d"`, `isComposing`, `keyCode===229`, `本文へ移動`} {
		if !strings.Contains(body, s) {
			t.Errorf("missing %s", s)
		}
	}
	_, body = get(t, c, f.base+"/cases/"+itoa(next))
	for _, s := range []string{"定期照会・過去の回", `data-shortcut="p"`, `data-shortcut="a"`} {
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
	_, body = get(t, c, f.base+"/dashboard")
	if !strings.Contains(body, "そろそろ定期照会") {
		t.Fatal("dashboard section")
	}
}
