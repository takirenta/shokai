// Package web is Shokai's HTTP layer: server-rendered HTML using
// html/template, no JavaScript framework. Templates are embedded in
// the binary.
package web

import (
	"embed"
	"fmt"
	"html"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

//go:embed templates/*.html
var templatesFS embed.FS

// Server holds the dependencies shared by handlers.
type Server struct {
	store *store.Store
	tmpl  map[string]*template.Template

	// Authentication state (see auth.go). devAuth is the DEV ONLY
	// bypass (SHOKAI_DEV_AUTH=1); dummyHash equalizes login timing
	// for unknown accounts.
	devAuth   bool
	limiter   *loginLimiter
	dummyHash string
	// CSV import previews held server-side (accounts_import.go).
	imports *importPreviews
	// Operator-stated deployment facts, the JSON log, and the
	// whole-request body limits (deployment.go, middleware.go).
	deployment Deployment
	logger     *jsonLogger
	limits     bodyLimits
}

// New parses templates and returns a Server with no deployment
// configuration: no public URL, cookies keyed off the connection,
// and the access log discarded. The serve command uses
// NewWithDeployment.
func New(st *store.Store) (*Server, error) { return NewWithDeployment(st, Deployment{}) }

// NewWithDeployment is New plus the operator's deployment facts
// (deployment.go).
func NewWithDeployment(st *store.Store, deployment Deployment) (*Server, error) {
	funcs := template.FuncMap{
		"directionLabel": model.DirectionLabel, "kindLabel": model.CaseKindLabel, "canWork": func(u model.User) bool { return model.EffectiveRole(u.Role) != model.RoleViewer },
		"recipientLabel": model.RecipientStatusLabel,
		"extensionLabel": model.ExtensionRequestStatusLabel,
		"questionLabel":  model.QuestionTypeLabel,
		"roleLabel":      model.RoleLabel,
		"caseLabel": func(c model.Case) string {
			return model.CaseStatusLabel(c.Direction, c.Status)
		},
		// Progress is over the applicable rows: 該当なし・対象外 owe
		// no submission, so they are in neither the numerator nor
		// the denominator. A case whose rows are all exceptions is
		// fully settled, not 0% — the breakdown next to the bar
		// says why.
		"progress": func(c model.Case) int {
			if c.RecipientTotal == 0 {
				return 0
			}
			if c.ApplicableRecipients() == 0 {
				return 100
			}
			return c.RecipientDone * 100 / c.ApplicableRecipients()
		},
		// numFmt formats an aggregated float without scientific
		// notation (1500000, not 1.5e+06).
		"numFmt": func(f float64) string {
			return strconv.FormatFloat(f, 'f', -1, 64)
		},
		"splitLines": func(s string) []string {
			if strings.TrimSpace(s) == "" {
				return nil
			}
			return strings.Split(s, "\n")
		},
		// jstTime renders a stored UTC timestamp as Japanese wall
		// time; zero is "". Submission and status times go through
		// it so a received date/time typed in JST reads back as
		// typed.
		"jstTime": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return t.In(jst).Format("2006-01-02 15:04")
		},
		"withWeekday": withWeekday,
		// jstText is jstTime for a stored timestamp still in its
		// raw UTC text form (a recipient row's 回答日時).
		"jstText": func(s string) string {
			t := store.ParseTime(s)
			if t.IsZero() {
				return s
			}
			return t.In(jst).Format("2006-01-02 15:04")
		},
		"referenceRowsData": makeReferenceRows,
		"contactLine": func(o model.Organization) string {
			return store.ContactLine(o.ContactName, o.ContactDepartment, o.ContactEmail, o.ContactPhone)
		},
		"add1": func(n int) int { return n + 1 }, "sub1": func(n int) int { return n - 1 },
		"rowNumbers": func(n int) []int {
			out := make([]int, n)
			for i := range out {
				out[i] = i + 1
			}
			return out
		},
		"hiddenText": hiddenText, "hideCategoryLabel": model.HideReasonCategoryLabel,
		"caseStatusLabel": model.CaseStatusLabel,
		"fileSize": func(n int64) string {
			switch {
			case n < 1024:
				return fmt.Sprintf("%d B", n)
			case n < 1024*1024:
				return fmt.Sprintf("%.1f KB", float64(n)/1024)
			default:
				return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
			}
		},
	}

	pages := []string{
		"dashboard.html", "error.html", "help.html",
		"cases.html", "board.html", "case_new.html", "case_detail.html", "case_edit.html", "no_deadline_confirm.html",
		"answer.html", "submission.html", "aggregate.html", "audit.html", "password.html", "reminders.html", "handover.html",
		"notifications.html", "quick.html", "archive.html", "bulk_references.html", "bulk_cases.html",
		"admin_users.html", "admin_user_new.html", "admin_user_created.html", "admin_user_edit.html",
		"admin_orgs.html", "admin_org_form.html", "admin_restructure.html", "next_edition.html", "admin_user_import.html", "admin_external_import.html", "admin_internal_import.html", "admin_system.html", "admin_setup.html", "admin_accidents.html",
	}
	tmpl := map[string]*template.Template{}
	for _, page := range pages {
		t, err := template.New(page).Funcs(funcs).ParseFS(templatesFS,
			"templates/layout.html", "templates/file_reference.html", "templates/"+page)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", page, err)
		}
		tmpl[page] = t
	}
	// The login page is standalone (no shared layout: it is shown
	// before authentication).
	loginTmpl, err := template.New("login.html").ParseFS(templatesFS, "templates/login.html")
	if err != nil {
		return nil, fmt.Errorf("parse template login.html: %w", err)
	}
	tmpl["login.html"] = loginTmpl

	dummyHash, _ := auth.HashPassword("dummy-password-for-timing")
	return &Server{
		store:      st,
		tmpl:       tmpl,
		devAuth:    authDevEnabled(),
		limiter:    newLoginLimiter(),
		dummyHash:  dummyHash,
		imports:    &importPreviews{},
		deployment: deployment,
		logger:     &jsonLogger{w: deployment.LogWriter},
		limits:     defaultBodyLimits(),
	}, nil
}

// Handler returns the root HTTP handler with routes registered.
// Go 1.22+ method-and-path patterns are used throughout.
func (srv *Server) Handler() http.Handler {
	if srv.imports == nil {
		srv.imports = &importPreviews{}
	}
	if srv.limits.form == 0 {
		srv.limits = defaultBodyLimits()
	}
	// One clone per request, carrying a store clone stamped with
	// this request's source address, so audit rows written while
	// serving it record where they came from and concurrent
	// requests can never stamp each other. RemoteAddr only:
	// X-Forwarded-For is spoofable and is never trusted — behind a
	// reverse proxy the recorded address is the proxy's, which
	// docs/install.md states plainly.
	return srv.observe(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clone := *srv
		clone.store = srv.store.WithSourceIP(sourceIP(r))
		clone.handler().ServeHTTP(w, r)
	}))
}

func sourceIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if net.ParseIP(host) == nil {
		return ""
	}
	return host
}

func (srv *Server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/dashboard", http.StatusFound)
	})
	mux.HandleFunc("GET /healthz", srv.healthz) // system.go: asks the DB, says ok/ng only
	mux.HandleFunc("GET /dashboard", srv.dashboard)
	mux.HandleFunc("GET /help", srv.helpPage)
	mux.HandleFunc("GET /cases", srv.listCases)
	mux.HandleFunc("POST /filters", srv.saveFilter)
	mux.HandleFunc("GET /filters/{id}/apply", srv.applyFilter)
	mux.HandleFunc("POST /filters/{id}/delete", srv.deleteFilter)
	mux.HandleFunc("GET /board", srv.board)
	mux.HandleFunc("GET /cases/new", srv.newCaseForm)
	mux.HandleFunc("POST /cases", srv.createCase)
	mux.HandleFunc("GET /cases/{id}", srv.caseDetail)
	// The shared submission link of the copy-ready texts: resolves
	// the logged-in user's own unit to its answer screen
	// (submit_link.go).
	mux.HandleFunc("GET /cases/{id}/submit", srv.submitLink)
	// Case editing, deadline changes and extension requests
	// (handlers in case_edit.go; C-01/C-02, D-05).
	mux.HandleFunc("GET /cases/{id}/edit", srv.editCaseForm)
	mux.HandleFunc("POST /cases/{id}/edit", srv.updateCase)
	mux.HandleFunc("POST /cases/{id}/deadline", srv.changeDeadline)
	mux.HandleFunc("POST /cases/{id}/recipients/{rid}/extension", srv.requestExtension)
	mux.HandleFunc("POST /cases/{id}/extensions/{eid}/decision", srv.decideExtension)
	mux.HandleFunc("POST /cases/{id}/duplicate", srv.duplicateCase)
	mux.HandleFunc("GET /cases/{id}/next-edition", srv.nextEditionForm)
	mux.HandleFunc("POST /cases/{id}/next-edition", srv.nextEdition)
	mux.HandleFunc("POST /cases/{id}/link-previous", srv.linkPrevious)
	mux.HandleFunc("POST /cases/{id}/periodic", srv.setPeriodic)
	mux.HandleFunc("POST /cases/{id}/recipients/{rid}/answer/copy-previous", srv.copyPreviousAnswer)
	mux.HandleFunc("POST /cases/{id}/attachments", srv.uploadAttachment)
	mux.HandleFunc("GET /cases/{id}/attachments/{aid}/download", srv.downloadAttachment)
	mux.HandleFunc("POST /cases/{id}/attachments/{aid}/delete", srv.deleteAttachment)
	mux.HandleFunc("POST /cases/{id}/attachments/{aid}/restore", srv.restoreAttachment)
	mux.HandleFunc("POST /cases/{id}/attachments/{aid}/classification", srv.classifyAttachment)
	mux.HandleFunc("POST /cases/{id}/recipients/bulk-status", srv.bulkRecipientStatus)
	mux.HandleFunc("POST /cases/{id}/recipients/bulk-remind", srv.bulkRemind)
	mux.HandleFunc("POST /cases/{id}/notices", srv.addNotice)
	mux.HandleFunc("POST /cases/{id}/status", srv.updateCaseStatus)
	mux.HandleFunc("POST /cases/{id}/comments", srv.addComment)
	mux.HandleFunc("POST /cases/{id}/recipients/{rid}/comments", srv.addAssignmentComment)
	mux.HandleFunc("POST /cases/{id}/watchers", srv.addWatcher)
	mux.HandleFunc("POST /cases/{id}/watchers/{uid}/remove", srv.removeWatcher)
	mux.HandleFunc("GET /cases/{id}/recipients/{rid}/answer", srv.answerForm)
	mux.HandleFunc("POST /cases/{id}/recipients/{rid}/answer", srv.submitAnswer)
	mux.HandleFunc("GET /cases/{id}/recipients/{rid}/submission-files/{fid}/download", srv.downloadSubmissionFile)
	mux.HandleFunc("GET /cases/{id}/export/submissions.zip", srv.downloadSubmissionsZIP)
	mux.HandleFunc("POST /cases/{id}/recipients", srv.addRecipients)
	mux.HandleFunc("POST /cases/{id}/recipients/{rid}/status", srv.updateRecipientStatus)
	mux.HandleFunc("POST /cases/{id}/recipients/{rid}/remind", srv.remindRecipient)
	mux.HandleFunc("POST /cases/{id}/recipients/{rid}/assign", srv.assignRecipient)
	mux.HandleFunc("POST /cases/{id}/owner", srv.changeCaseOwner)
	// Case code in ordinary communication, and bulk recording of
	// existing-route references (quick.go, bulk_references.go).
	mux.HandleFunc("GET /quick", srv.quickForm)
	mux.HandleFunc("POST /quick", srv.quickJump)
	mux.HandleFunc("GET /bulk-references", srv.bulkReferenceForm)
	mux.HandleFunc("POST /bulk-references/preview", srv.bulkReferencePreview)
	mux.HandleFunc("POST /bulk-references/apply", srv.bulkReferenceApply)
	// Draft cases from a table, and the authenticated deadline
	// calendar download (bulk_cases.go, calendar.go). No public or
	// token calendar URL exists.
	mux.HandleFunc("GET /bulk-cases", srv.bulkCaseForm)
	mux.HandleFunc("POST /bulk-cases/preview", srv.bulkCasePreview)
	mux.HandleFunc("POST /bulk-cases/apply", srv.bulkCaseApply)
	mux.HandleFunc("GET /calendar.ics", srv.calendarICS)
	mux.HandleFunc("GET /reminders", srv.reminderWorklist)
	// Retention / hold / archive (retention.go). The annual screen
	// and package are always the viewer's own unit.
	mux.HandleFunc("POST /cases/{id}/retention-review", srv.setRetentionReview)
	mux.HandleFunc("POST /cases/{id}/hold", srv.placeCaseHold)
	mux.HandleFunc("POST /cases/{id}/hold/release", srv.releaseCaseHold)
	mux.HandleFunc("POST /cases/{id}/archive", srv.archiveCase)
	mux.HandleFunc("POST /cases/{id}/unarchive", srv.unarchiveCase)
	mux.HandleFunc("GET /archive", srv.archivePage)
	mux.HandleFunc("GET /archive/package.zip", srv.downloadArchivePackage)
	mux.HandleFunc("GET /handover", srv.handoverPage)
	mux.HandleFunc("GET /handover/export.csv", srv.handoverCSV)
	mux.HandleFunc("POST /handover/transfer", srv.bulkTransferOwner)
	mux.HandleFunc("GET /cases/{id}/aggregate", srv.aggregate)
	mux.HandleFunc("GET /export/all.json", srv.exportAllJSON)
	mux.HandleFunc("GET /export/cases.csv", srv.exportCasesCSV)
	mux.HandleFunc("GET /cases/{id}/export/answers.csv", srv.exportCaseAnswersCSV)
	mux.HandleFunc("GET /cases/{id}/export/package.json", srv.exportCasePackageJSON)
	mux.HandleFunc("GET /audit", srv.auditLog)
	mux.HandleFunc("GET /audit/export.csv", srv.auditCSV)
	mux.HandleFunc("POST /cases/{id}/final-submission", srv.recordFinalSubmission)
	mux.HandleFunc("GET /cases/{id}/final-submission-files/{fid}/download", srv.downloadFinalFile)
	mux.HandleFunc("POST /cases/{id}/recipients/{rid}/deadline-override", srv.setRecipientDeadline)
	mux.HandleFunc("GET /cases/{id}/export/package.zip", srv.downloadCaseZIP)
	// In-app notifications (handlers in notifications.go).
	mux.HandleFunc("GET /notifications", srv.notificationsPage)
	mux.HandleFunc("POST /notifications/read-all", srv.markAllNotificationsRead)
	mux.HandleFunc("POST /notifications/{id}/open", srv.openNotification)
	// Admin: user management (handlers in admin_users.go, admin role only).
	mux.HandleFunc("GET /admin/users", srv.adminListUsers)
	mux.HandleFunc("GET /admin/users/new", srv.adminNewUserForm)
	mux.HandleFunc("POST /admin/users", srv.adminCreateUser)
	mux.HandleFunc("POST /admin/users/{id}/disable", srv.adminDisableUser)
	mux.HandleFunc("POST /admin/users/{id}/enable", srv.adminEnableUser)
	mux.HandleFunc("POST /admin/users/{id}/reset-password", srv.adminResetUserPassword)
	mux.HandleFunc("POST /admin/users/{id}/unlock", srv.adminUnlockUser)
	// Admin: CSV imports, preview first (handlers in accounts_import.go).
	mux.HandleFunc("GET /admin/users/import", srv.adminUserImportForm)
	mux.HandleFunc("POST /admin/users/import/preview", srv.adminUserImportPreview)
	mux.HandleFunc("POST /admin/users/import/apply", srv.adminUserImportApply)
	mux.HandleFunc("GET /admin/users/{id}/edit", srv.adminEditUserForm)
	mux.HandleFunc("POST /admin/users/{id}", srv.adminUpdateUser)
	// Admin: organization management (handlers in admin_orgs.go, admin role only).
	mux.HandleFunc("GET /admin/orgs", srv.adminListOrgs)
	mux.HandleFunc("GET /admin/orgs/new", srv.adminNewOrgForm)
	mux.HandleFunc("POST /admin/orgs", srv.adminCreateOrg)
	mux.HandleFunc("GET /admin/orgs/import", srv.adminInternalImportForm)
	mux.HandleFunc("POST /admin/orgs/import", srv.adminInternalImportPreview)
	mux.HandleFunc("POST /admin/orgs/import/apply", srv.adminInternalImportApply)
	mux.HandleFunc("GET /admin/orgs/external/import", srv.adminExternalImportForm)
	mux.HandleFunc("POST /admin/orgs/external/import/preview", srv.adminExternalImportPreview)
	mux.HandleFunc("POST /admin/orgs/external/import/apply", srv.adminExternalImportApply)
	mux.HandleFunc("GET /admin/orgs/{id}/edit", srv.adminEditOrgForm)
	mux.HandleFunc("POST /admin/orgs/{id}", srv.adminUpdateOrg)
	mux.HandleFunc("GET /admin/orgs/{id}/restructure", srv.adminRestructureForm)
	mux.HandleFunc("POST /admin/orgs/{id}/restructure", srv.adminRestructureApply)
	// Admin: accident exit (handlers in accident.go). Exact reported
	// IDs and orphaned-case UIDs only; no case content is listed.
	mux.HandleFunc("GET /admin/accidents", srv.adminAccidents)
	mux.HandleFunc("POST /admin/accidents/lookup", srv.adminAccidentLookup)
	mux.HandleFunc("POST /admin/accidents/hide", srv.adminAccidentHide)
	mux.HandleFunc("POST /admin/accidents/orphaned/{id}/reassign", srv.adminReassignOrphaned)
	// Admin: system screen (handler in system.go; read-only).
	mux.HandleFunc("GET /admin/system", srv.adminSystem)
	mux.HandleFunc("GET /admin/setup", srv.adminSetup)
	// Authentication routes (handlers in auth.go).
	mux.HandleFunc("GET /login", srv.loginForm)
	mux.HandleFunc("POST /login", srv.login)
	mux.HandleFunc("POST /logout", srv.logout)
	mux.HandleFunc("GET /password", srv.passwordForm)
	mux.HandleFunc("POST /password", srv.changePassword)
	if srv.devAuth {
		mux.HandleFunc("POST /dev/switch-user", srv.switchUser)
	}
	return srv.authenticate(srv.archivedReadOnly(mux))
}

// pageData is the shared template context. Page-specific data goes in
// Data.
type pageData struct {
	Title       string
	CurrentUser model.User
	Users       []model.User
	CSRFToken   string
	DevAuth     bool
	// UnreadNotifications is the current user's unread count,
	// shown as the header notification indicator (N-01).
	UnreadNotifications int
	// Path is the request path, for aria-current in the nav.
	Path string
	Data any
}

// render executes a page template with the shared layout data.
func (srv *Server) render(w http.ResponseWriter, r *http.Request, page, title string, data any) {
	srv.renderStatus(w, r, 0, page, title, data)
}

// renderStatus is render with an explicit status, for a form
// re-rendered after a validation error: the status the plain error
// used to carry stays, the typing stays too.
func (srv *Server) renderStatus(w http.ResponseWriter, r *http.Request, status int, page, title string, data any) {
	// .Users is read by the dev user switcher and the case list's
	// owner filter, nowhere else; loading every account for every
	// page was a query and hundreds of rows a render (load test).
	var users []model.User
	if srv.devAuth || page == "cases.html" {
		users, _ = srv.store.ListUsers()
	}
	user := currentUser(r)
	unread := 0
	if user.ID > 0 {
		unread, _ = srv.store.CountUnreadNotifications(user.ID)
	}
	pd := pageData{
		Title:               title,
		CurrentUser:         user,
		Users:               users,
		CSRFToken:           csrfToken(r),
		DevAuth:             srv.devAuth,
		UnreadNotifications: unread,
		Path:                r.URL.Path,
		Data:                data,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if status > 0 {
		w.WriteHeader(status)
	}
	if err := srv.tmpl[page].ExecuteTemplate(w, "layout", pd); err != nil {
		// Headers may already be sent; log and move on. The error
		// text stays out of the log — template errors can quote
		// the data being rendered.
		srv.logError(r, "template_error", fmt.Sprintf("%s: %T", page, err))
	}
}

type errorData struct {
	Status  int
	Message string
	BackURL string
}

// safeBackURL keeps a same-origin Referer as a local path only:
// scheme, host and fragment are discarded, so the error page can
// never link off this application.
func safeBackURL(referer, host string) string {
	u, err := url.Parse(referer)
	if err != nil || u.Host != host || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return ""
	}
	if u.RawQuery != "" {
		return u.Path + "?" + u.RawQuery
	}
	return u.Path
}

// fail answers with an error page instead of a plain-text dead
// end: the shared layout (nav, back to the screen the person came
// from, dashboard) when the request is authenticated, a small
// standalone page otherwise. The status code and the message are
// exactly what the caller passed, as they were when this was plain
// text; the request facts ride on the response recorder
// (middleware.go), so the several hundred call sites did not have
// to learn about rendering.
func fail(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	var state *requestState
	for cur := w; cur != nil; {
		if rec, ok := cur.(*responseRecorder); ok {
			state = rec.state
			break
		}
		uw, ok := cur.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		cur = uw.Unwrap()
	}
	back := ""
	if state != nil {
		back = safeBackURL(state.referer, state.host)
	}
	if state != nil && state.srv != nil && state.user.ID > 0 {
		srv := state.srv
		users, _ := srv.store.ListUsers()
		unread, _ := srv.store.CountUnreadNotifications(state.user.ID)
		w.WriteHeader(status)
		pd := pageData{Title: "エラー", CurrentUser: state.user, Users: users,
			CSRFToken: state.csrf, DevAuth: srv.devAuth, UnreadNotifications: unread,
			Path: state.path, Data: errorData{Status: status, Message: msg, BackURL: back}}
		if err := srv.tmpl["error.html"].ExecuteTemplate(w, "layout", pd); err == nil {
			return
		}
		return // headers are sent; nothing honest is left to add
	}
	w.WriteHeader(status)
	fmt.Fprintf(w, "<!DOCTYPE html>\n<html lang=\"ja\"><head><meta charset=\"utf-8\">"+
		"<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">"+
		"<title>エラー - Shokai（照会）</title>"+
		"<style>body{font-family:sans-serif;margin:0;color:#222;background:#f6f6f4}"+
		"main{max-width:640px;margin:48px auto;padding:0 16px}"+
		".card{background:#fff;border:1px solid #ddd;border-radius:6px;padding:16px 20px}"+
		".error{background:#f6cfcf;padding:10px 14px;border-radius:4px}"+
		"a{color:#1f4e5f}:focus-visible{outline:3px solid #b85c00;outline-offset:2px}</style></head>"+
		"<body><main><h1>うまくいきませんでした</h1><div class=\"card\">"+
		"<p class=\"error\" role=\"alert\">%s</p>", html.EscapeString(msg))
	if back != "" {
		fmt.Fprintf(w, "<p><a href=\"%s\">前の画面に戻る</a></p>", html.EscapeString(back))
	}
	fmt.Fprintln(w, "<p><a href=\"/dashboard\">ダッシュボードへ</a>／<a href=\"/login\">ログインへ</a></p></div></main></body></html>")
}
