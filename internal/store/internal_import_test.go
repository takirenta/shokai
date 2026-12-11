package store

import (
	"errors"
	"strings"
	"testing"

	"shokai/internal/model"
)

const internalUnitHeader = "code,name,parent_code,sort_order,active\n"

func TestInternalUnitImportPreviewAndApply(t *testing.T) {
	st := newTestStore(t)
	mk := func(name, code, kind string, parent int64, active bool) int64 {
		t.Helper()
		id, err := st.CreateOrganizationFull(model.Organization{
			Name: name, Code: code, Kind: kind, ParentID: parent, Active: active})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a := mk("甲部", "a", model.OrgKindInternal, 0, true)
	mk("乙課", "b", model.OrgKindInternal, a, true)
	mk("丙課", "c", model.OrgKindInternal, 0, true) // absent from the file
	mk("外部団体", "ext", model.OrgKindExternal, 0, true)
	old := mk("旧課", "old", model.OrgKindInternal, 0, false)
	if _, err := st.db.Exec(`UPDATE organizations SET successor_org_id=? WHERE id=?`, a, old); err != nil {
		t.Fatal(err)
	}

	// A child before its new parent, a rename, a reactivation and an
	// unchanged child of the renamed unit.
	csv := internalUnitHeader +
		"team,新チーム,division,20,1\n" +
		"division,新事業部,,10,1\n" +
		"a,甲本部,,5,1\n" +
		"b,乙課,a,0,1\n" +
		"old,旧課,,0,1\n"
	plan, err := st.PreviewInternalUnitImport([]byte(csv), 0)
	if err != nil || plan.HasErrors() {
		t.Fatalf("plan %+v %v", plan, err)
	}
	if plan.Count(ImportNew) != 2 || plan.Count(ImportUpdate) != 2 || plan.Count(ImportUnchanged) != 1 {
		t.Fatalf("counts %+v", plan.Rows)
	}
	if !strings.Contains(strings.Join(plan.Rows[4].Changes, "／"), "後継部署の指定は外れます") {
		t.Errorf("reactivation diff hides the successor: %+v", plan.Rows[4])
	}
	if _, err := st.GetOrganizationByCode("team"); err == nil {
		t.Fatal("preview wrote")
	}
	if o, _ := st.GetOrganizationByCode("a"); o.Name != "甲部" {
		t.Fatalf("preview renamed: %+v", o)
	}

	if _, err := st.ApplyInternalUnitImport([]byte(csv), 0, plan.Fingerprint()); err != nil {
		t.Fatal(err)
	}
	team, _ := st.GetOrganizationByCode("team")
	division, _ := st.GetOrganizationByCode("division")
	if team.ParentID != division.ID || team.Path != "新事業部／新チーム" {
		t.Errorf("team %+v", team)
	}
	if o, _ := st.GetOrganizationByCode("b"); o.Path != "甲本部／乙課" {
		t.Errorf("descendant path %+v", o)
	}
	if o, _ := st.GetOrganizationByCode("c"); o.Name != "丙課" || o.ParentID != 0 {
		t.Errorf("absent unit touched: %+v", o)
	}
	if o, _ := st.GetOrganizationByCode("old"); !o.Active || o.SuccessorOrgID != 0 {
		t.Errorf("reactivated unit %+v", o)
	}
	if former, _ := st.ListOrganizationNameHistory(a); len(former) != 1 || former[0].OldName != "甲部" {
		t.Errorf("former names %+v", former)
	}

	// The hierarchy is judged in its final state: a parent and child
	// can swap in one file, in the order that is transiently a cycle.
	swap := internalUnitHeader + "a,甲本部,b,5,1\nb,乙課,,0,1\n"
	plan, err = st.PreviewInternalUnitImport([]byte(swap), 0)
	if err != nil || plan.HasErrors() {
		t.Fatalf("swap plan %+v %v", plan, err)
	}
	if _, err := st.ApplyInternalUnitImport([]byte(swap), 0, plan.Fingerprint()); err != nil {
		t.Fatal(err)
	}
	b, _ := st.GetOrganizationByCode("b")
	if o, _ := st.GetOrganizationByCode("a"); o.ParentID != b.ID || b.ParentID != 0 {
		t.Errorf("swap a=%+v b=%+v", o, b)
	}
}

func TestInternalUnitImportErrorsWriteNothing(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.CreateOrganizationFull(model.Organization{Name: "甲課", Code: "a", Kind: model.OrgKindInternal, Active: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateOrganizationFull(model.Organization{Name: "外部団体", Code: "ext", Kind: model.OrgKindExternal, Active: true}); err != nil {
		t.Fatal(err)
	}
	for name, csv := range map[string]string{
		"deactivate":    internalUnitHeader + "a,甲課,,0,0\nnew,新課,,0,1\n",
		"cycle":         internalUnitHeader + "x,甲,y,0,1\ny,乙,x,0,1\n",
		"self":          internalUnitHeader + "x,甲,x,0,1\n",
		"missing":       internalUnitHeader + "x,甲,nowhere,0,1\n",
		"external code": internalUnitHeader + "ext,乗っ取り,,0,1\n",
		"external root": internalUnitHeader + "x,甲,ext,0,1\n",
		"duplicate":     internalUnitHeader + "x,甲,,0,1\nx,乙,,0,1\n",
		"active":        internalUnitHeader + "x,甲,,0,たぶん\n",
		"blank active":  internalUnitHeader + "x,甲,,0,\n",
		"sort":          internalUnitHeader + "x,甲,,先頭,1\n",
		"extra column":  "code,name,parent_code,sort_order,active,memo\nx,甲,,0,1,注記\n",
		"wrong header":  "a,b,c,d,e\nx,甲,,0,1\n",
	} {
		plan, err := st.PreviewInternalUnitImport([]byte(csv), 0)
		if err != nil || !plan.HasErrors() {
			t.Errorf("%s: plan %+v %v", name, plan, err)
			continue
		}
		if _, err := st.ApplyInternalUnitImport([]byte(csv), 0, plan.Fingerprint()); !errors.Is(err, ErrImportInvalid) {
			t.Errorf("%s: apply = %v, want ErrImportInvalid", name, err)
		}
	}
	for _, code := range []string{"new", "x", "y"} {
		if _, err := st.GetOrganizationByCode(code); err == nil {
			t.Errorf("an invalid file created %s", code)
		}
	}
	if o, _ := st.GetOrganizationByCode("a"); !o.Active || o.Name != "甲課" {
		t.Errorf("an invalid file touched a: %+v", o)
	}
	plan, _ := st.PreviewInternalUnitImport([]byte(internalUnitHeader+"a,甲課,,0,0\n"), 0)
	if got := strings.Join(plan.Rows[0].Errors, "／"); !strings.Contains(got, "組織改編・廃止") {
		t.Errorf("deactivation error does not point at restructuring: %q", got)
	}
}

func TestInternalUnitImportStaleAndRollback(t *testing.T) {
	st := newTestStore(t)
	a, err := st.CreateOrganizationFull(model.Organization{Name: "甲課", Code: "a", Kind: model.OrgKindInternal, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	csv := internalUnitHeader + "a,甲課改,,0,1\nnew,新課,a,0,1\n"
	plan, err := st.PreviewInternalUnitImport([]byte(csv), 0)
	if err != nil || plan.HasErrors() {
		t.Fatalf("plan %+v %v", plan, err)
	}
	o, _ := st.GetOrganization(a)
	o.SortOrder = 9
	if err := st.UpdateOrganizationFull(o); err != nil {
		t.Fatal(err)
	}
	fresh, err := st.ApplyInternalUnitImport([]byte(csv), 0, plan.Fingerprint())
	if !errors.Is(err, ErrImportStale) || fresh.HasErrors() {
		t.Fatalf("stale apply = %+v %v", fresh, err)
	}
	if _, err := st.GetOrganizationByCode("new"); err == nil {
		t.Fatal("a stale preview wrote")
	}

	// A failure after the rows, on the summary audit, rolls the
	// whole file back rather than leaving the first pass behind.
	if _, err := st.db.Exec(`CREATE TRIGGER fail_unit_import_audit
		BEFORE INSERT ON audit_log WHEN NEW.action='admin.org_import'
		BEGIN SELECT RAISE(ABORT, 'audit unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyInternalUnitImport([]byte(csv), 0, fresh.Fingerprint()); err == nil {
		t.Fatal("apply succeeded despite the failing audit")
	}
	if _, err := st.GetOrganizationByCode("new"); err == nil {
		t.Fatal("a failed import left a new unit behind")
	}
	if o, _ := st.GetOrganization(a); o.Name != "甲課" || o.SortOrder != 9 {
		t.Errorf("a failed import left an edit behind: %+v", o)
	}
}
