package web

import (
	"net/http"
	"time"

	"shokai/internal/model"
	"shokai/internal/store"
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
	ActiveUnits      int
	InactiveUnits    int
	ActiveExternal   int
	InactiveExternal int
	EnabledUsers     int
	DisabledUsers    int
	EnabledAdmins    int
	EnabledWorkers   int // staff and admins: people who can work cases
	EnabledViewers   int
	UnitsWithWorker  int
	// UnitsWithoutWorker names active internal units (master data
	// an administrator manages, never case data) with no enabled
	// worker, in organization-list order.
	UnitsWithoutWorker []string
	// EnabledOutsideActiveUnit counts enabled accounts whose unit
	// is inactive (or not internal at all): they can still sign in,
	// but no new case can be addressed to that unit.
	EnabledOutsideActiveUnit int
	// Initial-password state of enabled accounts only; a disabled
	// account cannot sign in, so it is not distribution work.
	AwaitingPasswordChange  int // must change, not expired
	ExpiredInitialPasswords int
	InitialPasswordDays     int
	PublicURL               string
	DBPath                  string
}

// InternalOriginReady mirrors store.ValidateCaseParties for an
// internal-origin case: the consolidating unit may not address
// itself, so it needs a second active internal unit.
func (d adminSetupData) InternalOriginReady() bool { return d.ActiveUnits >= 2 }

// ExternalOriginReady mirrors the same rules for an
// external-origin case: assignees are still internal units, but
// the consolidating unit may be the (only) assignee, so one active
// internal unit plus the external origin record is enough. An
// external record alone never makes an assignee.
func (d adminSetupData) ExternalOriginReady() bool {
	return d.ActiveUnits >= 1 && d.ActiveExternal >= 1
}

// UnitsReady reports whether some case could be created at all.
func (d adminSetupData) UnitsReady() bool {
	return d.InternalOriginReady() || d.ExternalOriginReady()
}

// InitialPasswordExpired lets the admin user list (admin_users.html)
// mark a dead initial password beside its reissue control.
func (r adminUserRow) InitialPasswordExpired() bool {
	return r.User.InitialPasswordExpiredAt(time.Now())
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
	d := adminSetupData{PublicURL: srv.deployment.PublicURL, DBPath: srv.store.DBPath(),
		InitialPasswordDays: int(store.InitialPasswordTTL.Hours() / 24)}
	activeUnit := map[int64]bool{}
	var activeUnits []model.Organization
	for _, o := range orgs {
		switch {
		case o.Kind == model.OrgKindExternal && o.Active:
			d.ActiveExternal++
		case o.Kind == model.OrgKindExternal:
			d.InactiveExternal++
		case o.Kind == model.OrgKindInternal && o.Active:
			d.ActiveUnits++
			activeUnit[o.ID] = true
			activeUnits = append(activeUnits, o)
		case o.Kind == model.OrgKindInternal:
			d.InactiveUnits++
		}
	}
	worked := map[int64]bool{}
	now := time.Now()
	for _, u := range users {
		if u.Disabled {
			d.DisabledUsers++
			continue
		}
		d.EnabledUsers++
		if !activeUnit[u.OrgID] {
			d.EnabledOutsideActiveUnit++
		}
		if model.EffectiveRole(u.Role) == model.RoleAdmin {
			d.EnabledAdmins++
		}
		if model.EffectiveRole(u.Role) == model.RoleViewer {
			d.EnabledViewers++
		} else {
			d.EnabledWorkers++
			if activeUnit[u.OrgID] {
				worked[u.OrgID] = true
			}
		}
		switch {
		case u.InitialPasswordExpiredAt(now):
			d.ExpiredInitialPasswords++
		case u.MustChangePassword:
			d.AwaitingPasswordChange++
		}
	}
	d.UnitsWithWorker = len(worked)
	for _, o := range activeUnits {
		if !worked[o.ID] {
			d.UnitsWithoutWorker = append(d.UnitsWithoutWorker, o.DisplayName())
		}
	}
	srv.render(w, r, "admin_setup.html", "初期設定", d)
}
