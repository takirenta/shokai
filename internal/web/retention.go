package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Retention review, hold, archive and the annual archive package
// (migration 0026; design and authority in store/retention.go).
//
// The candidates page and the package are always about the viewer's
// OWN unit — there is no unit parameter to widen — and staff/admin
// only: the package holds every recipient's submissions and private
// Q&A threads, exactly like the single-case ZIP, so a recipient
// unit, a watcher, a viewer and an administrator of another unit
// get nothing of it. External file bodies are in no package; the
// manifest and the readme say so plainly, with the references and
// declared hashes that are the ledger's whole record of them.

// archivedReadOnly is the web side of archived read-only: every POST
// under /cases/{id}/ is refused before its handler runs, whatever
// route is added later, except the retention transitions themselves
// and duplication (which writes only a new draft). The next edition
// is not an exception — it rewrites the source's series/cadence.
// An invisible case passes through untouched, so this layer is not
// an existence oracle: the handler makes its ordinary 404.
func (srv *Server) archivedReadOnly(next http.Handler) http.Handler {
	allowed := map[string]bool{
		"retention-review": true, "hold": true, "hold/release": true,
		"archive": true, "unarchive": true, "duplicate": true,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			if len(parts) >= 3 && parts[0] == "cases" && !allowed[strings.Join(parts[2:], "/")] {
				if id, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
					user := currentUser(r)
					if user.ID > 0 {
						if c, err := srv.store.GetCaseVisible(id, user.OrgID, user.ID); err == nil && c.IsArchived() {
							msg := "アーカイブ済みの案件は読み取り専用です。変更するには、取りまとめ部署が先にアーカイブを解除してください（複写はそのままできます）"
							if c.Kind == model.CaseKindExternalOutgoing {
								msg = "アーカイブ済みの旧記録は読み取り専用です。変更するには、取りまとめ部署が先にアーカイブを解除してください"
							}
							fail(w, http.StatusConflict, msg)
							return
						}
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// retentionCase resolves a transition's case: staff/admin of the
// consolidating unit, everyone else the same 404 as a nonexistent
// case. The store re-checks the actor inside the transaction.
func (srv *Server) retentionCase(w http.ResponseWriter, r *http.Request) (model.Case, bool) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return model.Case{}, false
	}
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return model.Case{}, false
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(id, user.OrgID, user.ID)
	if err != nil || !caseOwnedByOrg(c, nil, user.OrgID) {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return model.Case{}, false
	}
	return c, true
}

func retentionFail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrCaseArchived):
		fail(w, http.StatusConflict, "アーカイブ済みの案件です（読み取り専用）")
	case errors.Is(err, store.ErrCaseNotArchived):
		fail(w, http.StatusConflict, "アーカイブされていない案件です")
	case errors.Is(err, store.ErrCaseHeld):
		fail(w, http.StatusConflict, "法務・事務ホールド中の案件です。ホールドを解除するまでアーカイブできません")
	case errors.Is(err, store.ErrCaseNotHeld):
		fail(w, http.StatusConflict, "ホールドは設定されていません")
	case errors.Is(err, store.ErrCaseNotTerminal):
		fail(w, http.StatusConflict, "アーカイブできるのは終了した案件だけです（締切・完了／提出済／中止・無効）")
	case errors.Is(err, store.ErrInvalidRetention):
		fail(w, http.StatusBadRequest, "日付、またはホールドの種別・理由が不正です（理由は必須、1000文字まで）")
	case errors.Is(err, store.ErrRetentionAuthority):
		fail(w, http.StatusNotFound, "案件が見つかりません")
	default:
		fail(w, http.StatusInternalServerError, "保持・アーカイブの操作に失敗しました")
	}
}

func (srv *Server) retentionTransition(w http.ResponseWriter, r *http.Request, fn func(c model.Case) error) {
	c, ok := srv.retentionCase(w, r)
	if !ok {
		return
	}
	if err := fn(c); err != nil {
		retentionFail(w, err)
		return
	}
	if r.FormValue("return_to") == "archive" {
		year, err := strconv.Atoi(r.FormValue("year"))
		if err != nil || year < 2000 || year > 2100 {
			year = time.Now().In(jst).Year()
		}
		http.Redirect(w, r, fmt.Sprintf("/archive?year=%d", year), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d#retention", c.ID), http.StatusSeeOther)
}

func (srv *Server) setRetentionReview(w http.ResponseWriter, r *http.Request) {
	srv.retentionTransition(w, r, func(c model.Case) error {
		return srv.store.SetRetentionReviewDate(currentUser(r).ID, c.ID, r.FormValue("retention_review_date"))
	})
}

func (srv *Server) placeCaseHold(w http.ResponseWriter, r *http.Request) {
	srv.retentionTransition(w, r, func(c model.Case) error {
		return srv.store.PlaceCaseHold(currentUser(r).ID, c.ID, r.FormValue("hold_kind"), r.FormValue("hold_reason"))
	})
}

func (srv *Server) releaseCaseHold(w http.ResponseWriter, r *http.Request) {
	if !confirmChecked(w, r, "ホールドを解除する") {
		return
	}
	srv.retentionTransition(w, r, func(c model.Case) error {
		return srv.store.ReleaseCaseHold(currentUser(r).ID, c.ID)
	})
}

func (srv *Server) archiveCase(w http.ResponseWriter, r *http.Request) {
	srv.retentionTransition(w, r, func(c model.Case) error {
		return srv.store.ArchiveCase(currentUser(r).ID, c.ID)
	})
}

func (srv *Server) unarchiveCase(w http.ResponseWriter, r *http.Request) {
	srv.retentionTransition(w, r, func(c model.Case) error {
		return srv.store.UnarchiveCase(currentUser(r).ID, c.ID)
	})
}

// --- Annual candidates and package ------------------------------------

func archiveYear(r *http.Request) int {
	year, err := strconv.Atoi(r.URL.Query().Get("year"))
	if err != nil || year < 2000 || year > 2100 {
		return time.Now().In(jst).Year()
	}
	return year
}

type archivePageData struct {
	Year       int
	UnitName   string
	Candidates []model.Case
	Archived   []model.Case
}

// archivePage is the annual retention screen for the viewer's own
// unit: candidates whose review date is due by the end of the year,
// and what was archived in that year, with its package.
func (srv *Server) archivePage(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	user := currentUser(r)
	year := archiveYear(r)
	candidates, err := srv.store.ListArchiveCandidates(user.OrgID, year)
	if err != nil {
		fail(w, http.StatusInternalServerError, "アーカイブ候補の取得に失敗しました")
		return
	}
	archived, err := srv.store.ListArchivedCases(user.OrgID, year)
	if err != nil {
		fail(w, http.StatusInternalServerError, "アーカイブ済み案件の取得に失敗しました")
		return
	}
	data := archivePageData{Year: year, Candidates: candidates, Archived: archived}
	if org, err := srv.store.GetOrganization(user.OrgID); err == nil {
		data.UnitName = org.DisplayName()
	}
	srv.render(w, r, "archive.html", "保持・アーカイブ", data)
}

type archivePackageJSON struct {
	Format     string   `json:"format"`
	Version    int      `json:"version"`
	ExportedAt string   `json:"exported_at"`
	Year       int      `json:"archived_year"`
	UnitOrgID  int64    `json:"unit_org_id"`
	UnitName   string   `json:"unit_name"`
	Note       string   `json:"note"`
	CaseUIDs   []string `json:"case_uids"`
}

const archiveExternalNote = "外部ファイルの実体はこのパッケージに含まれていません。Shokaiが持つのは参照（経路・文書番号・保存先・ファイル名・申告サイズ・申告SHA-256）だけです。実体は元の決裁・承認システム、共有フォルダ、メール等にあります。申告ハッシュはサーバ未検証で、ハッシュなしは内容未固定です。"

// downloadArchivePackage exports one year of the viewer's own unit:
// every case archived in that year, each built by the single-case
// ZIP builder under cases/<UID>/, one manifest with computed and
// recorded hashes, and a readme. A missing or hash-mismatched live
// file fails the whole download before any header, as the case ZIP
// does. Drafts and source IPs are in no package.
func (srv *Server) downloadArchivePackage(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	release, ok := acquireHeavyExport(w)
	if !ok {
		return
	}
	defer release()
	user := currentUser(r)
	year := archiveYear(r)
	cases, err := srv.store.ListArchivedCases(user.OrgID, year)
	if err != nil {
		fail(w, http.StatusInternalServerError, "アーカイブ済み案件の取得に失敗しました")
		return
	}
	unitName := ""
	if org, err := srv.store.GetOrganization(user.OrgID); err == nil {
		unitName = org.DisplayName()
	}
	var items []zipItem
	addGenerated := func(name, kind string, body []byte) {
		sum := sha256.Sum256(body)
		items = append(items, zipItem{name: name, kind: kind, body: body,
			sha: hex.EncodeToString(sum[:]), size: int64(len(body))})
	}
	uids := []string{}
	rows := [][]string{{"UID", "種類", "件名", "ステータス", "保持見直し日", "ホールド", "アーカイブ日時（日本時間）", "アーカイブした人", "ZIP内フォルダ"}}
	var problems []string
	for _, c := range cases {
		uids = append(uids, c.UID())
		dir := "cases/" + c.UID()
		rows = append(rows, []string{c.UID(), c.KindLabel(), c.Title,
			model.CaseStatusLabel(c.Direction, c.Status), c.RetentionReviewDate, c.HoldLabel(),
			c.ArchivedAt.In(jst).Format("2006-01-02 15:04"), c.ArchivedByName, dir})
		caseItems, caseProblems, err := srv.buildCaseZIPItems(c, user)
		if err != nil {
			fail(w, http.StatusInternalServerError, "JSONの生成に失敗しました")
			return
		}
		for _, p := range caseProblems {
			problems = append(problems, c.UID()+" "+p)
		}
		for _, it := range caseItems {
			if it.name != "" {
				it.name = dir + "/" + it.name
			}
			it.note = strings.TrimSpace(c.UID() + "／" + it.note)
			items = append(items, it)
		}
	}
	if len(problems) > 0 {
		fail(w, http.StatusInternalServerError,
			"アーカイブパッケージを作成しませんでした。欠落または不一致のファイルがあります："+strings.Join(problems, "、")+"。データディレクトリと check コマンドを確認してください")
		return
	}
	meta, err := json.MarshalIndent(archivePackageJSON{
		Format: "shokai-archive-package", Version: exportFormatVersion,
		ExportedAt: time.Now().UTC().Format(time.RFC3339), Year: year,
		UnitOrgID: user.OrgID, UnitName: unitName,
		Note:     fmt.Sprintf("%d年にアーカイブした、自部署が取りまとめる案件だけです。下書きと送信元IPは含まれません。", year) + archiveExternalNote,
		CaseUIDs: uids,
	}, "", "  ")
	if err != nil {
		fail(w, http.StatusInternalServerError, "JSONの生成に失敗しました")
		return
	}
	readme := fmt.Sprintf("Shokai アーカイブパッケージ\n\n%d年にアーカイブした「%s」の案件 %d 件です（年はアーカイブした年で、期限や保持見直し日の年ではありません）。\n"+
		"各案件は cases/<UID>/ に、案件一式ZIPと同じ中身（全版・質疑・様式・履歴・最終提出）で入っています。manifest.csv が全ファイルのSHA-256（作成時に計算した値と、登録時に記録した値を別の列で）と、実体のない行（外部参照・非表示・削除済み）の一覧です。\n\n%s\n\n"+
		"下書きと送信元IPは含まれていません。事故対応で非表示の内容は非表示の記録だけです。アーカイブは削除ではありません。案件はShokaiにも残っています。\n",
		year, unitName, len(cases), archiveExternalNote)
	// Generated index files first in the manifest.
	generated := items
	items = nil
	addGenerated("README.txt", "このパッケージの説明", []byte(readme))
	addGenerated("archive.json", "パッケージ情報JSON", meta)
	addGenerated("cases.csv", "収録案件CSV", csvBytes(rows))
	items = append(items, generated...)

	if err := srv.store.Audit(user.ID, "export.archive_package", "export", 0,
		fmt.Sprintf("%d年のアーカイブパッケージをダウンロード（自部署 %d件）", year, len(cases))); err != nil {
		fail(w, 500, "監査ログを記録できないためダウンロードしません")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="shokai-archive-%d.zip"`, year))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	writeZIPItems(w, items)
}
