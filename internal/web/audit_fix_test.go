package web

import (
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"shokai/internal/model"
)

func TestAuditFixCSVFilenameCSRF(t *testing.T) {
	for in, want := range map[string]string{"=1+1": "'=1+1", " +cmd": "' +cmd", "@x": "'@x", "-12.5": "-12.5", "+3": "+3", "2026": "2026", "通常": "通常"} {
		if got := safeCSVCell(in); got != want {
			t.Errorf("%q=%q want %q", in, got, want)
		}
	}
	for _, n := range []string{"CON.txt", "a\u202etxt.pdf", strings.Repeat("あ", 201) + ".txt"} {
		if validUploadFileName(n) == nil {
			t.Errorf("filename %q accepted", n)
		}
	}
	r := &http.Request{URL: &url.URL{RawQuery: "csrf_token=tok"}, PostForm: url.Values{}}
	if validCSRF(r, "tok") {
		t.Fatal("query CSRF accepted")
	}
	r.PostForm.Set("csrf_token", "tok")
	if !validCSRF(r, "tok") {
		t.Fatal("post CSRF rejected")
	}
	r.PostForm = url.Values{"title": {strings.Repeat("あ", 501)}}
	if validFieldLengths(r) {
		t.Fatal("field length")
	}
}

func TestAuditFixLimiterPreviewSanitize(t *testing.T) {
	l := newLoginLimiter()
	var wg sync.WaitGroup
	ok := make(chan bool, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); ok <- l.reserve("a|x") }()
	}
	wg.Wait()
	close(ok)
	n := 0
	for v := range ok {
		if v {
			n++
		}
	}
	if n != loginMaxFailures {
		t.Fatalf("reserved %d", n)
	}
	p := &importPreviews{}
	old, _ := p.put(importPreview{kind: "users", actorID: 1, session: "s"})
	newTok, _ := p.put(importPreview{kind: "users", actorID: 1, session: "s"})
	if _, ok := p.get(old, "users", 1, "s"); ok {
		t.Fatal("old preview valid")
	}
	if _, ok := p.get(newTok, "users", 1, "s"); !ok {
		t.Fatal("new preview invalid")
	}
	e := sanitizeAuditEntry(model.AuditEntry{Action: "case.extension_request", Detail: "秘密理由"}, nil)
	if strings.Contains(e.Detail, "秘密") {
		t.Fatal("extension leak")
	}
	e = sanitizeAuditEntry(model.AuditEntry{Action: "attachment.upload", Detail: "秘密.txt"}, []string{"秘密.txt"})
	if strings.Contains(e.Detail, "秘密.txt") {
		t.Fatal("deleted leak")
	}
	j := toAttachmentJSON(model.Attachment{ID: 1, CaseID: 2, FileName: "秘密.txt", StorageName: "x", SHA256: "y", DeletedAt: time.Now()})
	if j.FileName != "" || j.StorageName != "" || j.SHA256 != "" {
		t.Fatal("deleted JSON")
	}
	c := model.Case{OwnerOrgID: 1, SenderOrgID: 1, OwnerUserID: 9}
	if canManageWatchers(model.User{ID: 9, OrgID: 2, Role: model.RoleStaff}, c) {
		t.Fatal("old owner watchers")
	}
}
