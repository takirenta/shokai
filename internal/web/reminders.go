package web

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Reminders （催促， requirements D-02 / D-03).
//
// A reminder is an in-system record of a chasing action by the
// sending organization: it is stored, counted on the recipient row
// of the case page (visible to the recipient organization as
// 「催促が来ている」), and written to the audit log so it appears
// in the case's activity stream. Phase 1 sends no mail — recording
// that a reminder was done by phone or mail is supported, sending
// is not (architecture doc).

// remindableStatus reports whether a recipient may be reminded:
// the inquiry has been sent and the answer is not complete —
// 未回答 (sent), 作成中 (drafting) or 差し戻し (returned).
// 回答済・確認中 are the sender's own review phase, and 完了・
// 未送付 have nothing to chase.
func remindableStatus(status string) bool {
	switch status {
	case model.RecipientSent, model.RecipientDrafting, model.RecipientReturned:
		return true
	}
	return false
}

// daysUntil returns the number of days from today (local) until
// the given "2006-01-02" deadline: negative when overdue, 0 when
// the deadline is today. ok is false when there is no usable
// deadline. Overdue is always derived from the deadline like this,
// never stored as a status (D-02).
func daysUntil(deadline string) (days int, ok bool) {
	if deadline == "" {
		return 0, false
	}
	d, err := time.ParseInLocation("2006-01-02", deadline, time.Local)
	if err != nil {
		return 0, false
	}
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	return int(d.Sub(today).Hours() / 24), true
}

// formatReminderDate renders a stored reminder timestamp as a
// Japanese date for display; "" stays "".
func formatReminderDate(raw string) string {
	t := store.ParseTime(raw)
	if t.IsZero() {
		return ""
	}
	return t.In(jst).Format("2006-01-02")
}

// remindRecipient handles POST /cases/{id}/recipients/{rid}/remind.
func (srv *Server) remindRecipient(w http.ResponseWriter, r *http.Request) {
	// Issuing reminders is the sending organization's work:
	// 発照会担当 and 管理者 only, as with the review flow
	// (architecture doc §3.2).
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	caseID, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	rid, err := pathID(r, "rid")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な宛先IDです")
		return
	}
	rec, err := srv.store.GetRecipient(rid)
	if err != nil || rec.CaseID != caseID {
		fail(w, http.StatusNotFound, "宛先が見つかりません")
		return
	}
	// The case must be visible to the user (U-03) and sent by
	// their own organization; anything else is a 404, as with the
	// recipient review flow.
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(caseID, user.OrgID, user.ID)
	if err != nil || !caseOwnedByOrg(c, nil, user.OrgID) {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	if !c.IsOpenForWork() {
		fail(w, http.StatusBadRequest, "下書き・締切済み・提出済み・中止・無効の案件では催促できません")
		return
	}
	if !remindableStatus(rec.Status) {
		fail(w, http.StatusBadRequest,
			fmt.Sprintf("この宛先は現在のステータス（%s）では催促できません", model.RecipientStatusLabel(rec.Status)))
		return
	}
	// Record only, and only a contact that happened outside
	// Shokai: there is no in-system reminder notification to send,
	// and an external row must never look as if it could log in.
	method := r.FormValue("method")
	switch method {
	case model.ReminderPhone, model.ReminderMail, model.ReminderOther:
	default:
		fail(w, http.StatusBadRequest, "実際に連絡した手段（メール・電話・チャットなど）を選んでください。Shokaiは送信も通知もせず、記録だけを残します")
		return
	}
	note := strings.TrimSpace(r.FormValue("note"))
	if _, err := srv.store.AddReminder(rid, user.ID, method, note); err != nil {
		fail(w, http.StatusInternalServerError, "催促の記録に失敗しました")
		return
	}
	detail := fmt.Sprintf("%s に催促（%s）", rec.OrgName, model.ReminderMethodLabel(method))
	if note != "" {
		detail += "：" + note
	}
	_ = srv.store.Audit(user.ID, "recipient.remind", "case", caseID, detail)

	// From the worklist, return to the worklist; otherwise to the
	// case page. The target is chosen from a fixed set, never from
	// user-supplied URLs.
	if r.FormValue("back") == "worklist" {
		target := "/reminders"
		if n, err := strconv.Atoi(r.FormValue("days")); err == nil && n >= 0 && n <= 365 {
			target = fmt.Sprintf("/reminders?days=%d", n)
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
}

// --- Chasing worklist （催促対象） -------------------------------------

type reminderTargetRow struct {
	model.ReminderTarget
	DaysLeft     int
	Overdue      bool
	DaysOverdue  int    // -DaysLeft when Overdue, for display
	LastReminded string // formatted date, "" when never reminded
}

type reminderWorklistData struct {
	Targets []reminderTargetRow
	Days    int // near-deadline threshold in days (D-02)
}

// reminderWorklist handles GET /reminders: the sender
// organization's daily chasing list — recipients across its sent
// cases that are unanswered and overdue or within ?days of the
// deadline (default 3, the D-02 example threshold).
func (srv *Server) reminderWorklist(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	days := 3
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 365 {
			days = n
		}
	}
	user := currentUser(r)
	until := time.Now().AddDate(0, 0, days).Format("2006-01-02")
	targets, err := srv.store.ListReminderTargets(user.OrgID, until)
	if err != nil {
		fail(w, http.StatusInternalServerError, "催促対象の取得に失敗しました")
		return
	}
	data := reminderWorklistData{Days: days}
	for _, t := range targets {
		row := reminderTargetRow{
			ReminderTarget: t,
			LastReminded:   formatReminderDate(t.Recipient.LastRemindedAt),
		}
		if d, ok := daysUntil(t.Deadline); ok {
			row.DaysLeft = d
			row.Overdue = d < 0
			if row.Overdue {
				row.DaysOverdue = -d
			}
		}
		data.Targets = append(data.Targets, row)
	}
	srv.render(w, r, "reminders.html", "催促対象", data)
}
