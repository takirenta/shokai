package web

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

func TestCaseAbsoluteURL(t *testing.T) {
	mk := func(host string, tlsOn bool, forwarded string) *http.Request {
		r := httptest.NewRequest("GET", "/cases/7", nil)
		r.Host = host
		if tlsOn {
			r.TLS = &tls.ConnectionState{}
		}
		if forwarded != "" {
			r.Header.Set("X-Forwarded-Host", forwarded)
			r.Header.Set("X-Forwarded-Proto", "https")
		}
		return r
	}
	cases := []struct {
		r    *http.Request
		want string
	}{
		{mk("shokai.intranet:8080", false, ""), "http://shokai.intranet:8080/cases/7"},
		{mk("shokai.example.jp", true, ""), "https://shokai.example.jp/cases/7"},
		{mk("[::1]:8080", false, ""), "http://[::1]:8080/cases/7"},
		// Proxy headers are not trusted anywhere in this app.
		{mk("shokai.intranet", false, "evil.example.jp"), "http://shokai.intranet/cases/7"},
		// Hosts that do not parse back to themselves fall back.
		{mk("", false, ""), "/cases/7"},
		{mk("user@evil.example.jp", false, ""), "/cases/7"},
		{mk("evil.example.jp/path", false, ""), "/cases/7"},
		{mk("bad host", false, ""), "/cases/7"},
		{mk("host:notaport", false, ""), "/cases/7"},
	}
	for _, c := range cases {
		if got := caseAbsoluteURL(c.r, 7); got != c.want {
			t.Errorf("host %q: got %q want %q", c.r.Host, got, c.want)
		}
	}
}

func TestBuildHandoffTexts(t *testing.T) {
	// External outgoing: an internal record note, never an
	// invitation for the counterparty to log in.
	ext := model.Case{ID: 5, Kind: model.CaseKindExternalOutgoing, Direction: model.DirectionOutgoing,
		Title: "取引先調査", Status: model.CaseSent, Deadline: "2027-01-31", ResponseMethod: model.ResponseFile}
	h := buildHandoffTexts(ext, []model.Recipient{
		{OrgName: "甲社", Status: model.RecipientSent, AssignedUserName: "SECRET-ASSIGNEE"},
		{OrgName: "乙社", Status: model.RecipientDone},
	}, "http://intranet/cases/5")
	for _, want := range []string{"取引先調査", "SHK-000005", "2027-01-31", "http://intranet/cases/5", "ログインしません", "代理記録"} {
		if !strings.Contains(h.Announcement, want) {
			t.Errorf("external announcement missing %q:\n%s", want, h.Announcement)
		}
	}
	if h.ExternalOK {
		t.Error("external outgoing must be flagged internal-only")
	}
	if !strings.Contains(h.Reminder, "甲社（送付済（未回答））") || strings.Contains(h.Reminder, "乙社") {
		t.Errorf("reminder recipients:\n%s", h.Reminder)
	}
	if strings.Contains(h.Announcement+h.Reminder, "SECRET-ASSIGNEE") {
		t.Error("assigned user leaked into handoff text")
	}

	// Incoming carries sender and both deadlines; nobody missing
	// means no reminder text at all.
	in := model.Case{ID: 6, Kind: model.CaseKindExternalIncoming, Direction: model.DirectionIncoming,
		Title: "監査対応", Status: model.CaseInProgress, Deadline: "2027-02-15", InternalDeadline: "2027-02-05",
		SenderOrgName: "監査法人", Description: "証憑をそろえてください", ResponseMethod: model.ResponseFile}
	h = buildHandoffTexts(in, []model.Recipient{{OrgName: "経理課", Status: model.RecipientAnswered}}, "/cases/6")
	for _, want := range []string{"監査法人", "内部期限：2027-02-05", "外部への提出期限：2027-02-15", "証憑をそろえてください"} {
		if !strings.Contains(h.Announcement, want) {
			t.Errorf("incoming announcement missing %q:\n%s", want, h.Announcement)
		}
	}
	if h.Reminder != "" || h.Missing != 0 {
		t.Errorf("reminder should be empty: %q", h.Reminder)
	}

	// A draft says so before anyone pastes it.
	draft := model.Case{ID: 7, Kind: model.CaseKindInternal, Direction: model.DirectionOutgoing,
		Title: "下書き案件", Status: model.CaseDraft, ResponseMethod: model.ResponseForm}
	h = buildHandoffTexts(draft, []model.Recipient{{OrgName: "営業チーム", Status: model.RecipientNotSent}}, "/cases/7")
	if !strings.Contains(h.Announcement, "まだ下書き") || !strings.Contains(h.Announcement, "画面入力") || h.Reminder != "" {
		t.Errorf("draft handoff:\n%s / %q", h.Announcement, h.Reminder)
	}
}

func TestFastCreationSubmissionAndHandoff(t *testing.T) {
	t.Setenv("SHOKAI_DEV_AUTH", "")
	st, _ := store.Open(filepath.Join(t.TempDir(), "x.db"))
	defer st.Close()
	hash, _ := auth.HashPassword(testPassword)
	org := func(name, code, kind string) int64 {
		id, err := st.CreateOrganizationFull(model.Organization{Name: name, Code: code, Kind: kind, Active: true})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a, b, cOrg, d := org("企画部門", "plan", "internal"), org("営業チーム", "sales", "internal"),
		org("大阪支店", "osaka", "internal"), org("監査拠点", "audit", "internal")
	org("監査法人", "firm", "external")
	users := map[string]int64{}
	for _, u := range []struct {
		org         int64
		name, email string
	}{{a, "owner", "a@x.jp"}, {b, "bee", "b@x.jp"}, {cOrg, "cee", "c@x.jp"}, {d, "watcher", "d@x.jp"}} {
		users[u.email], _ = st.CreateUser(u.org, u.name, u.email, model.RoleStaff, hash, false)
	}
	srv, _ := New(st)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	login := func(email string) *http.Client {
		jar, _ := cookiejar.New(nil)
		cl := &http.Client{Jar: jar}
		_, body := get(t, cl, ts.URL+"/login")
		tok := csrfFieldRe.FindStringSubmatch(body)[1]
		resp, _ := cl.PostForm(ts.URL+"/login", url.Values{"login_id": {email}, "password": {testPassword}, "csrf_token": {tok}})
		resp.Body.Close()
		return cl
	}
	owner, bee, cee, watcher := login("a@x.jp"), login("b@x.jp"), login("c@x.jp"), login("d@x.jp")
	token := func(cl *http.Client) string {
		_, body := get(t, cl, ts.URL+"/cases")
		return csrfFieldRe.FindStringSubmatch(body)[1]
	}
	type upload struct{ field, name, body string }
	postMultipart := func(cl *http.Client, path string, fields url.Values, files []upload) (int, string) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("csrf_token", token(cl))
		for k, vs := range fields {
			for _, v := range vs {
				_ = mw.WriteField(k, v)
			}
		}
		for _, f := range files {
			w, _ := mw.CreateFormFile(f.field, f.name)
			_, _ = w.Write([]byte(f.body))
		}
		mw.Close()
		req, _ := http.NewRequest("POST", ts.URL+path, &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		x, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(x)
	}

	// The create screen: common path first, organization-neutral
	// wording, picker hooks, templates, optional fields folded away.
	_, body := get(t, owner, ts.URL+"/cases/new?kind=internal")
	for _, want := range []string{
		`enctype="multipart/form-data"`, "部門・課・チーム・支店・拠点など",
		"data-recipient-picker", "data-recipient-search", "data-recipient-select-visible",
		"data-recipient-clear", "data-recipient-count", "data-recipient-item",
		`name="recipient_org_id"`, `name="template_files"`, "data-optional-fields",
		"根拠・参考（任意。規程・契約・依頼文書・法令など）", "文書・依頼番号（任意）",
		"承認者（記録のみ）", "承認手続きは既存の仕組みで", `name="as_draft"`,
		"表示中をすべて選択",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("case_new missing %q", want)
		}
	}
	order := []string{`name="response_method"`, `name="title"`, `name="deadline"`,
		"data-recipient-picker", `name="template_files"`, `name="description"`, "data-optional-fields"}
	for i := 1; i < len(order); i++ {
		if strings.Index(body, order[i-1]) > strings.Index(body, order[i]) {
			t.Errorf("create order: %s should come before %s", order[i-1], order[i])
		}
	}
	if strings.Index(body, `name="as_draft"`) < strings.Index(body, "</details>") {
		t.Error("draft checkbox must stay outside the optional details")
	}

	_, body = get(t, owner, ts.URL+"/cases/new?kind=external_incoming")
	if strings.Index(body, `name="internal_deadline"`) > strings.Index(body, `name="sender_org_id"`) ||
		strings.Index(body, `name="sender_org_id"`) > strings.Index(body, "data-recipient-picker") ||
		!strings.Contains(body, "担当部署（複数選択可）") {
		t.Error("incoming create order/labels")
	}

	base := url.Values{"kind": {"internal"}, "response_method": {"file"},
		"title": {"四半期の売上集計"}, "deadline": {"2027-01-20"},
		"description": {"様式に記入して提出してください"}, "recipient_org_id": {itoa(b), itoa(cOrg)}}
	clone := func() url.Values {
		v := url.Values{}
		for k, vs := range base {
			v[k] = append([]string{}, vs...)
		}
		return v
	}
	// A bad template (extension, magic, or count) creates no case.
	if code, _ := postMultipart(owner, "/cases", clone(),
		[]upload{{"template_files", "ok.csv", "a\n"}, {"template_files", "bad.exe", "x"}}); code != 400 {
		t.Fatalf("exe template %d", code)
	}
	if code, _ := postMultipart(owner, "/cases", clone(),
		[]upload{{"template_files", "sneaky.csv", "MZ-not-a-csv"}}); code != 400 {
		t.Fatalf("magic template %d", code)
	}
	var many []upload
	for i := 0; i < 11; i++ {
		many = append(many, upload{"template_files", fmt.Sprintf("f%d.csv", i), "x"})
	}
	if code, _ := postMultipart(owner, "/cases", clone(), many); code != 400 {
		t.Fatalf("11 templates %d", code)
	}
	if cases, _ := st.ListCases("", a, users["a@x.jp"]); len(cases) != 0 {
		t.Fatalf("rejected templates created cases: %+v", cases)
	}

	// Creation with templates attached in the same request.
	code, body := postMultipart(owner, "/cases", clone(),
		[]upload{{"template_files", "様式.csv", "項目,値\n"}, {"template_files", "記入例.txt", "example"}})
	if code != 200 || !strings.Contains(body, "様式.csv") || !strings.Contains(body, "記入例.txt") || !strings.Contains(body, "案件作成時") {
		t.Fatalf("create with templates %d", code)
	}
	cases, _ := st.ListCases("", a, users["a@x.jp"])
	if len(cases) != 1 {
		t.Fatalf("cases %+v", cases)
	}
	caseID := cases[0].ID
	atts, _ := st.ListAttachments(caseID)
	if len(atts) != 2 {
		t.Fatalf("attachments %+v", atts)
	}
	for _, att := range atts {
		if att.FileName == "様式.csv" {
			if code, got := get(t, bee, fmt.Sprintf("%s/cases/%d/attachments/%d/download", ts.URL, caseID, att.ID)); code != 200 || got != "項目,値\n" {
				t.Fatalf("template download %d %q", code, got)
			}
		}
	}
	// Old plain urlencoded posts keep working.
	v := clone()
	v.Set("title", "従来形式の案件")
	v.Set("csrf_token", token(owner))
	resp, err := owner.PostForm(ts.URL+"/cases", v)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("urlencoded create %v %v", resp, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	_, _ = st.AddWatcher(caseID, users["d@x.jp"], users["a@x.jp"])
	recs, _ := st.ListRecipients(caseID)
	var recB, recC model.Recipient
	for _, r := range recs {
		if r.OrgID == b {
			recB = r
		} else {
			recC = r
		}
	}

	// Reference-standard screen: local hashing input has no name,
	// and there is no named submission-file input at all.
	_, body = get(t, bee, fmt.Sprintf("%s/cases/%d/recipients/%d/answer", ts.URL, caseID, recB.ID))
	for _, want := range []string{"data-reference-row", "data-reference-drop", "data-reference-file",
		`name="ref_route"`, `name="ref_document_number"`, `name="ref_sha256"`,
		`closest("[data-no-shortcuts]")`, "crypto.subtle.digest", "実体はアップロードされません",
		"サーバは実体を受け取っていないため", "内容未固定", "提出を記録する"} {
		if !strings.Contains(body, want) {
			t.Errorf("submission missing %q", want)
		}
	}
	if strings.Contains(body, `name="files"`) || strings.Contains(body, `data-reference-file" name=`) {
		t.Fatal("reference screen has a named submission file input")
	}

	secretBody := "SECRET-BODY,1\n"
	secretSum := sha256.Sum256([]byte(secretBody))
	code, _ = postMultipart(bee, fmt.Sprintf("/cases/%d/recipients/%d/answer", caseID, recB.ID),
		url.Values{"note": {"SECRET-NOTE"}, "ref_route": {"approval_system"},
			"ref_document_number": {"SECRET.xlsx"}, "ref_file_name": {"SECRET-answer.csv"},
			"ref_size": {fmt.Sprint(len(secretBody))}, "ref_sha256": {hex.EncodeToString(secretSum[:])}}, nil)
	if code != 200 {
		t.Fatalf("submit %d", code)
	}
	sum := sha256.Sum256([]byte(secretBody))

	textarea := func(page, id string) string {
		m := regexp.MustCompile(`(?s)id="` + id + `" readonly>(.*?)</textarea>`).FindStringSubmatch(page)
		if m == nil {
			return ""
		}
		return html.UnescapeString(m[1])
	}
	_, body = get(t, owner, fmt.Sprintf("%s/cases/%d", ts.URL, caseID))
	announcement, reminder := textarea(body, "handoff-announcement"), textarea(body, "handoff-reminder")
	if announcement == "" || reminder == "" {
		t.Fatal("manager handoff texts missing")
	}
	for _, want := range []string{"四半期の売上集計", cases[0].UID(), "2027-01-20",
		fmt.Sprintf("%s/cases/%d", ts.URL, caseID), "様式に記入して提出してください", "ファイル提出", "実際の既存経路で提出", "Shokaiは提出ファイルの実体を受け取りません"} {
		if !strings.Contains(announcement, want) {
			t.Errorf("announcement missing %q:\n%s", want, announcement)
		}
	}
	if !strings.Contains(reminder, "大阪支店（送付済（未回答））") || strings.Contains(reminder, "営業チーム") {
		t.Errorf("reminder recipients:\n%s", reminder)
	}
	// The manager page itself legitimately shows the submission;
	// the copied texts must not.
	for _, secret := range []string{"SECRET-answer", "SECRET-NOTE", "SECRET.xlsx", "SECRET-BODY", hex.EncodeToString(sum[:])} {
		if strings.Contains(announcement+reminder, secret) {
			t.Errorf("handoff text leaks %q", secret)
		}
	}
	if !strings.Contains(body, "data-copy-target") || !strings.Contains(body, "navigator.clipboard") {
		t.Error("copy buttons missing")
	}
	// Recipients and watchers get no management text.
	for _, cl := range []*http.Client{bee, cee, watcher} {
		_, page := get(t, cl, fmt.Sprintf("%s/cases/%d", ts.URL, caseID))
		if strings.Contains(page, "data-handoff") || strings.Contains(page, "handoff-announcement") {
			t.Error("handoff section shown to non-manager")
		}
	}

	// Once everyone is in, the reminder folds to a plain note.
	postMultipart(cee, fmt.Sprintf("/cases/%d/recipients/%d/answer", caseID, recC.ID),
		url.Values{"ref_route": {"email"}, "ref_document_number": {"大阪-1"}, "ref_file_name": {"osaka.csv"}}, nil)
	_, body = get(t, owner, fmt.Sprintf("%s/cases/%d", ts.URL, caseID))
	if !strings.Contains(body, "data-handoff-no-reminder") || textarea(body, "handoff-reminder") != "" {
		t.Error("empty reminder should be a note, not a textarea")
	}
}

// A database failure after the files were written (here: the case
// row does not exist, so the foreign key rejects the insert) must
// leave no files behind.
func TestAttachCreatedCaseFilesRollsBack(t *testing.T) {
	dir := t.TempDir()
	st, _ := store.Open(filepath.Join(dir, "x.db"))
	defer st.Close()
	srv := &Server{store: st}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, name := range []string{"a.csv", "b.txt"} {
		w, _ := mw.CreateFormFile("template_files", name)
		_, _ = w.Write([]byte("x\n"))
	}
	mw.Close()
	r := httptest.NewRequest("POST", "/cases", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		t.Fatal(err)
	}
	if err := srv.attachCreatedCaseFiles(999999, 0, model.AttachmentTemplate, r.MultipartForm.File["template_files"]); err == nil {
		t.Fatal("expected failure")
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(st.AttachmentFilePath(999999, "x")), "*"))
	if len(left) != 0 {
		t.Fatalf("files left behind: %v", left)
	}
}
