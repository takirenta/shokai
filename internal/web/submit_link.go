package web

import (
	"fmt"
	"net/http"

	"shokai/internal/model"
)

// The one submission link a copy-ready announcement or reminder
// can carry for every internal assignee at once: GET
// /cases/{id}/submit. A per-assignee answer URL cannot go in a
// shared text (it is one unit's row, and a text with every unit's
// URL invites opening the wrong one), so this resolves the row
// from the logged-in user instead. The link survives the login
// wall through the return-to allowlist (return_to.go).
//
// It grants nothing. Visibility is the case page's own
// (GetCaseVisible), so an invisible case answers exactly like a
// nonexistent one, and the answer screen re-checks everything
// when it loads (loadAnswerContext). No query is forwarded, so
// ?proxy=1 on this link cannot turn it into a proxy entry.
//
// Where it lands:
//   - staff/admin whose own internal unit is an assignee: that
//     unit's submission-record / answer screen, whatever state
//     the row is in — a closed window is explained there, with
//     the unit's own record, better than on the case page;
//   - everyone else who may see the case: the case page. That
//     covers the consolidating unit (its work is the whole case,
//     and proxy recording stays an explicit choice there),
//     watchers (read only), and a viewer in an assignee unit —
//     the dashboard already sends viewers to the case page rather
//     than a form they cannot submit;
//   - a legacy external-outgoing record: always the case page for
//     those who may see it. Its recipients are outside and never
//     log in, no generated text carries this link for it
//     (handoff.go), and this handler never picks an external row.
func (srv *Server) submitLink(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(id, user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	detail := fmt.Sprintf("/cases/%d", c.ID)
	if c.Kind == model.CaseKindExternalOutgoing ||
		!hasRole(user, model.RoleAdmin, model.RoleStaff) {
		http.Redirect(w, r, detail, http.StatusSeeOther)
		return
	}
	recipients, err := srv.store.ListRecipients(c.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "宛先の取得に失敗しました")
		return
	}
	for _, rec := range recipients {
		// Assignees of a current case are internal units; the
		// kind is checked anyway, so a stray external row in old
		// data can never be the row this link opens.
		if rec.OrgID == user.OrgID && rec.OrgKind == model.OrgKindInternal {
			http.Redirect(w, r,
				fmt.Sprintf("/cases/%d/recipients/%d/answer", c.ID, rec.ID),
				http.StatusSeeOther)
			return
		}
	}
	http.Redirect(w, r, detail, http.StatusSeeOther)
}
