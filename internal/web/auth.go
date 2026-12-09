package web

import (
	"context"
	"net/http"
	"strconv"

	"shokai/internal/model"
)

// Authentication is intentionally NOT implemented in this scaffold.
//
// The seam is currentUser(): every handler obtains the acting user
// through it, and every write path records that user in the audit log.
// To add real authentication later (password, SSO, client certs, ...),
// replace the dev implementation below — handlers do not change.
//
// DEV ONLY: the "current user" is selected with a cookie
// (shokai_dev_user = user ID) via the user switcher in the page
// header. Never enable this in a real deployment.

type ctxKey string

const userCtxKey ctxKey = "currentUser"

// devAuth is middleware that resolves the dev user and stores it in
// the request context.
func (srv *Server) devAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := srv.devUser(r)
		ctx := context.WithValue(r.Context(), userCtxKey, user)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// devUser returns the user selected by cookie, falling back to the
// first user in the database.
func (srv *Server) devUser(r *http.Request) model.User {
	users, err := srv.store.ListUsers()
	if err != nil || len(users) == 0 {
		return model.User{Name: "（ユーザー未登録）"}
	}
	if c, err := r.Cookie("shokai_dev_user"); err == nil {
		if id, err := strconv.ParseInt(c.Value, 10, 64); err == nil {
			for _, u := range users {
				if u.ID == id {
					return u
				}
			}
		}
	}
	return users[0]
}

// currentUser returns the acting user for the request.
func currentUser(r *http.Request) model.User {
	if u, ok := r.Context().Value(userCtxKey).(model.User); ok {
		return u
	}
	return model.User{}
}

// switchUser handles POST /dev/switch-user (dev only): sets the
// current-user cookie and redirects back.
func (srv *Server) switchUser(w http.ResponseWriter, r *http.Request) {
	id := r.FormValue("user_id")
	http.SetCookie(w, &http.Cookie{
		Name:     "shokai_dev_user",
		Value:    id,
		Path:     "/",
		HttpOnly: true,
	})
	back := r.Referer()
	if back == "" {
		back = "/cases"
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}
