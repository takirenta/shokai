package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"shokai/internal/model"
)

// The outermost HTTP layer: security headers, a server-generated
// request ID, one JSON log line per request, panic recovery, and
// the whole-request body limits. Deployment facts come from the
// operator (deployment.go), never from X-Forwarded-* headers.

// --- Body limits --------------------------------------------------------
//
// The per-file (20 MiB) and per-request (10 files) upload policy
// lives in attachments.go, but it can only judge a request that has
// already been read. These limits bound the reading itself, and
// they are applied — and the body parsed — before CSRF checking
// touches r.FormValue, because FormValue would otherwise parse an
// unbounded multipart body into temp files just to find the token.
// Handlers that call ParseMultipartForm again get the form parsed
// here (a second call is a no-op in net/http), so a handler
// ignoring that call's error can no longer swallow an over-limit
// body: the request was already refused with a 413, before any
// handler — and therefore before any file was written anywhere but
// multipart temp space, which is removed when the request ends.
const (
	// 10 files x 20 MiB, plus 2 MiB for the form fields and
	// multipart framing around them.
	maxMultiUploadBytes = 202 << 20
	// The case-attachment endpoint takes one file: 20 MiB + the
	// same 2 MiB of form and framing.
	maxSingleUploadBytes = 22 << 20
	// Every other POST is a plain form. The largest real ones (case
	// editing, an import apply with a decision per CSV line) are
	// orders of magnitude below this.
	maxFormBytes = 2 << 20
	// Multipart memory before file parts spill to temp files; the
	// value the upload handlers always passed.
	multipartMemoryBytes = 8 << 20
)

// bodyLimits is the production limits above, held on the Server so
// tests can shrink them instead of allocating 200 MB to prove a
// 413. Nothing outside tests changes them.
type bodyLimits struct {
	multiUpload, singleUpload, csvImport, form, memory int64
}

func defaultBodyLimits() bodyLimits {
	return bodyLimits{
		multiUpload:  maxMultiUploadBytes,
		singleUpload: maxSingleUploadBytes,
		// The CSV imports' long-standing limit: a 2 MiB file plus
		// framing (accounts_import.go).
		csvImport: maxImportFileBytes + 64<<10,
		form:      maxFormBytes,
		memory:    multipartMemoryBytes,
	}
}

// The upload endpoints, by route shape. The answer endpoint is a
// multi-file upload even for form cases (one route serves both,
// and which kind a case is, is a database question this layer does
// not ask). Next-edition and duplicate carry no files. The units
// CSV joins the two previewed imports under the CSV limit; it
// previously had no whole-request limit at all. The bulk reference
// table (paste or file) is under the same limit.
var (
	multiUploadPath  = regexp.MustCompile(`^(/cases|/cases/[^/]+/final-submission|/cases/[^/]+/recipients/[^/]+/answer)$`)
	singleUploadPath = regexp.MustCompile(`^/cases/[^/]+/attachments$`)
	csvImportPaths   = map[string]bool{
		"/admin/users/import/preview":         true,
		"/admin/orgs/external/import/preview": true,
		"/admin/orgs/import":                  true,
		"/bulk-references/preview":            true,
		"/bulk-cases/preview":                 true,
	}
)

// bodyLimitFor returns the whole-request limit and the 413 message
// for a POST path. The messages name the policy the user can act
// on, not the byte count of the framing allowance.
func (l bodyLimits) bodyLimitFor(path string) (int64, string) {
	switch {
	case multiUploadPath.MatchString(path):
		return l.multiUpload, "送信全体が大きすぎます。ファイルは1件20MBまで、1回に10件までです。何も登録していません"
	case singleUploadPath.MatchString(path):
		return l.singleUpload, "ファイルが大きすぎます。添付は1件20MBまでです。何も登録していません"
	case csvImportPaths[path]:
		return l.csvImport, "CSV・TSVは2MBまでです。何も取り込んでいません"
	default:
		return l.form, "送信内容が大きすぎます。何も登録していません"
	}
}

// limitAndParseBody bounds and parses a POST body. It returns a
// cleanup that removes multipart temp files (call it when the
// request is done) and false when the request has been answered
// already — 413 over the limit, 400 for a body that does not
// parse. Non-POST requests carry no form here and pass through.
func (srv *Server) limitAndParseBody(w http.ResponseWriter, r *http.Request) (func(), bool) {
	noop := func() {}
	if r.Method != http.MethodPost {
		return noop, true
	}
	limit, tooLarge := srv.limits.bodyLimitFor(r.URL.Path)
	if r.ContentLength > limit {
		fail(w, http.StatusRequestEntityTooLarge, tooLarge)
		return noop, false
	}
	// ContentLength is a claim (and absent when chunked); the
	// reader is the enforcement.
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	var err error
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType == "multipart/form-data" {
		err = r.ParseMultipartForm(srv.limits.memory)
	} else {
		err = r.ParseForm()
	}
	if err != nil {
		// A failed multipart read has already removed its own temp
		// files (mime/multipart), and no handler ran, so nothing is
		// left behind either way.
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			fail(w, http.StatusRequestEntityTooLarge, tooLarge)
		} else {
			fail(w, http.StatusBadRequest, "フォームの解析に失敗しました。何も登録していません")
		}
		return noop, false
	}
	if !validFieldLengths(r) {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
		fail(w, http.StatusBadRequest, "入力項目が長すぎます。何も登録していません")
		return noop, false
	}
	if r.MultipartForm != nil {
		return func() { _ = r.MultipartForm.RemoveAll() }, true
	}
	return noop, true
}

// --- Request ID, logging, headers, recovery -----------------------------

type requestStateKey struct{}

// requestState rides the context so the outer middleware can log
// what inner layers learn (who the user turned out to be) without
// any layer re-reading headers or bodies.
type requestState struct {
	id     string
	userID int64
	// What the error page needs (server.go fail): filled in here
	// and by withAuthCtx, because fail's call sites hold only the
	// response writer.
	srv     *Server
	user    model.User
	csrf    string
	path    string
	referer string
	host    string
}

func stateOf(r *http.Request) *requestState {
	if s, ok := r.Context().Value(requestStateKey{}).(*requestState); ok {
		return s
	}
	return nil
}

var requestIDFallback atomic.Uint64

// newRequestID is always generated here. An incoming X-Request-ID
// is ignored: a caller-chosen ID could collide with, or frame,
// another request in the log.
func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("req-%d-%d", time.Now().UnixNano(), requestIDFallback.Add(1))
	}
	return hex.EncodeToString(b[:])
}

// jsonLogger writes one JSON object per line. Fields are chosen so
// a log line can never carry a password, token, cookie, CSRF
// value, file content or submitted filename: no query string (it
// holds searches), no headers, no body, no form values.
type jsonLogger struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *jsonLogger) log(fields map[string]any) {
	if l == nil || l.w == nil {
		return
	}
	fields["time"] = time.Now().UTC().Format(time.RFC3339Nano)
	line, err := json.Marshal(fields)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = l.w.Write(append(line, '\n'))
}

// logError records an internal failure against the request, when
// there is one. detail must stay free of user data; callers pass
// fixed labels and database errors, never form values or filenames.
func (srv *Server) logError(r *http.Request, event, detail string) {
	fields := map[string]any{"event": event, "level": "error", "detail": detail}
	if r != nil {
		if s := stateOf(r); s != nil {
			fields["request_id"] = s.id
		}
	}
	srv.logger.log(fields)
}

// responseRecorder tracks status and size for the access log, and
// whether anything was written (panic recovery may only answer 500
// when nothing has been sent).
type responseRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
	wrote  bool
	state  *requestState
}

func (w *responseRecorder) WriteHeader(status int) {
	if !w.wrote {
		w.status, w.wrote = status, true
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseRecorder) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the real writer
// (flushing, deadlines); downloads keep working through it.
func (w *responseRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// securityHeaders sets the headers every response carries,
// downloads included (their Content-Type and Content-Disposition
// are the handlers' and are not touched here).
//
// The CSP fits the templates as they are: no external anything, but
// inline <script>, <style>, style attributes and one onchange, so
// script and style need 'unsafe-inline'. That still blocks loading
// code or styles from another origin, framing, plugins, a hijacked
// <base>, and forms posting anywhere but here. Dropping
// 'unsafe-inline' would take nonces through every template — a
// deliberate later step, not a header tweak.
//
// Cache-Control: no-store on everything: every page is
// authenticated and personal, there are no static assets, and the
// health endpoint must not be cached either.
func (srv *Server) securityHeaders(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; object-src 'none'; base-uri 'self'; frame-ancestors 'none'; form-action 'self'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	// same-origin, not no-referrer: the dev user switcher returns
	// via Referer, and no referrer leaves this origin either way.
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
	h.Set("Cache-Control", "no-store")
	if srv.deployment.publicHTTPS() || r.TLS != nil {
		// No includeSubDomains: Shokai does not know what else the
		// organization serves beside it.
		h.Set("Strict-Transport-Security", "max-age=31536000")
	}
}

// observe is the outermost middleware: request ID and headers on
// the way in, panic recovery and one access-log line on the way
// out. The remote address is RemoteAddr only — behind a proxy that
// is the proxy, exactly as the audit log records it.
func (srv *Server) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		state := &requestState{id: newRequestID(), srv: srv, path: r.URL.Path, referer: r.Referer(), host: r.Host}
		r = r.WithContext(context.WithValue(r.Context(), requestStateKey{}, state))
		srv.securityHeaders(w, r)
		w.Header().Set("X-Request-ID", state.id)
		rec := &responseRecorder{ResponseWriter: w, status: http.StatusOK, state: state}
		defer func() {
			if p := recover(); p != nil {
				// The panic value itself is not logged — it can
				// carry whatever the panicking code was holding.
				// Its type and the stack (code locations only) are
				// what debugging needs.
				srv.logger.log(map[string]any{
					"event": "panic", "level": "error", "request_id": state.id,
					"method": r.Method, "path": logPath(r),
					"panic_type": fmt.Sprintf("%T", p), "stack": string(debug.Stack()),
				})
				if !rec.wrote {
					fail(rec, http.StatusInternalServerError, "内部エラーが発生しました。管理者に、発生時刻とリクエストID（"+state.id+"）を伝えてください")
				}
			}
			fields := map[string]any{
				"event": "http_request", "request_id": state.id,
				"method": r.Method, "path": logPath(r),
				"status": rec.status, "bytes": rec.bytes,
				"duration_ms": float64(time.Since(start).Microseconds()) / 1000,
				"remote_ip":   sourceIP(r),
			}
			if state.userID > 0 {
				fields["user_id"] = state.userID
			}
			srv.logger.log(fields)
		}()
		next.ServeHTTP(rec, r)
	})
}

// logPath is the path alone — never the query, which holds search
// terms — capped so a crafted URL cannot bloat the log.
func logPath(r *http.Request) string {
	p := r.URL.Path
	if len(p) > 512 {
		p = p[:512]
	}
	return p
}
