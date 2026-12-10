package web

import (
	"fmt"
	"net/http"
	"strconv"

	"shokai/internal/model"
)

// Watchers （関係者， C-09; design J-05).
//
// Management rule (enforced server-side in both handlers below):
// a case's watchers may be managed by
//   - users of the case's sender organization, and
//   - the case's owner (担当者/起案者, owner_user_id).
// Recipient-organization users who are neither cannot manage
// watchers, and watchers themselves gain no management rights.
// Watching is read-only: it never confers answer or status-change
// rights (those stay with organization involvement — see
// store/visibility.go).

// canManageWatchers reports whether u may add/remove watchers of c.
func canManageWatchers(u model.User, c model.Case) bool {
	return hasRole(u, model.RoleAdmin, model.RoleStaff) && (caseOwnedByOrg(c, nil, u.OrgID) || (c.OwnerUserID > 0 && u.ID == c.OwnerUserID))
}

// loadWatchableCase resolves the case for a watcher-management
// request: 404 when the case is not visible to the user, 403 when
// it is visible but the user may not manage its watchers.
func (srv *Server) loadWatchableCase(w http.ResponseWriter, r *http.Request) (model.Case, bool) {
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return model.Case{}, false
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(id, user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return model.Case{}, false
	}
	if !canManageWatchers(user, c) {
		fail(w, http.StatusForbidden, "関係者を管理する権限がありません")
		return model.Case{}, false
	}
	return c, true
}

// addWatcher handles POST /cases/{id}/watchers (form: user_id).
// Any non-disabled user may be added (watchers follow cases across
// organizational boundaries — C-09 sets no organization limit);
// the target must come from the candidate set the detail page
// offers in its select box, and the check is repeated server-side.
func (srv *Server) addWatcher(w http.ResponseWriter, r *http.Request) {
	c, ok := srv.loadWatchableCase(w, r)
	if !ok {
		return
	}
	targetID, err := strconv.ParseInt(r.FormValue("user_id"), 10, 64)
	if err != nil || targetID <= 0 {
		fail(w, http.StatusBadRequest, "追加する利用者が不正です")
		return
	}
	candidates, err := srv.store.ListWatcherCandidates(c.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "候補者の取得に失敗しました")
		return
	}
	var target *model.WatcherCandidate
	for i := range candidates {
		if candidates[i].UserID == targetID {
			target = &candidates[i]
			break
		}
	}
	if target == nil {
		// Not a candidate: either already a watcher (treat as a
		// no-op success) or not an addable user (disabled or
		// nonexistent — reject).
		watchers, err := srv.store.ListWatchers(c.ID)
		if err != nil {
			fail(w, http.StatusInternalServerError, "関係者の取得に失敗しました")
			return
		}
		for _, wt := range watchers {
			if wt.UserID == targetID {
				http.Redirect(w, r, fmt.Sprintf("/cases/%d", c.ID), http.StatusSeeOther)
				return
			}
		}
		fail(w, http.StatusBadRequest, "関係者に追加できる利用者ではありません")
		return
	}
	user := currentUser(r)
	added, err := srv.store.AddWatcher(c.ID, targetID, user.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "関係者の追加に失敗しました")
		return
	}
	if added {
		_ = srv.store.Audit(user.ID, "case.watcher_add", "case", c.ID,
			fmt.Sprintf("関係者を追加：%s（%s）", target.Name, target.OrgName))
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", c.ID), http.StatusSeeOther)
}

// removeWatcher handles POST /cases/{id}/watchers/{uid}/remove.
func (srv *Server) removeWatcher(w http.ResponseWriter, r *http.Request) {
	c, ok := srv.loadWatchableCase(w, r)
	if !ok {
		return
	}
	uid, err := pathID(r, "uid")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な利用者IDです")
		return
	}
	watchers, err := srv.store.ListWatchers(c.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "関係者の取得に失敗しました")
		return
	}
	var target *model.Watcher
	for i := range watchers {
		if watchers[i].UserID == uid {
			target = &watchers[i]
			break
		}
	}
	if target == nil {
		fail(w, http.StatusNotFound, "関係者が見つかりません")
		return
	}
	user := currentUser(r)
	removed, err := srv.store.RemoveWatcher(c.ID, uid)
	if err != nil {
		fail(w, http.StatusInternalServerError, "関係者の削除に失敗しました")
		return
	}
	if removed {
		_ = srv.store.Audit(user.ID, "case.watcher_remove", "case", c.ID,
			fmt.Sprintf("関係者を外した：%s（%s）", target.UserName, target.OrgName))
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", c.ID), http.StatusSeeOther)
}
