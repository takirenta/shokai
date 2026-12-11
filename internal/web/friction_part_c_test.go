package web

import (
	"bytes"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func renderReferenceRows(t *testing.T, form formValues) string {
	t.Helper()
	tmpl, err := template.New("file_reference.html").Funcs(template.FuncMap{
		"fileSize": func(n int64) string { return "" },
	}).ParseFS(templatesFS, "templates/file_reference.html")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := tmpl.ExecuteTemplate(&out, "referenceRows", makeReferenceRows("submission", 3, form)); err != nil {
		t.Fatal(err)
	}
	if err := tmpl.ExecuteTemplate(&out, "referenceHashScript", nil); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestReferenceRowStartsWithTheMinimum(t *testing.T) {
	body := renderReferenceRows(t, formValues{})
	for _, want := range []string{
		"最低限は、経路と、文書・受付番号または保存先のどちらかだけです",
		"受け渡し・保管経路（必須）",
		"文書・受付番号（保存先とどちらか必須）",
		"保存先（文書・受付番号とどちらか必須",
		"ハッシュなしでも記録できますが、その参照は内容未固定です",
		`aria-describedby="submission-ref-1-minimum"`,
		"任意：ファイル名・サイズ・SHA-256・表示名・備考（ローカルファイルからハッシュ計算もできます）",
		"crypto.subtle.digest", "optional.open = true",
		"実体はアップロードされません", "サーバは実体を受け取っていないため",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("reference row missing %q", want)
		}
	}
	if strings.Contains(body, "data-reference-optional open") {
		t.Error("a fresh reference row starts with the optional fields open")
	}
	// The minimum is outside the fold; the hash flow and every
	// optional field are inside it, under a summary that names them.
	route := strings.Index(body, `name="ref_route"`)
	document := strings.Index(body, `name="ref_document_number"`)
	location := strings.Index(body, `name="ref_location"`)
	fold := strings.Index(body, "data-reference-optional")
	hash := strings.Index(body, "data-reference-drop")
	end := strings.Index(body, "</details>")
	if !(route < document && document < location && location < fold && fold < hash && hash < end) {
		t.Fatalf("field order route=%d document=%d location=%d fold=%d hash=%d end=%d",
			route, document, location, fold, hash, end)
	}
	for _, name := range []string{"ref_file_name", "ref_size", "ref_sha256", "ref_label", "ref_note"} {
		if at := strings.Index(body, `name="`+name+`"`); at < fold || at > end {
			t.Errorf("%s is outside the optional fold", name)
		}
	}
	if rows := makeReferenceRows("submission", 3, formValues{Values: url.Values{
		"ref_route": {"", "email", ""}}}); !rows.ExtraOpen {
		t.Error("a route chosen in an extra row is folded away on re-render")
	}
	if strings.Contains(body, `data-reference-file" name=`) {
		t.Error("the local hashing input gained a form name")
	}
}

func TestReferenceRowErrorRerenderKeepsOptionalTypingVisible(t *testing.T) {
	body := renderReferenceRows(t, formValues{Values: url.Values{
		"ref_route":           {"email", "shared_folder", ""},
		"ref_document_number": {"DOC-1", "", ""},
		"ref_location":        {"", "https://example.jp/answer", ""},
		"ref_file_name":       {"answer.xlsx", "", ""},
		"ref_size":            {"123", "", ""},
		"ref_sha256":          {"not-a-hash", "", ""},
		"ref_label":           {"表示名", "", ""},
		"ref_note":            {"備考メモ", "", ""},
	}})
	for _, want := range []string{
		`value="DOC-1"`, `value="https://example.jp/answer"`, `value="answer.xlsx"`,
		`value="123"`, `value="not-a-hash"`, `value="表示名"`, `value="備考メモ"`,
		`value="email" selected`, `value="shared_folder" selected`,
		"data-reference-optional open", // the typing that failed validation stays visible
		"<details open><summary>参照をもう2件まで追加する</summary>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("re-rendered reference rows missing %q:\n%s", want, body)
		}
	}
}

func TestInternalUnitImportWebFlow(t *testing.T) {
	f := newAcctWeb(t)
	admin := f.login(t, f.admin.Email)
	staff := f.login(t, f.staff.Email)
	if status, _ := get(t, staff, f.base+"/admin/orgs/import"); status != http.StatusForbidden {
		t.Errorf("staff import page = %d, want 403", status)
	}
	status, body := get(t, admin, f.base+"/admin/orgs")
	if status != 200 || !strings.Contains(body, `href="/admin/orgs/import">部署CSV取り込み`) ||
		strings.Contains(body, `action="/admin/orgs/import"`) {
		t.Fatalf("organization list still uploads directly %d:\n%s", status, body)
	}
	status, body = get(t, admin, f.base+"/admin/orgs/import")
	if status != 200 || !strings.Contains(body, "code,name,parent_code,sort_order,active") ||
		!strings.Contains(body, "確認して「この差分で取り込む」を押すまで何も変更しません") ||
		!strings.Contains(body, "組織改編・廃止") {
		t.Fatalf("upload page %d:\n%s", status, body)
	}
	csrf := csrfFrom(t, body)

	// An error is previewed, never applied, and carries no token.
	_, body = uploadCSV(t, admin, f.base+"/admin/orgs/import", csrf,
		"code,name,parent_code,sort_order,active\na,甲課,,0,0\n")
	if !strings.Contains(body, "既存部署の廃止はCSVではできません") || importTokenRe.MatchString(body) {
		t.Fatalf("error preview:\n%s", body)
	}
	if o, _ := f.store.GetOrganization(f.a); !o.Active {
		t.Fatal("an error preview deactivated a unit")
	}

	// Bound to this session: a second login of the same administrator
	// cannot apply it. That login is the one used from here on.
	_, body = uploadCSV(t, admin, f.base+"/admin/orgs/import", csrf,
		"code,name,parent_code,sort_order,active\nsession,別セッション課,,0,1\n")
	sessionToken := importToken(t, body)
	admin = f.login(t, f.admin.Email)
	_, body = get(t, admin, f.base+"/admin/orgs/import")
	csrf = csrfFrom(t, body)
	_, body = postForm(t, admin, f.base+"/admin/orgs/import/apply", url.Values{
		"csrf_token": {csrf}, "token": {sessionToken}})
	if !strings.Contains(body, "選び直してください") {
		t.Errorf("another session applied the preview:\n%s", body)
	}
	if _, err := f.store.GetOrganizationByCode("session"); err == nil {
		t.Fatal("another session wrote")
	}

	csv := "code,name,parent_code,sort_order,active\n" +
		"team,新チーム,division,20,1\n" +
		"division,新事業部,,10,1\n" +
		"a,甲課改,,0,1\n"
	status, body = uploadCSV(t, admin, f.base+"/admin/orgs/import", csrf, csv)
	if status != 200 || !strings.Contains(body, "新規 2・変更 1・変更なし 0・エラー 0") ||
		!strings.Contains(body, "まだ何も変更していません") ||
		!strings.Contains(body, "名称：甲課→甲課改") {
		t.Fatalf("preview %d:\n%s", status, body)
	}
	if _, err := f.store.GetOrganizationByCode("team"); err == nil {
		t.Fatal("preview wrote")
	}
	token := importToken(t, body)

	// And bound to the administrator.
	other := f.login(t, f.bAdmin.Email)
	_, otherBody := get(t, other, f.base+"/admin/orgs/import")
	_, body = postForm(t, other, f.base+"/admin/orgs/import/apply", url.Values{
		"csrf_token": {csrfFrom(t, otherBody)}, "token": {token}})
	if !strings.Contains(body, "選び直してください") {
		t.Errorf("another administrator applied the preview:\n%s", body)
	}
	if _, err := f.store.GetOrganizationByCode("team"); err == nil {
		t.Fatal("a foreign token wrote")
	}

	// The database moves under the preview: a fresh diff, not a
	// stale write. The new token then applies exactly once.
	o, _ := f.store.GetOrganization(f.a)
	o.SortOrder = 9
	if err := f.store.UpdateOrganizationFull(o); err != nil {
		t.Fatal(err)
	}
	_, body = postForm(t, admin, f.base+"/admin/orgs/import/apply", url.Values{
		"csrf_token": {csrf}, "token": {token}, "code": {"evil"}, "name": {"紛れ込み"}})
	if !strings.Contains(body, "差分を出し直した") || !strings.Contains(body, "表示順：9→0") {
		t.Fatalf("stale apply:\n%s", body)
	}
	if _, err := f.store.GetOrganizationByCode("team"); err == nil {
		t.Fatal("a stale preview wrote")
	}
	token = importToken(t, body)
	_, body = postForm(t, admin, f.base+"/admin/orgs/import/apply", url.Values{
		"csrf_token": {csrf}, "token": {token}, "code": {"evil"}, "name": {"紛れ込み"}})
	if !strings.Contains(body, "取り込みました。新規 2・変更 1・変更なし 0") {
		t.Fatalf("result:\n%s", body)
	}
	team, err := f.store.GetOrganizationByCode("team")
	division, _ := f.store.GetOrganizationByCode("division")
	if err != nil || team.ParentID != division.ID {
		t.Errorf("team %+v %v", team, err)
	}
	if _, err := f.store.GetOrganizationByCode("evil"); err == nil {
		t.Error("a tampered hidden field was honoured")
	}
	_, body = postForm(t, admin, f.base+"/admin/orgs/import/apply", url.Values{
		"csrf_token": {csrf}, "token": {token}})
	if !strings.Contains(body, "選び直してください") {
		t.Errorf("the preview applied twice:\n%s", body)
	}

	// And an expired preview applies nothing.
	_, body = uploadCSV(t, admin, f.base+"/admin/orgs/import", csrf,
		"code,name,parent_code,sort_order,active\nlate,遅い課,,0,1\n")
	token = importToken(t, body)
	f.srv.imports.mu.Lock()
	preview := f.srv.imports.m[token]
	preview.expires = time.Now().Add(-time.Minute)
	f.srv.imports.m[token] = preview
	f.srv.imports.mu.Unlock()
	_, body = postForm(t, admin, f.base+"/admin/orgs/import/apply", url.Values{
		"csrf_token": {csrf}, "token": {token}})
	if !strings.Contains(body, "有効期限が切れた") {
		t.Errorf("expired preview:\n%s", body)
	}
	if _, err := f.store.GetOrganizationByCode("late"); err == nil {
		t.Fatal("an expired preview wrote")
	}
}
