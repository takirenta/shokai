package web

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"time"

	"shokai/internal/model"
	"shokai/internal/store"
	"shokai/internal/version"
)

// The admin system screen and the health endpoint.
//
// The screen answers the questions an office actually asks its
// server — which version is this, how full is the disk, who are the
// administrators, is anything obviously missing — from a light
// summary (store.SystemStatus: no integrity_check, no hashing on a
// page load) and points at `shokai check` / `shokai backup` for the
// real passes. It is read-only: no settings live here, on purpose.

// healthz serves GET /healthz, unauthenticated (auth.go lets it
// through) for whatever watches the server. It asks the database
// one question with a short deadline and says ok or nothing useful:
// no version, no paths, no error text for an unauthenticated caller.
func (srv *Server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if err := srv.store.Ping(ctx); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintln(w, "ng")
		return
	}
	fmt.Fprintln(w, "ok")
}

type adminSystemData struct {
	Version     version.Info
	VersionLine string
	Platform    string
	DBPath      string
	DataDir     string
	Status      store.SystemStatus
	// Preformatted sizes; the template's fileSize stops at MB.
	DBSize, WALSize, AttachmentSize, DiskTotal, DiskAvailable string
	Admins                                                    []adminSystemAdmin
}

type adminSystemAdmin struct {
	model.User
	OrgName string
}

// adminSystem serves GET /admin/system.
func (srv *Server) adminSystem(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	status, err := srv.store.SystemStatus()
	if err != nil {
		fail(w, http.StatusInternalServerError, "システム状態の取得に失敗しました")
		return
	}
	users, err := srv.store.ListUsersForAdmin()
	if err != nil {
		fail(w, http.StatusInternalServerError, "ユーザー一覧の取得に失敗しました")
		return
	}
	orgs, _ := srv.store.ListOrganizations()
	orgName := map[int64]string{}
	for _, o := range orgs {
		orgName[o.ID] = o.DisplayName()
	}
	info := version.Get()
	data := adminSystemData{
		Version:        info,
		VersionLine:    info.String(),
		Platform:       runtime.GOOS + "/" + runtime.GOARCH,
		DBPath:         srv.store.DBPath(),
		DataDir:        srv.store.DataDir(),
		Status:         status,
		DBSize:         store.HumanBytes(status.Capacity.DBBytes),
		WALSize:        store.HumanBytes(status.Capacity.WALBytes),
		AttachmentSize: store.HumanBytes(status.Capacity.AttachmentBytes),
		DiskTotal:      store.HumanBytes(status.Capacity.DiskTotal),
		DiskAvailable:  store.HumanBytes(status.Capacity.DiskAvailable),
	}
	for _, u := range users {
		if model.EffectiveRole(u.Role) == model.RoleAdmin {
			data.Admins = append(data.Admins, adminSystemAdmin{User: u, OrgName: orgName[u.OrgID]})
		}
	}
	srv.render(w, r, "admin_system.html", "システム", data)
}
