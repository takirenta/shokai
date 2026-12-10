package web

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"shokai/internal/model"
	"shokai/internal/store"
)

// People change, work transfers （引き継ぎ） — handlers for:
//
//	POST /cases/{id}/owner    change the case owner, at any stage
//	GET  /handover            the unit's / a person's handover lists
//	GET  /handover/export.csv the same lists as CSV
//	POST /handover/transfer   bulk transfer of open owned cases
//
// The recipient-row assignee handler stays in handlers.go
// (assignRecipient); this round widened it so the recipient's own
// unit can set its assignee, not only the consolidating unit.
//
// Rules, kept deliberately plain:
//
//   - Everything is about the viewer's own unit, administrators
//     included. Case visibility is organization-bound even for 管理者
//     (store/visibility.go), so there is no "admin sees any unit's
//     handover" — an administrator in another unit gets the same 404
//     for a case as anyone else uninvolved. Account management is
//     global; case work is not.
//   - A case owner is changed by staff or an administrator of the
//     consolidating unit, at any stage of the case. The new owner is
//     an enabled worker of that unit (never a viewer), or nobody —
//     an unassigned case is flagged in the handover list until
//     someone takes it, which beats leaving a departed name on it.
//   - The handover lists are plain work lists in deadline order.
//     No per-person rankings, no delay rates, no automatic
//     assignment, no HR integration: people decide, the ledger
//     records.
//   - Bulk transfer moves only the open cases a person owns for this
//     unit, after a confirmation screen that names them and counts
//     them. If the set changed since confirmation, nothing moves.
//     Recipient-row assignments are reassigned case by case.
//   - History is the existing audit log, one entry per case, so the
//     change appears in each case's activity stream. The new holder
//     is notified in-app; nobody else is.

// notifyAssignmentChanged is the notification kind for owner and
// assignee changes. It lives here rather than in model because this
// round did not own model.go; model.NotificationKindLabel should
// learn the label 担当者変更 for it.
const notifyAssignmentChanged = model.NotifyAssignmentChanged

// --- Case owner ------------------------------------------------------------

// changeCaseOwner handles POST /cases/{id}/owner. Watcher access is
// not enough and another unit — administrator or not — gets the same
// 404 as for a nonexistent case.
func (srv *Server) changeCaseOwner(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseInvolved(id, user.OrgID)
	if err != nil || !caseOwnedByOrg(c, nil, user.OrgID) {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	_ = r.ParseForm()
	raw := r.FormValue("owner_user_id")
	if raw == "current" {
		// The form's placeholder for a current owner who is no
		// longer an eligible candidate: submitting it unchanged
		// must not silently clear or replace them.
		http.Redirect(w, r, fmt.Sprintf("/cases/%d", id), http.StatusSeeOther)
		return
	}
	uid, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || uid < 0 {
		fail(w, http.StatusBadRequest, "案件担当者を選んでください")
		return
	}
	if uid == c.OwnerUserID {
		http.Redirect(w, r, fmt.Sprintf("/cases/%d", id), http.StatusSeeOther)
		return
	}
	newName := "未指定"
	if uid > 0 {
		owner, err := srv.store.EligibleWorker(uid, user.OrgID)
		if errors.Is(err, store.ErrInvalidPerson) {
			fail(w, http.StatusBadRequest, "案件担当者は、取りまとめ部署の有効な利用者から選んでください")
			return
		}
		if err != nil {
			fail(w, http.StatusInternalServerError, "利用者の確認に失敗しました")
			return
		}
		newName = owner.Name
	}
	if err := srv.store.SetCaseOwner(id, uid); err != nil {
		if errors.Is(err, store.ErrInvalidPerson) {
			fail(w, http.StatusBadRequest, "案件担当者は、取りまとめ部署の有効な利用者から選んでください")
			return
		}
		fail(w, http.StatusInternalServerError, "案件担当者の保存に失敗しました")
		return
	}
	oldName := c.OwnerName
	if oldName == "" {
		oldName = "未指定"
	}
	_ = srv.store.Audit(user.ID, "case.owner_change", "case", id,
		fmt.Sprintf("案件担当者を変更：%s→%s", oldName, newName))
	if uid > 0 {
		srv.notifyUsers([]int64{uid}, id, notifyAssignmentChanged,
			fmt.Sprintf("照会「%s」の案件担当者があなたに変更されました", c.Title), user.ID)
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", id), http.StatusSeeOther)
}

// --- Handover page ---------------------------------------------------------

type handoverConfirm struct {
	From  store.HandoverPerson
	To    model.User
	Cases []model.Case
}

type handoverData struct {
	UnitName string
	People   []store.HandoverPerson
	Person   *store.HandoverPerson // nil = the whole unit
	Targets  []model.User          // enabled workers of the unit other than the person
	CanWork  bool
	Error    string
	Moved    int // cases just transferred, for the notice after a bulk transfer

	Owned         []store.HandoverItem
	Assigned      []store.HandoverItem
	Overdue       []store.HandoverItem
	DraftPeriodic []store.HandoverItem
	Problems      []store.HandoverItem

	Confirm *handoverConfirm
}

// handoverScope resolves the ?user= parameter against the people the
// unit's handover may be about (current members, disabled included,
// plus former holders of this unit's open work). Anyone else is a
// 404: the page must not confirm that a person in another unit
// exists, let alone list their work.
func (srv *Server) handoverScope(w http.ResponseWriter, r *http.Request) ([]store.HandoverPerson, *store.HandoverPerson, bool) {
	people, err := srv.store.HandoverPeople(currentUser(r).OrgID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "引き継ぎ対象者の取得に失敗しました")
		return nil, nil, false
	}
	raw := r.URL.Query().Get("user")
	if raw == "" || raw == "0" {
		return people, nil, true
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		fail(w, http.StatusNotFound, "対象者が見つかりません")
		return nil, nil, false
	}
	for i := range people {
		if people[i].ID == id {
			return people, &people[i], true
		}
	}
	fail(w, http.StatusNotFound, "対象者が見つかりません")
	return nil, nil, false
}

func personIDOf(p *store.HandoverPerson) int64 {
	if p == nil {
		return 0
	}
	return p.ID
}

// handoverPage serves GET /handover. Every logged-in user may read
// their own unit's lists — the cases are ones their unit is involved
// in, and a viewer manager is exactly who asks "what is left when
// this person goes". Only the transfer needs a working role.
func (srv *Server) handoverPage(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	people, person, ok := srv.handoverScope(w, r)
	if !ok {
		return
	}
	today, _ := todayAndSoonLimit()
	lists, err := srv.store.HandoverLists(user.OrgID, personIDOf(person), today)
	if err != nil {
		fail(w, http.StatusInternalServerError, "引き継ぎ一覧の取得に失敗しました")
		return
	}
	data := handoverData{
		People: people, Person: person,
		CanWork:       hasRole(user, model.RoleAdmin, model.RoleStaff),
		Owned:         lists.Owned,
		Assigned:      lists.Assigned,
		Overdue:       lists.Overdue(),
		DraftPeriodic: lists.DraftPeriodic(),
		Problems:      lists.Problems(),
	}
	if org, err := srv.store.GetOrganization(user.OrgID); err == nil {
		data.UnitName = org.DisplayName()
	}
	if n, err := strconv.Atoi(r.URL.Query().Get("moved")); err == nil && n > 0 {
		data.Moved = n
	}
	workers, err := srv.store.ListEnabledWorkers()
	if err != nil {
		fail(w, http.StatusInternalServerError, "利用者一覧の取得に失敗しました")
		return
	}
	for _, u := range workers {
		if u.OrgID == user.OrgID && u.ID != personIDOf(person) {
			data.Targets = append(data.Targets, u)
		}
	}

	// Confirmation step of the bulk transfer: ?user=<from>&
	// transfer_to=<to> names and counts the cases before anything
	// moves. The POST carries the count back, and the store refuses
	// if the set changed in between.
	if raw := r.URL.Query().Get("transfer_to"); raw != "" && person != nil && data.CanWork {
		toID, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || toID == person.ID {
			data.Error = "移管先は、本人以外の自部署の有効な利用者から選んでください"
		} else if to, err := srv.store.EligibleWorker(toID, user.OrgID); err != nil {
			data.Error = "移管先は、本人以外の自部署の有効な利用者から選んでください"
		} else if cases, err := srv.store.OpenOwnedCases(user.OrgID, person.ID); err != nil {
			fail(w, http.StatusInternalServerError, "移管対象の取得に失敗しました")
			return
		} else {
			data.Confirm = &handoverConfirm{From: *person, To: to, Cases: cases}
		}
	}
	srv.render(w, r, "handover.html", "引き継ぎ", data)
}

// handoverCSV serves GET /handover/export.csv: the same scope as the
// page, one flat list (owned rows then assigned rows) with the
// overdue / draft-periodic / needs-attention facts as columns, in
// the usual UTF-8 BOM + CRLF form (writeCSVDownload).
func (srv *Server) handoverCSV(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	_, person, ok := srv.handoverScope(w, r)
	if !ok {
		return
	}
	today, _ := todayAndSoonLimit()
	lists, err := srv.store.HandoverLists(user.OrgID, personIDOf(person), today)
	if err != nil {
		fail(w, http.StatusInternalServerError, "引き継ぎ一覧の取得に失敗しました")
		return
	}
	rows := [][]string{{"役割", "UID", "件名", "種類", "案件ステータス", "担当先ステータス",
		"担当者", "担当者の要確認", "期限", "内部期限", "回答・提出期限", "期限超過",
		"定期区分", "下書きの定期案件", "取りまとめ部署", "発出元"}}
	mark := func(b bool) string {
		if b {
			return "○"
		}
		return ""
	}
	for _, it := range lists.All() {
		c := it.Case
		rows = append(rows, []string{
			it.RoleLabel(), c.UID(), c.Title, c.KindLabel(), it.StatusLabel(),
			it.RecipientStatusLabel(), it.PersonName, it.Problem,
			c.EffectiveDeadline(), c.InternalDeadline, c.Deadline, mark(it.Overdue),
			c.CadenceLabel(), mark(it.DraftPeriodic()), c.OwnerOrgName, c.SenderOrgName,
		})
	}
	scope := "自部署"
	if person != nil {
		scope = person.Name
	}
	_ = srv.store.Audit(user.ID, "export.handover_csv", "export", 0,
		fmt.Sprintf("引き継ぎ一覧CSVをエクスポート（%s／%d件）", scope, len(rows)-1))
	writeCSVDownload(w, r, "shokai-handover.csv", rows)
}

// bulkTransferOwner handles POST /handover/transfer: every open case
// of the viewer's unit owned by one person moves to another, in one
// transaction, one audit entry and one notification per case.
// Authority is staff or an administrator of the unit itself — the
// unit is the actor's own, never a parameter.
func (srv *Server) bulkTransferOwner(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	user := currentUser(r)
	_ = r.ParseForm()
	fromID, _ := strconv.ParseInt(r.FormValue("from_user_id"), 10, 64)
	toID, _ := strconv.ParseInt(r.FormValue("to_user_id"), 10, 64)
	expected, err := strconv.Atoi(r.FormValue("expected"))
	if err != nil || expected < 0 || r.FormValue("confirm") != "1" {
		fail(w, http.StatusBadRequest, "移管内容を確認してから実行してください")
		return
	}
	// The source must be someone this unit's handover may be about,
	// exactly as on the page.
	people, err := srv.store.HandoverPeople(user.OrgID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "引き継ぎ対象者の取得に失敗しました")
		return
	}
	known := false
	for _, p := range people {
		if p.ID == fromID {
			known = true
		}
	}
	if !known {
		fail(w, http.StatusNotFound, "対象者が見つかりません")
		return
	}
	moved, err := srv.store.TransferOpenOwnedCases(user.OrgID, fromID, toID, user.ID, expected)
	switch {
	case errors.Is(err, store.ErrTransferChanged):
		fail(w, http.StatusConflict, "確認したあとに対象案件が変わりました。引き継ぎ一覧で内容を確かめ直してください")
		return
	case errors.Is(err, store.ErrInvalidPerson):
		fail(w, http.StatusBadRequest, "移管先は、本人以外の自部署の有効な利用者から選んでください")
		return
	case err != nil:
		fail(w, http.StatusInternalServerError, "一括移管に失敗しました")
		return
	}
	for _, c := range moved {
		srv.notifyUsers([]int64{toID}, c.ID, notifyAssignmentChanged,
			fmt.Sprintf("引き継ぎで照会「%s」の案件担当者があなたに変更されました", c.Title), user.ID)
	}
	http.Redirect(w, r, fmt.Sprintf("/handover?user=%d&moved=%d", toID, len(moved)), http.StatusSeeOther)
}
