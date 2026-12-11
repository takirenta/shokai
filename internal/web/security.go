package web

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"shokai/internal/model"
)

var csvNumber = regexp.MustCompile(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?$`)

// safeCSVCell prevents spreadsheet formula execution. Legitimate
// plain numbers (including signed/decimals) are unchanged.
func safeCSVCell(s string) string {
	t := strings.TrimLeft(s, " \t\r\n")
	if t == "" || csvNumber.MatchString(t) {
		return s
	}
	if strings.ContainsRune("=+-@\t\r", rune(t[0])) || strings.HasPrefix(t, "|") || strings.HasPrefix(t, "%") {
		return "'" + s
	}
	return s
}
func safeCSVRow(row []string) []string {
	out := make([]string, len(row))
	for i, v := range row {
		out[i] = safeCSVCell(v)
	}
	return out
}

type safeCSVWriter struct{ w *csv.Writer }

func (w safeCSVWriter) Write(row []string) error { return w.w.Write(safeCSVRow(row)) }
func (w safeCSVWriter) Flush()                   { w.w.Flush() }

// sanitizeAuditEntry is the common-audience view. Private extension
// reasons/memos live only in the extension record for consolidator
// (a hold's reason likewise stays in the raw row and the
// consolidating unit's case page, never common history);
// and requesting unit; linked-case IDs/titles and deleted-file
// names (including legacy audit text) never ride common history.
func sanitizeAuditEntry(e model.AuditEntry, deletedNames []string) model.AuditEntry {
	switch e.Action {
	case "case.extension_request":
		e.Detail = "期限延長が依頼されました"
		return e
	case "case.extension_approved":
		e.Detail = "期限延長依頼が承認されました"
		return e
	case "case.extension_rejected":
		e.Detail = "期限延長依頼が却下されました"
		return e
	case "case.duplicated":
		e.Detail = "複写・次回分として作成されました"
		return e
	case "case.periodic_link":
		e.Detail = "前回分と結び付けられました"
		return e
	case "case.hold_place":
		e.Detail = "法務・事務ホールドが設定されました"
		return e
	case "case.hold_release":
		e.Detail = "法務・事務ホールドが解除されました"
		return e
	case "attachment.delete":
		e.Detail = "添付ファイルが削除されました"
		return e
	}
	for _, n := range deletedNames {
		if n != "" && strings.Contains(e.Detail, n) {
			e.Detail = "削除済み添付に関する操作"
			break
		}
	}
	return e
}

func (srv *Server) sanitizeAuditEntries(entries []model.AuditEntry) []model.AuditEntry {
	names := map[int64][]string{}
	out := make([]model.AuditEntry, len(entries))
	for i, e := range entries {
		if e.EntityType == "case" && e.EntityID > 0 {
			if _, ok := names[e.EntityID]; !ok {
				names[e.EntityID] = nil
				if atts, err := srv.store.ListAttachmentsAll(e.EntityID); err == nil {
					for _, a := range atts {
						if !a.DeletedAt.IsZero() {
							names[e.EntityID] = append(names[e.EntityID], a.FileName)
						}
					}
				}
			}
		}
		out[i] = sanitizeAuditEntry(e, names[e.EntityID])
	}
	return out
}

var heavyExportSem = make(chan struct{}, 2)

func acquireHeavyExport(w http.ResponseWriter) (func(), bool) {
	select {
	case heavyExportSem <- struct{}{}:
		return func() { <-heavyExportSem }, true
	default:
		fail(w, http.StatusTooManyRequests, "大きなエクスポートが実行中です。少し待ってから再度お試しください")
		return func() {}, false
	}
}

func referencedUserIDs(v any) map[int64]bool {
	b, _ := json.Marshal(v)
	var x any
	_ = json.Unmarshal(b, &x)
	out := map[int64]bool{}
	var walk func(any)
	walk = func(v any) {
		switch z := v.(type) {
		case map[string]any:
			for k, val := range z {
				if strings.HasSuffix(k, "user_id") {
					if n, ok := val.(float64); ok && n > 0 {
						out[int64(n)] = true
					}
				}
				walk(val)
			}
		case []any:
			for _, e := range z {
				walk(e)
			}
		}
	}
	walk(x)
	return out
}

func validUploadFileName(name string) error {
	if utf8.RuneCountInString(name) > 200 || len(name) > 255 {
		return errors.New("ファイル名が長すぎます")
	}
	for _, r := range name {
		if unicode.IsControl(r) || (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069') || r == '\ufeff' {
			return errors.New("ファイル名に使えない文字があります")
		}
	}
	stem := strings.ToUpper(strings.TrimSuffix(name, filepath.Ext(name)))
	stem = strings.TrimRight(stem, ". ")
	if stem == "CON" || stem == "PRN" || stem == "AUX" || stem == "NUL" || (len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && stem[3] >= '1' && stem[3] <= '9') {
		return errors.New("予約されたファイル名は使えません")
	}
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return errors.New("ファイル名が不正です")
	}
	return nil
}

// syncDir fsyncs a directory so a new entry in it survives a crash,
// not just the file's bytes (the caller Syncs the file itself
// first). On Windows it is a no-op: os.Open gives a read-only handle
// and File.Sync (FlushFileBuffers) rejects one, so the call would
// fail every upload there. That leaves directory-entry durability
// on Windows to NTFS metadata journaling rather than an explicit
// flush; the file-data Sync before it still runs on every platform.
// (store.syncDirPath is the same.)
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

var argon2Sem = make(chan struct{}, 4)

// argon2Wait is how long a login queues for a hashing slot before
// being told to retry. A deadline-morning sign-in burst is dozens of
// correct passwords at once; refusing them instantly (and, worse,
// counting the refusal as a failure) locked correct users out.
var argon2Wait = 10 * time.Second

func acquireArgon2(ctx context.Context) (func(), bool) {
	timer := time.NewTimer(argon2Wait)
	defer timer.Stop()
	select {
	case argon2Sem <- struct{}{}:
		return func() { <-argon2Sem }, true
	case <-timer.C:
		return func() {}, false
	case <-ctx.Done():
		return func() {}, false
	}
}
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func validFieldLengths(r *http.Request) bool {
	if len(r.PostForm) > 5000 {
		return false
	}
	for k, vals := range r.PostForm {
		if len(vals) > 5000 {
			return false
		}
		if k == "table" {
			continue
		} // import table has byte/row/column caps
		limit := 10000
		switch {
		case k == "title" || k == "name" || k == "code" || k == "email" || k == "login_id" || strings.HasPrefix(k, "contact_"):
			limit = 500
		case strings.Contains(k, "password"):
			limit = 1024
		case k == "description" || k == "body" || strings.HasPrefix(k, "q_"):
			limit = 20000
		case strings.HasSuffix(k, "_label") || strings.HasSuffix(k, "_section") || strings.HasSuffix(k, "_unit"):
			limit = 1000
		case k == "doc_number":
			limit = 1000
		}
		for _, v := range vals {
			if utf8.RuneCountInString(v) > limit {
				return false
			}
		}
	}
	return true
}
