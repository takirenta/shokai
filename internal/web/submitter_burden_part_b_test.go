package web

import (
	"html"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"shokai/internal/model"
)

// Submitter burden, part B: the one-field paste, the remembered
// route, explicit replacement on a return, and a receipt that says
// what was fixed without carrying private references into chat.

func TestPastedReferenceClassification(t *testing.T) {
	for _, tc := range []struct {
		raw, selected string
		doc, loc      string
		route         string
	}{
		{"福環第123号", model.ReferenceApprovalSystem, "福環第123号", "", model.ReferenceApprovalSystem},
		{"DOC:2026-1", model.ReferenceEmail, "DOC:2026-1", "", model.ReferenceEmail},
		{"A/2026/123", model.ReferenceApprovalSystem, "A/2026/123", "", model.ReferenceApprovalSystem},
		{"  決裁-9  ", model.ReferenceApprovalSystem, "決裁-9", "", model.ReferenceApprovalSystem},
		{"https://example.jp/docs/1", model.ReferenceNationalSystem, "", "https://example.jp/docs/1", model.ReferenceNationalSystem},
		{`\\server\share\a.xlsx`, "", "", `\\server\share\a.xlsx`, model.ReferenceSharedFolder},
		// The shape settles a UNC path, whatever was selected.
		{`\\server\share\a.xlsx`, model.ReferenceApprovalSystem, "", `\\server\share\a.xlsx`, model.ReferenceSharedFolder},
		{`"\\server\share\my file.xlsx"`, "", "", `\\server\share\my file.xlsx`, model.ReferenceSharedFolder},
		{"file://server/share/a.xlsx", "", "", "file://server/share/a.xlsx", model.ReferenceSharedFolder},
	} {
		ref, err := parsePastedReference(tc.raw, tc.selected)
		if err != nil || ref == nil {
			t.Errorf("%q: %v", tc.raw, err)
			continue
		}
		if ref.DocumentNumber != tc.doc || ref.Location != tc.loc || ref.Route != tc.route || ref.SHA256 != "" {
			t.Errorf("%q: %+v", tc.raw, *ref)
		}
	}
	// Path- and URL-shaped pastes go through the existing location
	// validation; none is quietly filed as a document number.
	for _, raw := range []string{
		`C:\tmp\a.xlsx`, "javascript:alert(1)", "ftp://x/a", "/share/a.xlsx",
		`\\server`, "https://user:pass@example.jp/a", "https://example.jp/a b",
		"DOC-1\nDOC-2",
	} {
		if ref, err := parsePastedReference(raw, model.ReferenceApprovalSystem); err == nil {
			t.Errorf("accepted %q as %+v", raw, ref)
		}
	}
	// No route and no unambiguous shape: ask, do not guess.
	for _, raw := range []string{"決裁-1", "https://example.jp/a"} {
		if _, err := parsePastedReference(raw, ""); err == nil {
			t.Errorf("no-route %q accepted", raw)
		}
	}
	if ref, err := parsePastedReference("  ", ""); ref != nil || err != nil {
		t.Errorf("empty paste: %v %v", ref, err)
	}
}

func TestSubmitterPasteFlow(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseTo(t, "貼り付け調査", "b", "c")
	path := answerPath(id, rec["b"].ID)

	_, body := get(t, f.cl["b"], f.base+path)
	for _, s := range []string{`name="paste_reference"`, "autofocus", "Ctrl/Cmd+Enter",
		"Enterを押すと送信せず提出ボタンへ移ります", "data-manual-references", "詳細入力"} {
		if !strings.Contains(body, s) {
			t.Errorf("fresh screen missing %q", s)
		}
	}
	if strings.Contains(body, "data-route-default") || strings.Contains(body, "data-manual-references open") {
		t.Fatal("fresh screen invented a default or unfolded the manual rows")
	}

	// One field and a route: the whole ordinary submission.
	code, body := f.post(t, "b", path, url.Values{
		"paste_reference": {"SECRET-DOC-1"}, "paste_route": {model.ReferenceApprovalSystem}})
	want(t, "paste submit", code, 200, body)
	subs, _ := f.store.ListSubmissionsForRecipient(rec["b"].ID)
	if len(subs) != 1 || len(subs[0].Links) != 1 || subs[0].Links[0].DocumentNumber != "SECRET-DOC-1" ||
		subs[0].Links[0].Route != model.ReferenceApprovalSystem || len(subs[0].Files) != 0 {
		t.Fatalf("pasted submission %+v", subs)
	}
	if _, err := os.Stat(filepath.Dir(f.store.AttachmentFilePath(id, "x"))); !os.IsNotExist(err) {
		t.Fatalf("paste created bytes: %v", err)
	}
	// The receipt: what was fixed, a correction path that is a new
	// version (never an undo), and copy text without the reference.
	for _, s := range []string{"記録しました", "第1版を固定しました", "決裁・承認システム",
		`href="#submission-correction"`, "新しい版で訂正", "変更も削除もできません", "data-receipt-copy"} {
		if !strings.Contains(body, s) {
			t.Errorf("receipt missing %q", s)
		}
	}
	if strings.Contains(body, "autofocus") {
		t.Fatal("receipt page autofocuses the paste field")
	}
	m := regexp.MustCompile(`(?s)id="receipt-text" readonly[^>]*>(.*?)</textarea>`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no receipt text")
	}
	text := html.UnescapeString(m[1])
	c, _ := f.store.GetCase(id)
	for _, s := range []string{c.UID(), "貼り付け調査", "廃棄物対策課", "第1版", "決裁・承認システム"} {
		if !strings.Contains(text, s) {
			t.Errorf("receipt text missing %q: %s", s, text)
		}
	}
	if strings.Contains(text, "SECRET-DOC-1") {
		t.Fatalf("receipt text carries the document number: %s", text)
	}

	// Next case: the route is remembered and explained; the number
	// is nowhere on the screen.
	id2, rec2 := f.caseTo(t, "次の調査", "b")
	_, body = get(t, f.cl["b"], f.base+answerPath(id2, rec2["b"].ID))
	if !strings.Contains(body, "data-route-default") || !strings.Contains(body, "覚えているのは経路だけ") ||
		!strings.Contains(body, `<option value="approval_system" selected>`) {
		t.Fatal("remembered route not prefilled and explained")
	}
	if strings.Contains(body, "SECRET-DOC-1") {
		t.Fatal("past document number remembered")
	}
	// A UNC paste is a shared folder even against the remembered route.
	code, body = f.post(t, "b", answerPath(id2, rec2["b"].ID), url.Values{
		"paste_reference": {`\\server\share\b.xlsx`}, "paste_route": {model.ReferenceApprovalSystem}})
	want(t, "UNC paste", code, 200, body)
	subs, _ = f.store.ListSubmissionsForRecipient(rec2["b"].ID)
	if subs[0].Links[0].Route != model.ReferenceSharedFolder || subs[0].Links[0].Location == "" {
		t.Fatalf("UNC route %+v", subs[0].Links[0])
	}

	// A proxy screen never autofocuses past the received facts.
	_, body = get(t, f.cl["a"], f.base+answerPath(id, rec["c"].ID)+"?proxy=1")
	if strings.Contains(body, "autofocus") {
		t.Fatal("proxy screen autofocuses the paste field")
	}
}

func TestSubmitterPasteConflictsAndReturn(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseTo(t, "競合と差し戻し", "b")
	path := answerPath(id, rec["b"].ID)
	keep := func() []string {
		subs, _ := f.store.ListSubmissionsForRecipient(rec["b"].ID)
		var out []string
		for _, l := range subs[len(subs)-1].Links {
			out = append(out, itoa(l.ID))
		}
		return out
	}
	latest := func() model.Submission {
		subs, _ := f.store.ListSubmissionsForRecipient(rec["b"].ID)
		return subs[len(subs)-1]
	}

	// The same thing in the paste field and a manual row: an error,
	// nothing recorded, typing kept, no autofocus over the error.
	code, body := f.post(t, "b", path, url.Values{
		"paste_reference": {"DOC-X"}, "paste_route": {model.ReferenceApprovalSystem},
		"ref_route": {model.ReferenceApprovalSystem}, "ref_document_number": {"DOC-X"}})
	want(t, "paste/manual duplicate", code, 400, body)
	if subs, _ := f.store.ListSubmissionsForRecipient(rec["b"].ID); len(subs) != 0 {
		t.Fatal("duplicate recorded")
	}
	if !strings.Contains(body, `value="DOC-X"`) || strings.Contains(body, "autofocus") ||
		!strings.Contains(body, "data-manual-references open") {
		t.Fatal("error re-render lost typing, autofocused, or refolded the manual rows")
	}
	// Different things are two references, both recorded.
	code, body = f.post(t, "b", path, url.Values{
		"paste_reference": {"DOC-X"}, "paste_route": {model.ReferenceApprovalSystem},
		"ref_route": {model.ReferenceEmail}, "ref_document_number": {"MAIL-Y"}})
	want(t, "paste plus manual", code, 200, body)
	if len(latest().Links) != 2 {
		t.Fatalf("two references %+v", latest().Links)
	}

	// A return: the reason is prominent, replacement is the visible
	// starting choice, and the checked keep boxes do not smuggle
	// the old references into the corrected version.
	f.post(t, "a", statusPath(id, rec["b"].ID), url.Values{"status": {"reviewing"}})
	f.post(t, "a", statusPath(id, rec["b"].ID), url.Values{"status": {"returned"}, "reason": {"表2が古いです"}})
	_, body = get(t, f.cl["b"], f.base+path)
	if !strings.Contains(body, "data-return-reason") || !strings.Contains(body, "差し戻されています") ||
		!strings.Contains(body, "表2が古いです") ||
		!strings.Contains(body, `value="replace_links" checked`) {
		t.Fatal("return reason or replacement default missing")
	}
	if strings.Index(body, "data-return-reason") > strings.Index(body, `name="paste_reference"`) {
		t.Fatal("return reason is below the paste field")
	}
	code, body = f.post(t, "b", path, url.Values{
		"submission_set": {"1"}, "keep_link_id": keep(),
		"paste_reference": {"DOC-FIXED"}, "paste_route": {model.ReferenceApprovalSystem},
		"paste_disposition": {"replace_links"}})
	want(t, "returned replacement", code, 200, body)
	if v := latest(); v.Version != 2 || len(v.Links) != 1 || v.Links[0].DocumentNumber != "DOC-FIXED" {
		t.Fatalf("replaced set %+v", v)
	}

	// Addition mode refuses what a kept reference already names,
	// then adds a different one beside the carried set.
	code, _ = f.post(t, "b", path, url.Values{
		"submission_set": {"1"}, "keep_link_id": keep(),
		"paste_reference": {"DOC-FIXED"}, "paste_route": {model.ReferenceApprovalSystem},
		"paste_disposition": {"add"}})
	if code != 400 || latest().Version != 2 {
		t.Fatalf("kept duplicate %d v%d", code, latest().Version)
	}
	code, body = f.post(t, "b", path, url.Values{
		"submission_set": {"1"}, "keep_link_id": keep(),
		"paste_reference": {"DOC-EXTRA"}, "paste_route": {model.ReferenceApprovalSystem},
		"paste_disposition": {"add"}})
	want(t, "addition", code, 200, body)
	if v := latest(); len(v.Links) != 2 || !v.Links[0].Carried {
		t.Fatalf("added set %+v", v.Links)
	}

	// An empty paste field makes the radio inert: the checkboxes
	// alone govern, exactly as before this round.
	code, body = f.post(t, "b", path, url.Values{
		"submission_set": {"1"}, "keep_link_id": keep(), "paste_disposition": {"replace_links"}})
	want(t, "empty paste, replace radio", code, 200, body)
	if v := latest(); len(v.Links) != 2 {
		t.Fatalf("empty paste dropped the set %+v", v.Links)
	}
}
