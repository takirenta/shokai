package web

import (
	"io"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Onboarding part B: the setup checklist's order and master-data
// warnings, the personnel-transfer preview summary, and the
// printable per-unit initial-password slips.

func TestSetupUnitsReadyMatchesCaseRules(t *testing.T) {
	// store.ValidateCaseParties: internal origin may not address
	// itself (two internal units), external origin may leave the
	// consolidating unit as the only assignee (one unit plus the
	// external record), and an external record alone assigns nobody.
	for _, c := range []struct {
		units, external         int
		internal, ext, anyReady bool
	}{
		{0, 0, false, false, false},
		{0, 3, false, false, false},
		{1, 0, false, false, false},
		{1, 1, false, true, true},
		{2, 0, true, false, true},
		{2, 1, true, true, true},
	} {
		d := adminSetupData{ActiveUnits: c.units, ActiveExternal: c.external}
		if d.InternalOriginReady() != c.internal || d.ExternalOriginReady() != c.ext ||
			d.UnitsReady() != c.anyReady {
			t.Errorf("units %d external %d: internal %v external %v any %v",
				c.units, c.external, d.InternalOriginReady(), d.ExternalOriginReady(), d.UnitsReady())
		}
	}
}

func TestSetupWarningsFromMasterDataOnly(t *testing.T) {
	f := newAcctWeb(t) // 甲課/乙課 with workers, 外部団体, a SECRET case
	mkOrg := func(name, code string, active bool) int64 {
		id, err := f.store.CreateOrganizationFull(model.Organization{
			Name: name, Code: code, Kind: model.OrgKindInternal, Active: active})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	mkOrg("丙課", "c", true) // nobody at all
	d := mkOrg("丁課", "d", true)
	old := mkOrg("廃止課", "old", false)
	mkUser := func(org int64, name, email, role string, mustChange bool) int64 {
		id, err := f.store.CreateUser(org, name, email, role, "hash", mustChange)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	mkUser(d, "丁 閲覧", "viewer@example.jp", model.RoleViewer, false)
	mkUser(old, "廃止 一郎", "stranded@example.jp", model.RoleStaff, false)
	mkUser(f.a, "甲 変更待ち", "awaiting@example.jp", model.RoleStaff, true)
	expired := mkUser(f.a, "甲 期限切れ", "expired@example.jp", model.RoleStaff, true)
	disabledExpired := mkUser(f.a, "甲 無効期限", "disabled@example.jp", model.RoleStaff, true)
	past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	for _, id := range []int64{expired, disabledExpired} {
		if _, err := f.store.DB().Exec(
			`UPDATE users SET initial_password_expires_at=? WHERE id=?`, past, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.SetUserDisabled(disabledExpired, true); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetUserDisabled(f.bAdmin.ID, true); err != nil { // one admin left
		t.Fatal(err)
	}

	admin := f.login(t, f.admin.Email)
	code, body := get(t, admin, f.base+"/admin/setup")
	if code != 200 {
		t.Fatalf("setup %d:\n%s", code, body)
	}
	for _, want := range []string{
		"管理者が1人です",
		"<li>丙課</li>", "<li>丁課</li>", // no worker, viewer-only included
		"有効な組織内部署の外にいる有効なアカウントが 1 件",
		"パスワード変更待ち 1 人", "初期パスワードの期限切れ 1 人", // disabled one not counted
		"無効なアカウント 2 件",
		"発行から30日", "メールや共有フォルダでは送らず",
		"組織内起点の案件を作れます", "外部起点の案件を作れます",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("setup missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "SECRET") {
		t.Error("setup leaks a case the administrator cannot read")
	}
	// The sequence: units, external origins, users, distribution,
	// test case, backup/URL.
	last := -1
	for _, h := range []string{"1. 部署", "2. 外部の発出元", "3. 利用者",
		"4. 初期パスワードの配布", "5. 試しの案件", "6. バックアップと、利用者が開くURL"} {
		i := strings.Index(body, h)
		if i < 0 || i < last {
			t.Errorf("setup order: %q at %d after %d", h, i, last)
		}
		last = i
	}

	// The user list marks the dead initial password beside reissue.
	_, body = get(t, admin, f.base+"/admin/users?q=expired%40example.jp")
	if !strings.Contains(body, "初期パスワード期限切れ") ||
		!strings.Contains(body, "パスワード再発行") {
		t.Errorf("user list expiry:\n%s", body)
	}
	_, body = get(t, admin, f.base+"/admin/users?q=awaiting%40example.jp")
	if !strings.Contains(body, "初期パスワードは ") || strings.Contains(body, "期限切れ</span>") {
		t.Errorf("user list awaiting:\n%s", body)
	}
}

func TestSummarizeUserImportExcludesErrorRows(t *testing.T) {
	plan := store.UserImportPlan{
		FileErrors: []string{"全体のエラー"},
		Rows: []store.UserImportRow{
			{Action: store.ImportNew},
			{Action: store.ImportUpdate, UnitChanged: true, RoleChanged: true, NeedsWatcherChoice: true},
			{Action: store.ImportUpdate, StatusChanged: true, Active: true},
			{Action: store.ImportDeactivate, StatusChanged: true},
			{Action: store.ImportUnchanged},
			// Half-read flags on an error row must not inflate counts.
			{Action: store.ImportError, UnitChanged: true, RoleChanged: true,
				StatusChanged: true, Active: true, NeedsWatcherChoice: true},
		},
	}
	got := summarizeUserImport(plan)
	want := userImportSummary{Rows: 6, New: 1, Update: 2, Deactivate: 1, Unchanged: 1,
		ErrorRows: 1, FileErrors: 1, UnitChanges: 1, RoleChanges: 1,
		Reactivations: 1, WatcherChoices: 1}
	if got != want {
		t.Errorf("summary %+v, want %+v", got, want)
	}
}

func TestGroupIssuedByUnit(t *testing.T) {
	sheets := groupIssuedByUnit([]store.IssuedAccount{
		{UnitName: "乙課", Name: "B2", LoginID: "b2@x"},
		{UnitName: "甲課", Name: "A1", LoginID: "a1@x"},
		{UnitName: "乙課", Name: "B1", LoginID: "b1@x"},
	})
	if len(sheets) != 2 {
		t.Fatalf("sheets %+v", sheets)
	}
	for _, sh := range sheets {
		for _, a := range sh.Accounts {
			if a.UnitName != sh.UnitName {
				t.Errorf("account %s in sheet %s", a.LoginID, sh.UnitName)
			}
		}
		if sh.UnitName == "乙課" && (len(sh.Accounts) != 2 || sh.Accounts[0].Name != "B1") {
			t.Errorf("乙課 sheet %+v", sh)
		}
	}
	if groupIssuedByUnit(nil) != nil && len(groupIssuedByUnit(nil)) != 0 {
		t.Error("no issued accounts should mean no sheets")
	}
}

func TestUserImportPreviewSummaryAndPrintableSlips(t *testing.T) {
	f := newAcctWeb(t)
	if _, err := f.store.AddWatcher(f.hiddenCase, f.staff.ID, f.admin.ID); err != nil {
		t.Fatal(err)
	}
	returning, err := f.store.CreateUser(f.a, "甲 復帰", "returning@example.jp", model.RoleStaff, "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetUserDisabled(returning, true); err != nil {
		t.Fatal(err)
	}
	admin := f.login(t, f.admin.Email)
	_, body := get(t, admin, f.base+"/admin/users/import")
	csrf := csrfFrom(t, body)

	rows := "login_id,name,unit_code,role,active\n" +
		"staff@example.jp,甲 一郎,b,viewer,1\n" + // line 2: move + role + watcher choice
		"returning@example.jp,甲 復帰,a,staff,1\n" + // reactivate
		"outsider@example.jp,乙 一郎,b,staff,0\n" + // deactivate
		"badmin@example.jp,乙 管理,b,admin,1\n" + // unchanged
		"new-b2@example.jp,新人乙二,b,staff,1\n" +
		"new-a@example.jp,新人甲,a,staff,1\n" +
		"new-b1@example.jp,新人乙一,b,viewer,1\n"
	_, body = uploadCSV(t, admin, f.base+"/admin/users/import/preview", csrf,
		rows+"bad@example.jp,誤り,nope,staff,1\n")
	for _, want := range []string{
		"<td>ファイルの行</td><td>8</td>",
		"<td>新規アカウント</td><td>3</td>",
		"<td>所属部署の変更</td><td>1</td>",
		"<td>役割の変更</td><td>1</td>",
		"<td>無効化</td><td>1</td>",
		"<td>再有効化</td><td>1</td>",
		"<td>変更なし</td><td>1</td>",
		"ファイルにない利用者は変更しません",
		"初期パスワードを発行するのはこの人たちだけです",
		"パスワードは以前のまま",
		"廃止した部署へは、新規登録も異動もできません",
		"関係者の登録について、1 人分の選択が必要です",
		"選択が必要です：関係者の登録",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("preview missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "SECRET") {
		t.Error("preview names a hidden case")
	}

	// Apply the clean file; the result is the one no-store response
	// carrying the slips.
	_, body = uploadCSV(t, admin, f.base+"/admin/users/import/preview", csrf, rows)
	resp, err := admin.PostForm(f.base+"/admin/users/import/apply", url.Values{
		"csrf_token": {csrf}, "token": {importToken(t, body)}, "watcher_2": {"remove"}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	body = string(raw)
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("result %d cache %q:\n%s", resp.StatusCode, resp.Header.Get("Cache-Control"), body)
	}
	if n := strings.Count(body, `class="password-sheet"`); n != 2 {
		t.Errorf("unit sheets = %d, want 2:\n%s", n, body)
	}
	if n := strings.Count(body, `class="password-slip"`); n != 3 {
		t.Errorf("slips = %d, want 3 (new accounts only)", n)
	}
	for _, want := range []string{
		"甲課（1 人）", "乙課（2 人）", "data-print-sheets",
		"メールや共有フォルダでは送らないでください",
		"渡したあとの控え・余りは廃棄してください",
		"パスワードを変更したらこの票は廃棄してください",
		"初回ログインで、自分だけが知る新しいパスワードに変更してください",
		"break-before: page", "break-inside: avoid",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("result missing %q", want)
		}
	}
	if strings.Contains(body, "download=") {
		t.Error("plaintext download offered")
	}
	// Each issued password appears exactly once, with the expiry
	// the store recorded; transferred people got no slip.
	pws := regexp.MustCompile(`<code>([^<]+)</code>`).FindAllStringSubmatch(body, -1)
	if len(pws) != 3 {
		t.Fatalf("passwords on page = %d:\n%s", len(pws), body)
	}
	for _, m := range pws {
		if strings.Count(body, m[1]) != 1 {
			t.Errorf("password shown more than once")
		}
		var n int
		f.store.DB().QueryRow(`SELECT COUNT(*) FROM audit_log WHERE detail LIKE '%'||?||'%'`, m[1]).Scan(&n)
		if n != 0 {
			t.Error("initial password in the audit log")
		}
	}
	for _, login := range []string{"new-a@example.jp", "new-b1@example.jp", "new-b2@example.jp"} {
		u, err := f.store.GetUserByLoginID(login)
		if err != nil || u.InitialPasswordExpiresAt.IsZero() {
			t.Fatalf("%s expiry %+v %v", login, u, err)
		}
		if !strings.Contains(body, u.InitialPasswordExpiresAt.In(jst).Format("2006-01-02 15:04")+" まで") {
			t.Errorf("slip for %s lacks its recorded expiry", login)
		}
	}
	if strings.Contains(body, "returning@example.jp</td>") {
		t.Error("reactivated person got an initial-password slip")
	}
}
