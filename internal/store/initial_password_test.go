package store

import (
	"database/sql"
	"regexp"
	"strings"
	"testing"
	"time"

	"shokai/internal/auth"
	"shokai/internal/model"
)

// Initial / reissued passwords (0028): the generated shape, the
// expiry every issuance path stamps, the clearing when a person
// chooses their own, and the legacy account an upgrade must not lock
// out. Login and session behaviour over HTTP is in
// internal/web/initial_password_test.go.

func TestGenerateInitialPasswordShape(t *testing.T) {
	// 32 characters, so five bits each with no modulo bias; 16 of
	// them is 80 bits. The hyphens are grouping, not entropy.
	if len(initialPasswordAlphabet) != 32 {
		t.Fatalf("alphabet = %d characters, want 32", len(initialPasswordAlphabet))
	}
	if initialPasswordChars*5 < 80 {
		t.Fatalf("%d characters is under 80 bits", initialPasswordChars)
	}
	for _, confusing := range "ILOUilou" {
		if strings.ContainsRune(initialPasswordAlphabet, confusing) {
			t.Errorf("alphabet carries %q, which is misread against 1 or 0", confusing)
		}
	}
	seen := map[byte]bool{}
	for i := 0; i < len(initialPasswordAlphabet); i++ {
		if seen[initialPasswordAlphabet[i]] {
			t.Errorf("alphabet repeats %q", initialPasswordAlphabet[i])
		}
		seen[initialPasswordAlphabet[i]] = true
	}

	shape := regexp.MustCompile(`^[` + initialPasswordAlphabet + `]{4}(-[` +
		initialPasswordAlphabet + `]{4}){3}$`)
	issued := map[string]bool{}
	used := map[byte]bool{}
	for i := 0; i < 500; i++ {
		pw, err := GenerateInitialPassword()
		if err != nil {
			t.Fatal(err)
		}
		if !shape.MatchString(pw) {
			t.Fatalf("generated %q is not four groups of four unambiguous characters", pw)
		}
		if err := auth.ValidatePassword(pw, "someone@example.jp", ""); err != nil {
			t.Errorf("generated password fails the password policy: %v", err)
		}
		if issued[pw] {
			t.Fatalf("generated %q twice in 500 draws", pw)
		}
		issued[pw] = true
		for j := 0; j < len(pw); j++ {
			used[pw[j]] = true
		}
	}
	// Every character of the alphabet is reachable (500 passwords is
	// 8000 draws; a missing character would be a broken mask, not bad
	// luck).
	for i := 0; i < len(initialPasswordAlphabet); i++ {
		if !used[initialPasswordAlphabet[i]] {
			t.Errorf("%q never generated", initialPasswordAlphabet[i])
		}
	}
}

// expiryColumn reads the raw column, so NULL and a stored timestamp
// stay distinguishable.
func expiryColumn(t *testing.T, st *Store, id int64) sql.NullString {
	t.Helper()
	var v sql.NullString
	if err := st.db.QueryRow(
		`SELECT initial_password_expires_at FROM users WHERE id=?`, id).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func wantExpiryAround(t *testing.T, got, before, after time.Time) {
	t.Helper()
	// Stored timestamps carry second precision, so allow the second
	// the issue time was truncated by.
	lo := before.Add(InitialPasswordTTL - time.Second)
	hi := after.Add(InitialPasswordTTL)
	if got.Before(lo) || got.After(hi) {
		t.Errorf("expiry %v, want %v after issue (between %v and %v)",
			got, InitialPasswordTTL, lo, hi)
	}
}

func TestIssuedPasswordExpiryStampedAndCleared(t *testing.T) {
	if InitialPasswordTTL != 30*24*time.Hour {
		t.Fatalf("InitialPasswordTTL = %v, want 30 days", InitialPasswordTTL)
	}
	st := newTestStore(t)
	org, err := st.CreateOrganization("甲課", "a")
	if err != nil {
		t.Fatal(err)
	}

	before := time.Now()
	id, err := st.CreateUser(org, "新人", "new@example.jp", model.RoleStaff, "hash-1", true)
	if err != nil {
		t.Fatal(err)
	}
	u, err := st.GetUserAuth(id)
	if err != nil || !u.MustChangePassword {
		t.Fatalf("created %+v %v", u, err)
	}
	wantExpiryAround(t, u.InitialPasswordExpiresAt, before, time.Now())
	if u.InitialPasswordExpiredAt(time.Now()) {
		t.Error("a just-issued password is already expired")
	}
	if !u.InitialPasswordExpiredAt(u.InitialPasswordExpiresAt) {
		t.Error("the expiry instant itself is not expired")
	}
	// The admin list reads the same field.
	rows, err := st.ListUsersForAdmin()
	if err != nil || len(rows) != 1 || !rows[0].InitialPasswordExpiresAt.Equal(u.InitialPasswordExpiresAt) {
		t.Errorf("admin list expiry %+v %v", rows, err)
	}
	if rows, err := st.SearchUsersForAdmin("new@example.jp", 0); err != nil ||
		len(rows) != 1 || rows[0].InitialPasswordExpiresAt.IsZero() {
		t.Errorf("admin search expiry %+v %v", rows, err)
	}

	// An account created with its own password carries no expiry.
	own, err := st.CreateUser(org, "既存", "own@example.jp", model.RoleStaff, "hash-2", false)
	if err != nil {
		t.Fatal(err)
	}
	if v := expiryColumn(t, st, own); v.Valid {
		t.Errorf("chosen password expiry = %q, want NULL", v.String)
	}

	// Expire the issued password, then reissue: a fresh deadline.
	if _, err := st.db.Exec(`UPDATE users SET initial_password_expires_at=? WHERE id=?`,
		time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), id); err != nil {
		t.Fatal(err)
	}
	if u, _ := st.GetUserAuth(id); !u.InitialPasswordExpiredAt(time.Now()) {
		t.Fatal("past expiry not expired")
	}
	before = time.Now()
	if err := st.SetPasswordHash(id, "hash-3", true); err != nil {
		t.Fatal(err)
	}
	u, _ = st.GetUserAuth(id)
	if !u.MustChangePassword || u.InitialPasswordExpiredAt(time.Now()) {
		t.Fatalf("reissued %+v", u)
	}
	wantExpiryAround(t, u.InitialPasswordExpiresAt, before, time.Now())

	// Choosing a password clears the deadline in the same statement.
	if err := st.SetPasswordHash(id, "hash-4", false); err != nil {
		t.Fatal(err)
	}
	u, _ = st.GetUserAuth(id)
	if u.MustChangePassword || !u.InitialPasswordExpiresAt.IsZero() {
		t.Errorf("after own change %+v", u)
	}
	if v := expiryColumn(t, st, id); v.Valid {
		t.Errorf("expiry after own change = %q, want NULL", v.String)
	}
	// A stale column on a chosen password expires nothing.
	if _, err := st.db.Exec(`UPDATE users SET initial_password_expires_at=? WHERE id=?`,
		time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), id); err != nil {
		t.Fatal(err)
	}
	if u, _ := st.GetUserAuth(id); u.InitialPasswordExpiredAt(time.Now()) {
		t.Error("a password the person chose expired")
	}
}

func TestUserImportIssuedExpiry(t *testing.T) {
	f := newAcctFixture(t)
	csv := userHeader +
		"new1@example.jp,新人一,a,staff,1\n" +
		"new2@example.jp,新人二,b,staff,1\n"
	plan, err := f.st.PreviewUserImport([]byte(csv), f.admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	result, err := f.st.ApplyUserImport([]byte(csv), f.admin.ID, plan.Fingerprint(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Issued) != 2 {
		t.Fatalf("issued %d", len(result.Issued))
	}
	for _, iss := range result.Issued {
		u, err := f.st.GetUserByLoginID(iss.LoginID)
		if err != nil {
			t.Fatal(err)
		}
		if iss.ExpiresAt.IsZero() || !iss.ExpiresAt.Equal(u.InitialPasswordExpiresAt) {
			t.Errorf("%s: shown expiry %v, stored %v", iss.LoginID, iss.ExpiresAt, u.InitialPasswordExpiresAt)
		}
		wantExpiryAround(t, iss.ExpiresAt, before, time.Now())
		// The plaintext is in no stored text of the account or the
		// audit log (the export carries no auth columns at all).
		var n int
		if err := f.st.db.QueryRow(`SELECT
			(SELECT COUNT(*) FROM users WHERE password_hash LIKE '%'||?||'%'
				OR name LIKE '%'||?||'%' OR email LIKE '%'||?||'%')
			+ (SELECT COUNT(*) FROM audit_log WHERE detail LIKE '%'||?||'%')`,
			iss.Password, iss.Password, iss.Password, iss.Password).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s: plaintext stored somewhere: %d %v", iss.LoginID, n, err)
		}
	}
	if !result.Issued[0].ExpiresAt.Equal(result.Issued[1].ExpiresAt) {
		t.Error("one import gave its accounts different deadlines")
	}
	// A person the file did not create keeps no expiry.
	if u, _ := f.st.GetUserAuth(f.staff.ID); !u.InitialPasswordExpiresAt.IsZero() {
		t.Errorf("existing account gained an expiry: %+v", u)
	}
}

// A must-change account from before 0028 keeps working: the migration
// adds the column and backfills nothing, and a reissue is what puts a
// deadline on it.
func TestLegacyInitialPasswordSurvivesMigration(t *testing.T) {
	path := legacySchemaDB(t, "0027_concurrency_guards.sql")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO organizations(id,name,code,kind,active) VALUES(1,'甲課','a','internal',1)`,
		`INSERT INTO users(id,org_id,name,email,role,password_hash,must_change_password)
			VALUES(1,1,'旧新人','legacy@example.jp','staff','hash',1)`,
		`INSERT INTO users(id,org_id,name,email,role,password_hash,must_change_password)
			VALUES(2,1,'既存','own@example.jp','staff','hash',0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	u, err := st.GetUserByLoginID("legacy@example.jp")
	if err != nil || !u.MustChangePassword || !u.InitialPasswordExpiresAt.IsZero() {
		t.Fatalf("legacy account after migration %+v %v", u, err)
	}
	if u.InitialPasswordExpiredAt(time.Now().Add(10 * 365 * 24 * time.Hour)) {
		t.Error("a legacy initial password expired on upgrade")
	}
	if v := expiryColumn(t, st, u.ID); v.Valid {
		t.Errorf("migration backfilled %q", v.String)
	}
	// '' reads the same as NULL, should a row ever carry it.
	if _, err := st.db.Exec(`UPDATE users SET initial_password_expires_at='' WHERE id=?`, u.ID); err != nil {
		t.Fatal(err)
	}
	if u, _ := st.GetUserAuth(u.ID); !u.InitialPasswordExpiresAt.IsZero() ||
		u.InitialPasswordExpiredAt(time.Now()) {
		t.Errorf("empty expiry %+v", u)
	}
	// The administrator's way to put a deadline on it.
	if err := st.SetPasswordHash(u.ID, "hash-2", true); err != nil {
		t.Fatal(err)
	}
	if u, _ := st.GetUserAuth(u.ID); u.InitialPasswordExpiresAt.IsZero() {
		t.Error("reissue of a legacy account carried no expiry")
	}
}
