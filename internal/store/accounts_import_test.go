package store

import (
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/transform"

	"shokai/internal/auth"
	"shokai/internal/model"
)

type acctFixture struct {
	st                *Store
	a, b, ext         int64
	admin, staff      model.User
	leaver, bystander model.User
	viewer            model.User
	hiddenCase        int64
}

func newAcctFixture(t *testing.T) acctFixture {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := acctFixture{st: st}
	mkOrg := func(name, code, kind string) int64 {
		id, err := st.CreateOrganizationFull(model.Organization{Name: name, Code: code, Kind: kind, Active: true})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	f.a = mkOrg("甲課", "a", model.OrgKindInternal)
	f.b = mkOrg("乙課", "b", model.OrgKindInternal)
	f.ext = mkOrg("外部団体", "ext", model.OrgKindExternal)
	mkUser := func(org int64, name, email, role string) model.User {
		id, err := st.CreateUser(org, name, email, role, "x", false)
		if err != nil {
			t.Fatal(err)
		}
		u, _ := st.GetUserAuth(id)
		return u
	}
	f.admin = mkUser(f.a, "甲 管理", "admin@example.jp", model.RoleAdmin)
	f.staff = mkUser(f.a, "甲 一郎", "staff@example.jp", model.RoleStaff)
	f.leaver = mkUser(f.a, "甲 退職", "leaver@example.jp", model.RoleStaff)
	f.bystander = mkUser(f.b, "乙 傍観", "bystander@example.jp", model.RoleStaff)
	f.viewer = mkUser(f.b, "乙 閲覧", "viewer@example.jp", model.RoleViewer)
	// A case the administrator's unit is not involved in, watched by
	// the person who will move.
	f.hiddenCase, err = st.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "SECRET件名",
		SenderOrgID: f.b, OwnerOrgID: f.b, OwnerUserID: f.bystander.ID, Status: model.CaseSent,
		RecipientOrg: []int64{f.b}})
	if err != nil {
		// A unit cannot be its own recipient in the web rules; the
		// store is laxer, but do not depend on it.
		f.hiddenCase, err = st.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "SECRET件名",
			SenderOrgID: f.b, OwnerOrgID: f.b, OwnerUserID: f.bystander.ID, Status: model.CaseSent,
			RecipientOrg: []int64{f.a}})
		if err != nil {
			t.Fatal(err)
		}
	}
	return f
}

const userHeader = "login_id,name,unit_code,role,active\n"

func TestUserImportPreviewDiffAndErrors(t *testing.T) {
	f := newAcctFixture(t)
	if _, err := f.st.AddWatcher(f.hiddenCase, f.staff.ID, f.admin.ID); err != nil {
		t.Fatal(err)
	}
	csv := userHeader +
		"new@example.jp,新人,b,staff,1\n" +
		"staff@example.jp,甲 一郎改,b,viewer,1\n" +
		"leaver@example.jp,甲 退職,a,staff,0\n" +
		"admin@example.jp,甲 管理,a,admin,1\n"
	plan, err := f.st.PreviewUserImport([]byte(csv), f.admin.ID)
	if err != nil || plan.HasErrors() {
		t.Fatalf("plan %+v %v", plan, err)
	}
	if plan.Count(ImportNew) != 1 || plan.Count(ImportUpdate) != 1 ||
		plan.Count(ImportDeactivate) != 1 || plan.Count(ImportUnchanged) != 1 {
		t.Fatalf("counts %+v", plan.Rows)
	}
	moved := plan.Rows[1]
	joined := strings.Join(moved.Changes, "／")
	for _, want := range []string{"氏名：甲 一郎→甲 一郎改", "所属部署：甲課→乙課", "役割：利用者→閲覧者"} {
		if !strings.Contains(joined, want) {
			t.Errorf("diff %q lacks %q", joined, want)
		}
	}
	if !moved.NeedsWatcherChoice || moved.WatcherCount != 1 {
		t.Errorf("watcher decision not required: %+v", moved)
	}
	if strings.Contains(joined, "SECRET") {
		t.Error("preview names a watched case")
	}
	// A preview writes nothing.
	if u, _ := f.st.GetUserAuth(f.staff.ID); u.OrgID != f.a || u.Name != "甲 一郎" {
		t.Errorf("preview wrote: %+v", u)
	}
	if _, err := f.st.GetUserByLoginID("new@example.jp"); err == nil {
		t.Error("preview created a user")
	}

	bad := userHeader +
		"x@example.jp,不明部署,nope,staff,1\n" +
		"y@example.jp,外部,ext,staff,1\n" +
		"z@example.jp,役割,a,boss,1\n" +
		"z@example.jp,重複,a,staff,1\n" +
		"not-an-email,形,a,staff,1\n" +
		"ghost@example.jp,未登録無効,a,staff,0\n"
	plan, _ = f.st.PreviewUserImport([]byte(bad), f.admin.ID)
	if plan.Count(ImportError) != 6 {
		t.Fatalf("error rows = %d: %+v", plan.Count(ImportError), plan.Rows)
	}
	// A password column is refused by name, and so is any extra column.
	plan, _ = f.st.PreviewUserImport([]byte("login_id,name,unit_code,role,active,password\na@b.jp,甲,a,staff,1,secret\n"), f.admin.ID)
	if !plan.HasErrors() || !strings.Contains(strings.Join(plan.FileErrors, " "), "パスワードの列は受け付けません") {
		t.Errorf("password column: %+v", plan.FileErrors)
	}
}

func TestUserImportApplyPasswordsAbsentAndWatcherRemove(t *testing.T) {
	f := newAcctFixture(t)
	if _, err := f.st.AddWatcher(f.hiddenCase, f.staff.ID, f.admin.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateSession(f.staff.ID); err != nil {
		t.Fatal(err)
	}
	csv := userHeader +
		"new1@example.jp,新人一,b,staff,1\n" +
		"new2@example.jp,新人二,a,閲覧者,1\n" +
		"staff@example.jp,甲 一郎,b,staff,1\n" +
		"leaver@example.jp,甲 退職,a,staff,0\n"
	plan, _ := f.st.PreviewUserImport([]byte(csv), f.admin.ID)

	// No watcher decision, no write.
	if _, err := f.st.ApplyUserImport([]byte(csv), f.admin.ID, plan.Fingerprint(), nil); !errors.Is(err, ErrImportWatcherChoice) {
		t.Fatalf("undecided apply = %v", err)
	}
	if _, err := f.st.GetUserByLoginID("new1@example.jp"); err == nil {
		t.Fatal("undecided apply wrote")
	}

	result, err := f.st.ApplyUserImport([]byte(csv), f.admin.ID, plan.Fingerprint(), map[int]string{4: "remove"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Issued) != 2 || result.Issued[0].Password == result.Issued[1].Password {
		t.Fatalf("issued %+v", result.Issued)
	}
	for _, iss := range result.Issued {
		u, err := f.st.GetUserByLoginID(iss.LoginID)
		if err != nil || !u.MustChangePassword || u.Disabled {
			t.Fatalf("created %+v %v", u, err)
		}
		if ok, _ := auth.VerifyPassword(iss.Password, u.PasswordHash); !ok {
			t.Errorf("%s: issued password does not verify", iss.LoginID)
		}
		// The plaintext is in no stored text: not the hash column,
		// not the audit log.
		var n int
		if err := f.st.db.QueryRow(`SELECT (SELECT COUNT(*) FROM users WHERE password_hash LIKE '%'||?||'%')
			+ (SELECT COUNT(*) FROM audit_log WHERE detail LIKE '%'||?||'%')`,
			iss.Password, iss.Password).Scan(&n); err != nil || n != 0 {
			t.Errorf("plaintext stored somewhere: %d %v", n, err)
		}
	}
	if u, _ := f.st.GetUserAuth(f.staff.ID); u.OrgID != f.b {
		t.Errorf("move lost: %+v", u)
	}
	if w, _ := f.st.ListWatchers(f.hiddenCase); len(w) != 0 {
		t.Error("remove kept the watcher")
	}
	var sessions int
	f.st.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE user_id=?`, f.staff.ID).Scan(&sessions)
	if sessions != 0 {
		t.Error("unit change kept the session")
	}
	if u, _ := f.st.GetUserAuth(f.leaver.ID); !u.Disabled {
		t.Error("explicit active=0 did not disable")
	}
	// Absent from the file: untouched, still enabled.
	if u, _ := f.st.GetUserAuth(f.bystander.ID); u.Disabled || u.OrgID != f.b || u.Name != "乙 傍観" {
		t.Errorf("absent person touched: %+v", u)
	}
	// Applying the same preview again is stale, not a second write.
	if _, err := f.st.ApplyUserImport([]byte(csv), f.admin.ID, plan.Fingerprint(), map[int]string{4: "remove"}); !errors.Is(err, ErrImportStale) {
		t.Errorf("re-apply = %v, want stale", err)
	}
}

func TestUserImportWatcherKeepAndRollback(t *testing.T) {
	f := newAcctFixture(t)
	if _, err := f.st.AddWatcher(f.hiddenCase, f.staff.ID, f.admin.ID); err != nil {
		t.Fatal(err)
	}
	csv := userHeader + "staff@example.jp,甲 一郎,b,staff,1\n"
	plan, _ := f.st.PreviewUserImport([]byte(csv), f.admin.ID)
	if _, err := f.st.ApplyUserImport([]byte(csv), f.admin.ID, plan.Fingerprint(), map[int]string{2: "keep"}); err != nil {
		t.Fatal(err)
	}
	if w, _ := f.st.ListWatchers(f.hiddenCase); len(w) != 1 {
		t.Fatal("explicit keep dropped the watcher")
	}

	// One transaction: a failure part-way (here a trigger standing
	// in for any database refusal) rolls the created account back too.
	csv = userHeader +
		"rolled@example.jp,巻き戻し,a,staff,1\n" +
		"bystander@example.jp,乙 傍観改,b,staff,1\n"
	plan, _ = f.st.PreviewUserImport([]byte(csv), f.admin.ID)
	if plan.HasErrors() {
		t.Fatalf("plan %+v", plan)
	}
	if _, err := f.st.db.Exec(`CREATE TRIGGER acct_boom BEFORE UPDATE ON users
		WHEN OLD.email='bystander@example.jp'
		BEGIN SELECT RAISE(ABORT,'boom'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ApplyUserImport([]byte(csv), f.admin.ID, plan.Fingerprint(), nil); err == nil {
		t.Fatal("triggered apply succeeded")
	}
	if _, err := f.st.GetUserByLoginID("rolled@example.jp"); err == nil {
		t.Error("created account survived the rollback")
	}
	var audits int
	f.st.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE detail LIKE '%巻き戻し%'`).Scan(&audits)
	if audits != 0 {
		t.Error("audit entry survived the rollback")
	}
	// An invalid file likewise writes nothing.
	f.st.db.Exec(`DROP TRIGGER acct_boom`)
	bad := userHeader + "ok@example.jp,大丈夫,a,staff,1\nbad@example.jp,駄目,nope,staff,1\n"
	if _, err := f.st.ApplyUserImport([]byte(bad), f.admin.ID, "", nil); !errors.Is(err, ErrImportInvalid) {
		t.Fatalf("invalid apply = %v", err)
	}
	if _, err := f.st.GetUserByLoginID("ok@example.jp"); err == nil {
		t.Error("valid row of an invalid file was written")
	}
}

func TestUserImportEncodings(t *testing.T) {
	f := newAcctFixture(t)
	body := userHeader + "enc@example.jp,文字 コード,a,staff,1\n"
	sjis, _, err := transform.Bytes(japanese.ShiftJIS.NewEncoder(), []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"UTF-8":        []byte(body),
		"UTF-8（BOM付き）": append([]byte{0xEF, 0xBB, 0xBF}, body...),
		"Shift_JIS":    sjis,
	} {
		plan, err := f.st.PreviewUserImport(data, f.admin.ID)
		if err != nil || plan.HasErrors() || plan.Encoding != name || plan.Rows[0].Name != "文字 コード" {
			t.Errorf("%s: %+v %v", name, plan, err)
		}
	}
}

func TestUserImportLastAdminOrganizationWide(t *testing.T) {
	f := newAcctFixture(t)
	// The viewer acts so the self-change rule is not what fires;
	// the store guard is about the final state.
	demote := userHeader + "admin@example.jp,甲 管理,a,staff,1\n"
	if plan, _ := f.st.PreviewUserImport([]byte(demote), f.viewer.ID); !plan.HasErrors() {
		t.Errorf("demoting the last administrator previewed clean: %+v", plan)
	}
	disable := userHeader + "admin@example.jp,甲 管理,a,admin,0\n"
	if plan, _ := f.st.PreviewUserImport([]byte(disable), f.viewer.ID); !plan.HasErrors() {
		t.Errorf("disabling the last administrator previewed clean: %+v", plan)
	}
	// A unit move alone never blocks, and handing administration
	// over in one file works.
	move := userHeader + "admin@example.jp,甲 管理,b,admin,1\n"
	if plan, _ := f.st.PreviewUserImport([]byte(move), f.admin.ID); plan.HasErrors() {
		t.Errorf("moving the last administrator blocked: %+v", plan)
	}
	swap := userHeader +
		"admin@example.jp,甲 管理,a,staff,1\n" +
		"staff@example.jp,甲 一郎,a,admin,1\n"
	plan, _ := f.st.PreviewUserImport([]byte(swap), f.viewer.ID)
	if plan.HasErrors() {
		t.Fatalf("handover in one file blocked: %+v", plan)
	}
	if _, err := f.st.ApplyUserImport([]byte(swap), f.viewer.ID, plan.Fingerprint(), nil); err != nil {
		t.Fatal(err)
	}
	if n, _ := f.st.CountActiveAdmins(0); n != 1 {
		t.Errorf("active admins = %d", n)
	}
	if n, _ := f.st.CountActiveAdmins(f.staff.ID); n != 0 {
		t.Errorf("admins excluding the last = %d", n)
	}
}

func TestAdminSearchAndLastLogin(t *testing.T) {
	f := newAcctFixture(t)
	for q, want := range map[string]int{
		"一郎": 1, "STAFF@EXAMPLE": 1, "example.jp": 5, "%": 0, "_": 0,
	} {
		users, err := f.st.SearchUsersForAdmin(q, 0)
		if err != nil || len(users) != want {
			t.Errorf("search %q = %d (%v), want %d", q, len(users), err, want)
		}
	}
	users, _ := f.st.SearchUsersForAdmin(strconv.FormatInt(f.staff.ID, 10), 0)
	if len(users) != 1 || users[0].ID != f.staff.ID {
		t.Errorf("by ID: %+v", users)
	}
	if users, _ := f.st.SearchUsersForAdmin("example.jp", f.b); len(users) != 2 {
		t.Errorf("unit-narrowed search = %d", len(users))
	}
	if u, _ := f.st.GetUserAuth(f.staff.ID); !u.LastLoginAt.IsZero() {
		t.Errorf("never logged in, but %+v", u.LastLoginAt)
	}
	if err := f.st.RecordLogin(f.staff.ID); err != nil {
		t.Fatal(err)
	}
	if u, _ := f.st.GetUserAuth(f.staff.ID); u.LastLoginAt.IsZero() {
		t.Error("login not recorded")
	}
}

const externalHeader = "code,name,sort_order,active,contact_name,contact_department,contact_email,contact_phone\n"

func TestExternalImportContacts(t *testing.T) {
	f := newAcctFixture(t)
	csv := externalHeader +
		"city,市役所,10,1,市 担当,環境課,city@example.jp,092-000-0000\n" +
		"ext,外部団体改,,,団体 担当,,ext@example.jp,\n"
	plan, err := f.st.PreviewExternalImport([]byte(csv), f.admin.ID)
	if err != nil || plan.HasErrors() || plan.Count(ImportNew) != 1 || plan.Count(ImportUpdate) != 1 {
		t.Fatalf("plan %+v %v", plan, err)
	}
	if !strings.Contains(strings.Join(plan.Rows[1].Changes, "／"), "連絡先：（なし）→") {
		t.Errorf("contact diff: %+v", plan.Rows[1].Changes)
	}
	if _, err := f.st.ApplyExternalImport([]byte(csv), f.admin.ID, plan.Fingerprint()); err != nil {
		t.Fatal(err)
	}
	city, _ := f.st.GetOrganizationByCode("city")
	if city.Kind != model.OrgKindExternal || city.ContactName != "市 担当" ||
		city.ContactDepartment != "環境課" || city.ContactEmail != "city@example.jp" || city.ContactPhone != "092-000-0000" {
		t.Errorf("city %+v", city)
	}
	// A contact is a record: no account exists for the address.
	if _, err := f.st.GetUserByLoginID("city@example.jp"); err == nil {
		t.Error("contact got a login account")
	}
	// Blank contacts clear, the preview says so, absent rows stay.
	csv = externalHeader + "city,市役所,10,0,,,,\n"
	plan, _ = f.st.PreviewExternalImport([]byte(csv), f.admin.ID)
	if plan.Count(ImportDeactivate) != 1 || !strings.Contains(strings.Join(plan.Rows[0].Changes, "／"), "→（なし）") {
		t.Fatalf("clear plan %+v", plan.Rows)
	}
	if _, err := f.st.ApplyExternalImport([]byte(csv), f.admin.ID, plan.Fingerprint()); err != nil {
		t.Fatal(err)
	}
	if city, _ := f.st.GetOrganizationByCode("city"); city.Active || city.ContactEmail != "" {
		t.Errorf("cleared city %+v", city)
	}
	if ext, _ := f.st.GetOrganizationByCode("ext"); ext.ContactEmail != "ext@example.jp" || !ext.Active {
		t.Errorf("absent counterparty touched: %+v", ext)
	}
	// Internal codes, bad email and duplicates are errors, and an
	// invalid file writes nothing.
	bad := externalHeader +
		"ok2,大丈夫,,,,,,\n" +
		"a,部署を乗っ取る,,,,,,\n" +
		"m,メール不正,,,,,not-an-email,\n" +
		"m,重複,,,,,,\n"
	plan, _ = f.st.PreviewExternalImport([]byte(bad), f.admin.ID)
	if plan.Count(ImportError) != 3 {
		t.Fatalf("errors %+v", plan.Rows)
	}
	if _, err := f.st.ApplyExternalImport([]byte(bad), f.admin.ID, ""); !errors.Is(err, ErrImportInvalid) {
		t.Fatalf("invalid apply = %v", err)
	}
	if _, err := f.st.GetOrganizationByCode("ok2"); err == nil {
		t.Error("valid row of an invalid file was written")
	}
}

func TestAccountsMigrationFrom0011And0016(t *testing.T) {
	for _, through := range []string{"0011_question_types.sql", "0016_exceptions_and_submission_sets.sql"} {
		st, err := Open(legacyDB(t, through))
		if err != nil {
			t.Fatalf("%s: %v", through, err)
		}
		var n int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version='0017_accounts_operations.sql'`).Scan(&n); err != nil || n != 1 {
			t.Errorf("%s: 0017 recorded %d times (%v)", through, n, err)
		}
		// Old people and organizations survive; nothing invents a
		// last login or a contact for them.
		u, err := st.GetUserAuth(1)
		if err != nil || u.Name != "職員" || !u.LastLoginAt.IsZero() {
			t.Errorf("%s user %+v %v", through, u, err)
		}
		var nulls int
		st.db.QueryRow(`SELECT COUNT(*) FROM users WHERE last_login_at IS NULL`).Scan(&nulls)
		if nulls != 2 {
			t.Errorf("%s: last_login_at backfilled for %d of 2", through, 2-nulls)
		}
		orgs, err := st.ListOrganizations()
		if err != nil || len(orgs) != 4 {
			t.Fatalf("%s orgs %d %v", through, len(orgs), err)
		}
		for _, o := range orgs {
			if o.ContactName+o.ContactDepartment+o.ContactEmail+o.ContactPhone != "" {
				t.Errorf("%s invented contact %+v", through, o)
			}
		}
		if err := st.RecordLogin(1); err != nil {
			t.Fatal(err)
		}
		if u, _ := st.GetUserAuth(1); u.LastLoginAt.IsZero() {
			t.Errorf("%s: login not recorded after migration", through)
		}
		st.Close()
	}
}
