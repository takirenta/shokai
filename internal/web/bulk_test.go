package web

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"shokai/internal/auth"
	"shokai/internal/model"
)

// Bulk work, common notices and template marking over HTTP: the bulk
// actions are the single-row rules applied to many rows or none,
// notices reach unfinished units without touching private Q&A, and
// a template replacement leaves the old form labelled, not gone.

func ids(recs ...model.Recipient) []string {
	var out []string
	for _, r := range recs {
		out = append(out, fmt.Sprint(r.ID))
	}
	return out
}

func (f *excFixture) submitRow(t *testing.T, rec model.Recipient, status string) {
	t.Helper()
	if _, err := f.store.CreateSubmission(rec.ID, f.user["a"], "", false, nil,
		[]model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{Location: "https://example.jp/x.xlsx"}}}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateRecipientStatus(rec.ID, status); err != nil {
		t.Fatal(err)
	}
}

func (f *excFixture) statusOf(t *testing.T, id int64) model.Recipient {
	t.Helper()
	r, err := f.store.GetRecipient(id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (f *excFixture) noticesOf(userID int64, kind string) int {
	ns, _ := f.store.ListNotifications(userID, 100)
	n := 0
	for _, x := range ns {
		if x.Kind == kind {
			n++
		}
	}
	return n
}

func TestBulkStatusRulesAndHistory(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseTo(t, "一括の照会", "b", "c", "d", "e")
	f.submitRow(t, rec["b"], model.RecipientAnswered)
	f.submitRow(t, rec["c"], model.RecipientAnswered)
	_ = f.store.SetRecipientStatusWithReason(rec["e"].ID, model.RecipientNotApplicable, "施設なし", f.user["e"])
	path := fmt.Sprintf("/cases/%d/recipients/bulk-status", id)
	bulk := func(who, status, reason string, rows ...model.Recipient) (int, string) {
		v := url.Values{"status": {status}, "confirm": {"1"}, "recipient_id": ids(rows...)}
		if reason != "" {
			v.Set("reason", reason)
		}
		return f.post(t, who, path, v)
	}

	// Authority, confirmation, and the closed action set.
	if code, _ := bulk("b", "reviewing", "", rec["b"]); code != 404 {
		t.Fatalf("recipient bulk %d", code)
	}
	code, body := f.post(t, "a", path, url.Values{"status": {"reviewing"}, "recipient_id": ids(rec["b"])})
	want(t, "no confirmation", code, 400, body)
	for _, st := range []string{"returned", "not_applicable", "excluded", "sent"} {
		if code, _ := bulk("a", st, "理由", rec["b"]); code != 400 {
			t.Fatalf("bulk %s allowed", st)
		}
	}
	if code, _ := f.post(t, "a", path, url.Values{"status": {"reviewing"}, "confirm": {"1"},
		"recipient_id": {fmt.Sprint(rec["b"].ID), fmt.Sprint(rec["b"].ID)}}); code != 400 {
		t.Fatalf("duplicate id %d", code)
	}

	// One ineligible row refuses the whole action: d has not
	// submitted, so neither row starts reviewing.
	code, body = bulk("a", "reviewing", "", rec["b"], rec["d"])
	want(t, "review unsubmitted", code, 400, body)
	if f.statusOf(t, rec["b"].ID).Status != model.RecipientAnswered {
		t.Fatal("partial bulk review applied")
	}
	code, body = bulk("a", "reviewing", "", rec["b"], rec["c"])
	want(t, "bulk review", code, 200, body)

	// Completion: a no-submission row needs the reason, an exception
	// row refuses everything, and the reason lands only on the row
	// that needed it.
	code, body = bulk("a", "done", "", rec["c"], rec["d"])
	want(t, "empty completion without reason", code, 400, body)
	code, body = bulk("a", "done", "理由", rec["c"], rec["d"], rec["e"])
	want(t, "exception in bulk", code, 400, body)
	if f.statusOf(t, rec["c"].ID).Status != model.RecipientReviewing {
		t.Fatal("partial bulk completion applied")
	}
	code, body = bulk("a", "done", "電話で該当分なしを確認", rec["c"], rec["d"])
	want(t, "bulk done", code, 200, body)
	if r := f.statusOf(t, rec["c"].ID); r.Status != model.RecipientDone || r.StatusReason != "" {
		t.Fatalf("submitted row %+v", r)
	}
	if r := f.statusOf(t, rec["d"].ID); r.Status != model.RecipientDone || r.StatusReason != "電話で該当分なしを確認" || r.StatusSetBy != f.user["a"] {
		t.Fatalf("empty row %+v", r)
	}
	if f.statusOf(t, rec["e"].ID).Status != model.RecipientNotApplicable {
		t.Fatal("exception row moved")
	}
	// One audit row per recipient, and completion notices as usual.
	logs, _ := f.store.ListAuditForCase(id)
	n := 0
	for _, e := range logs {
		if strings.Contains(e.Detail, "（一括）") {
			n++
		}
	}
	if n != 4 {
		t.Fatalf("bulk audit rows %d", n)
	}
	if f.noticesOf(f.user["c"], model.NotifyRecipientDone) != 1 || f.noticesOf(f.user["d"], model.NotifyRecipientDone) != 1 {
		t.Fatal("bulk done notifications")
	}
	// Already-done rows do not silently succeed a second time.
	if code, _ := bulk("a", "done", "理由", rec["c"]); code != 400 {
		t.Fatalf("done again %d", code)
	}

	// A terminal case takes no bulk work.
	id2, rec2 := f.caseTo(t, "終わった照会", "b")
	_ = f.store.SetCaseStatusWithReason(id2, model.CaseClosed, "締切", f.user["a"])
	code, _ = f.post(t, "a", fmt.Sprintf("/cases/%d/recipients/bulk-status", id2),
		url.Values{"status": {"done"}, "confirm": {"1"}, "reason": {"x"}, "recipient_id": ids(rec2["b"])})
	if code != 400 {
		t.Fatalf("terminal bulk %d", code)
	}
}

func TestBulkRemindersAndAllMissingRecompute(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseTo(t, "催促の照会", "b", "c", "d", "e")
	f.submitRow(t, rec["d"], model.RecipientAnswered)
	_ = f.store.SetRecipientStatusWithReason(rec["e"].ID, model.RecipientExcluded, "宛先誤り", f.user["a"])
	path := fmt.Sprintf("/cases/%d/recipients/bulk-remind", id)

	if code, _ := f.post(t, "b", path, url.Values{"confirm": {"1"}, "method": {"mail"}, "recipient_id": ids(rec["b"])}); code != 404 {
		t.Fatalf("recipient reminding %d", code)
	}
	if code, _ := f.post(t, "a", path, url.Values{"method": {"mail"}, "recipient_id": ids(rec["b"])}); code != 400 {
		t.Fatalf("unconfirmed reminder %d", code)
	}
	// An answered row in the selection refuses the whole record.
	code, body := f.post(t, "a", path, url.Values{"confirm": {"1"}, "method": {"mail"}, "recipient_id": ids(rec["b"], rec["d"])})
	want(t, "remind answered", code, 400, body)
	if st, _ := f.store.RecipientReminderStats(id); len(st) != 0 {
		t.Fatalf("partial reminders %+v", st)
	}
	code, body = f.post(t, "a", path, url.Values{"confirm": {"1"}, "method": {"phone"}, "note": {"金曜まで"}, "recipient_id": ids(rec["b"])})
	want(t, "selected reminder", code, 200, body)

	// The reminder text was copied while b and c were missing; c
	// submits before the record is posted, so all-missing must
	// recompute and record b only.
	f.submitRow(t, rec["c"], model.RecipientAnswered)
	code, body = f.post(t, "a", path, url.Values{"confirm": {"1"}, "method": {"mail"}, "scope": {"all_missing"}})
	want(t, "all missing", code, 200, body)
	st, _ := f.store.RecipientReminderStats(id)
	if st[rec["b"].ID].Count != 2 || st[rec["c"].ID].Count != 0 || st[rec["e"].ID].Count != 0 {
		t.Fatalf("reminder stats %+v", st)
	}
	// Nobody missing is an error, not a silent success.
	f.submitRow(t, rec["b"], model.RecipientAnswered)
	if code, _ := f.post(t, "a", path, url.Values{"confirm": {"1"}, "method": {"mail"}, "scope": {"all_missing"}}); code != 400 {
		t.Fatalf("empty all-missing %d", code)
	}
	// The copy-then-record form is on the manager's page.
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d", f.base, id))
	if strings.Contains(body, "data-reminder-record hidden") {
		t.Fatal("record form offered with nobody missing")
	}
	id2, _ := f.caseTo(t, "催促文の照会", "b")
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d", f.base, id2))
	for _, s := range []string{"data-reminder-record", "実際に連絡しました", "まとめて催促を記録する", "共通連絡"} {
		if !strings.Contains(body, s) {
			t.Fatalf("case page missing %q", s)
		}
	}
}

func TestCommonNoticeAndTemplateNotifications(t *testing.T) {
	f := newExcFixture(t)
	hash, _ := auth.HashPassword(testPassword)
	b2, _ := f.store.CreateUser(f.org["b"], "担当b2", "b2@x.jp", model.RoleStaff, hash, false)
	id, rec := f.caseTo(t, "共通連絡の照会", "b", "c", "d", "e")
	_ = f.store.AssignRecipientUser(rec["b"].ID, f.user["b"]) // valid assignee
	_ = f.store.AssignRecipientUser(rec["c"].ID, f.user["b"]) // stale: another unit's person
	f.submitRow(t, rec["d"], model.RecipientDone)
	_ = f.store.SetRecipientStatusWithReason(rec["e"].ID, model.RecipientNotApplicable, "施設なし", f.user["e"])
	_, _ = f.store.AddWatcher(id, f.user["w"], f.user["a"])
	if _, err := f.store.AddAssignmentComment(id, rec["b"].ID, f.user["a"], "THREAD-SECRET"); err != nil {
		t.Fatal(err)
	}

	if code, _ := f.post(t, "b", fmt.Sprintf("/cases/%d/notices", id), url.Values{"body": {"勝手な共通連絡"}}); code != 404 {
		t.Fatalf("recipient notice %d", code)
	}
	code, body := f.post(t, "a", fmt.Sprintf("/cases/%d/notices", id), url.Values{"body": {"記入例を差し替えます"}})
	want(t, "notice", code, 200, body)
	// Assignee only for b, workers for stale-assignee c, watcher yes,
	// done and 該当なし no.
	for user, wantN := range map[int64]int{f.user["b"]: 1, b2: 0, f.user["c"]: 1, f.user["d"]: 0, f.user["e"]: 0, f.user["w"]: 1} {
		if got := f.noticesOf(user, model.NotifyCommonNotice); got != wantN {
			t.Fatalf("notice notifications user %d = %d, want %d", user, got, wantN)
		}
	}
	// Watchers and other recipients see the notice, never the thread.
	for _, who := range []string{"w", "c"} {
		_, body = get(t, f.cl[who], fmt.Sprintf("%s/cases/%d", f.base, id))
		if !strings.Contains(body, "記入例を差し替えます") || !strings.Contains(body, "共通連絡（取りまとめ部署）") || strings.Contains(body, "THREAD-SECRET") {
			t.Fatalf("%s notice/thread visibility", who)
		}
	}
	// The notification does not copy the body (accident hiding later
	// must hide all of it), and the export carries the kind.
	ns, _ := f.store.ListNotifications(f.user["c"], 10)
	for _, n := range ns {
		if strings.Contains(n.Body, "記入例を差し替えます") {
			t.Fatal("notice body copied into notification")
		}
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/package.json", f.base, id))
	if !strings.Contains(body, `"kind": "notice"`) || strings.Contains(body, "THREAD-SECRET") {
		t.Fatal("package notice/thread")
	}

	// Templates: only the consolidating unit, current first, old
	// labelled with its reason, unfinished units notified.
	up := func(who string, fields url.Values, name string) (int, string) {
		return f.upload(t, who, fmt.Sprintf("/cases/%d/attachments", id), fields, []excFile{{"file", name, "項目,値\n"}})
	}
	if code, _ := up("b", url.Values{"kind": {"template"}}, "勝手様式.csv"); code != 403 {
		t.Fatalf("recipient template %d", code)
	}
	code, body = up("b", url.Values{"kind": {"reference"}}, "参考.csv")
	want(t, "recipient reference", code, 200, body)
	code, body = up("a", url.Values{"kind": {"original"}}, "依頼文書.txt")
	want(t, "original", code, 200, body)
	code, body = up("a", url.Values{"kind": {"template"}}, "様式v1.csv")
	want(t, "template v1", code, 200, body)
	atts, _ := f.store.ListAttachments(id)
	if len(atts) != 3 || atts[0].FileName != "様式v1.csv" || !atts[0].IsCurrentTemplate() {
		t.Fatalf("attachment order %+v", atts)
	}
	v1 := atts[0]
	if f.noticesOf(f.user["b"], model.NotifyTemplateUpdated) != 1 || f.noticesOf(b2, model.NotifyTemplateUpdated) != 0 ||
		f.noticesOf(f.user["d"], model.NotifyTemplateUpdated) != 0 || f.noticesOf(f.user["w"], model.NotifyTemplateUpdated) != 1 {
		t.Fatal("template notifications")
	}
	// Replacement needs a reason and a live current template.
	if code, _ := up("a", url.Values{"kind": {"template"}, "replaces_attachment_id": {fmt.Sprint(v1.ID)}}, "様式v2.csv"); code != 400 {
		t.Fatalf("replacement without reason %d", code)
	}
	code, body = up("a", url.Values{"kind": {"template"}, "replaces_attachment_id": {fmt.Sprint(v1.ID)},
		"replacement_reason": {"列の誤りを修正"}}, "様式v2.csv")
	want(t, "replacement", code, 200, body)
	atts, _ = f.store.ListAttachments(id)
	if atts[0].FileName != "様式v2.csv" || atts[0].ReplacesAttachmentID != v1.ID || atts[0].ReplacesFileName != "様式v1.csv" {
		t.Fatalf("replacement row %+v", atts[0])
	}
	last := atts[len(atts)-1]
	if last.ID != v1.ID || !last.IsOldTemplate() || last.SupersededReason != "列の誤りを修正" {
		t.Fatalf("old template %+v", last)
	}
	if code, _ := up("a", url.Values{"kind": {"template"}, "replaces_attachment_id": {fmt.Sprint(v1.ID)},
		"replacement_reason": {"もう一度"}}, "様式v3.csv"); code != 400 {
		t.Fatalf("replacing an old template %d", code)
	}
	_, body = get(t, f.cl["c"], fmt.Sprintf("%s/cases/%d", f.base, id))
	for _, s := range []string{"現行様式", "旧様式（使わないでください）", "列の誤りを修正", "原本", "参考資料"} {
		if !strings.Contains(body, s) {
			t.Fatalf("case page missing %q", s)
		}
	}
	// Classification: old needs a reason; a reference becoming the
	// current template notifies; deleted rows are offered nowhere.
	var ref model.Attachment
	for _, a := range atts {
		if a.FileName == "参考.csv" {
			ref = a
		}
	}
	cls := fmt.Sprintf("/cases/%d/attachments/%d/classification", id, ref.ID)
	if code, _ := f.post(t, "b", cls, url.Values{"classification": {"template_current"}}); code != 404 {
		t.Fatalf("recipient classify %d", code)
	}
	if code, _ := f.post(t, "a", cls, url.Values{"classification": {"template_old"}}); code != 400 {
		t.Fatalf("old without reason %d", code)
	}
	before := f.noticesOf(f.user["c"], model.NotifyTemplateUpdated)
	code, body = f.post(t, "a", cls, url.Values{"classification": {"template_current"}})
	want(t, "classify current", code, 200, body)
	if f.noticesOf(f.user["c"], model.NotifyTemplateUpdated) != before+1 {
		t.Fatal("classify-to-current notification")
	}
	if cur, _ := f.store.ListCurrentTemplates(id); len(cur) != 2 {
		t.Fatalf("current templates %+v", cur)
	}
	_ = f.store.DeleteAttachment(ref.ID)
	if cur, _ := f.store.ListCurrentTemplates(id); len(cur) != 1 || cur[0].FileName != "様式v2.csv" {
		t.Fatalf("deleted template still current %+v", cur)
	}
	if code, _ := get(t, f.cl["c"], fmt.Sprintf("%s/cases/%d/attachments/%d/download", f.base, id, ref.ID)); code != 404 {
		t.Fatalf("deleted download %d", code)
	}
	if code, _ := up("a", url.Values{"kind": {"template"}, "replaces_attachment_id": {fmt.Sprint(ref.ID)},
		"replacement_reason": {"x"}}, "様式v4.csv"); code != 400 {
		t.Fatalf("replacing deleted %d", code)
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/package.json", f.base, id))
	for _, s := range []string{`"version": 10`, `"template_state": "old"`, `"superseded_reason": "列の誤りを修正"`, `"kind": "original"`} {
		if !strings.Contains(body, s) {
			t.Fatalf("package missing %s", s)
		}
	}
}
