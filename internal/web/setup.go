package web

import (
	"net/http"

	"shokai/internal/model"
)

// The first-setup checklist (GET /admin/setup): what a new
// installation still needs, read from the master data an
// administrator already manages. It is a checklist, not a wizard —
// every item links to the ordinary screen that does the work, and
// nothing is seeded or changed from here.
//
// Two honesty rules. The administrator is not an implicit case
// reader, so the page reads no case at all: no titles and no case
// counts, and the test-case item is guidance, never a "done" the
// server inferred from other units' work. And the server cannot
// know whether an external backup ran — backups are cron's or Task
// Scheduler's job, into a directory this process is not told about
// — so the backup item gives the commands and says plainly that
// whether they run is for the operator to confirm.

type adminSetupData struct {
	ActiveUnits     int
	InactiveUnits   int
	ActiveExternal  int
	EnabledUsers    int
	EnabledAdmins   int
	EnabledWorkers  int // staff and admins: people who can work cases
	UnitsWithWorker int
	PublicURL       string
	DBPath          string
}

// UnitsReady reports whether some case could be addressed at all:
// another internal unit, or an external counterparty.
func (d adminSetupData) UnitsReady() bool {
	return d.ActiveUnits >= 2 || (d.ActiveUnits >= 1 && d.ActiveExternal >= 1)
}

func (srv *Server) adminSetup(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	orgs, err := srv.store.ListOrganizations()
	if err != nil {
		fail(w, http.StatusInternalServerError, "組織一覧の取得に失敗しました")
		return
	}
	users, err := srv.store.ListUsersForAdmin()
	if err != nil {
		fail(w, http.StatusInternalServerError, "ユーザー一覧の取得に失敗しました")
		return
	}
	d := adminSetupData{PublicURL: srv.deployment.PublicURL, DBPath: srv.store.DBPath()}
	activeUnit := map[int64]bool{}
	for _, o := range orgs {
		switch {
		case o.Kind == model.OrgKindExternal && o.Active:
			d.ActiveExternal++
		case o.Kind == model.OrgKindInternal && o.Active:
			d.ActiveUnits++
			activeUnit[o.ID] = true
		case o.Kind == model.OrgKindInternal:
			d.InactiveUnits++
		}
	}
	worked := map[int64]bool{}
	for _, u := range users {
		if u.Disabled {
			continue
		}
		d.EnabledUsers++
		if model.EffectiveRole(u.Role) == model.RoleAdmin {
			d.EnabledAdmins++
		}
		if model.EffectiveRole(u.Role) != model.RoleViewer {
			d.EnabledWorkers++
			if activeUnit[u.OrgID] {
				worked[u.OrgID] = true
			}
		}
	}
	d.UnitsWithWorker = len(worked)
	srv.render(w, r, "admin_setup.html", "初期設定", d)
}
