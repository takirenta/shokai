package store

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/transform"

	"shokai/internal/auth"
	"shokai/internal/model"
)

// Account CSV operations: users, and the external counterparty
// master (external_import.go).
//
// Both imports are preview-first. A preview parses the file and
// diffs every row against the database as it stands; nothing is
// written. Applying never trusts the preview the browser saw: the
// web layer keeps the uploaded bytes server-side behind a one-time
// token, and Apply re-parses and re-validates them, first outside
// and then again inside the transaction, refusing when the fresh
// plan differs from the previewed one (Fingerprint) — so a database
// that moved under the administrator gets a new preview, not a
// stale write. One import is one transaction, audit entries
// included: any error rolls the whole file back.
//
// Users, specifically:
//
//   - The columns are login_id,name,unit_code,role,active. There is
//     deliberately no password column, and a file carrying one is
//     refused: initial passwords are generated per account, forced
//     to change at first login, and exist in plaintext only in the
//     one result the administrator is shown — never in the database,
//     the audit log, a log line, or an export.
//   - A person absent from the file is never touched. Deactivation
//     is only ever an explicit active=0 row, because a partial HR
//     export must not disable everyone it forgot.
//   - The unit is named by its code (stable across renames), must be
//     an internal unit, and must be active unless the person is
//     already in it.
//   - A unit change for a person who watches cases needs the same
//     explicit keep-or-remove decision as the edit screen. The
//     preview shows counts only, never a case title: account
//     management is global, case visibility is not.
//   - The last-administrator guard is judged on the final state of
//     the whole organization (all units together), so handing
//     administration from one person to another in one file works,
//     and no file can leave the organization with no administrator.

// querier is *sql.DB or *sql.Tx: import plans are built both for a
// preview and again inside the apply transaction.
type querier interface {
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
	Exec(string, ...any) (sql.Result, error)
}

var (
	// ErrImportInvalid: the file has errors; the returned plan says where.
	ErrImportInvalid = errors.New("import file has errors")
	// ErrImportStale: the database changed since the preview.
	ErrImportStale = errors.New("import preview is stale")
	// ErrImportWatcherChoice: a unit change lacks its watcher decision.
	ErrImportWatcherChoice = errors.New("watcher decision missing")
)

// Import row actions.
const (
	ImportNew        = "new"
	ImportUpdate     = "update"
	ImportDeactivate = "deactivate"
	ImportUnchanged  = "unchanged"
	ImportError      = "error"
)

func importActionLabel(a string) string {
	switch a {
	case ImportNew:
		return "新規"
	case ImportUpdate:
		return "変更"
	case ImportDeactivate:
		return "無効化"
	case ImportUnchanged:
		return "変更なし"
	case ImportError:
		return "エラー"
	}
	return a
}

// MaxImportRows bounds one file. The web layer bounds the bytes;
// this bounds the work (and the preview page) even for tiny rows.
const MaxImportRows = 5000

// --- CSV reading: encoding, header, shape ------------------------------

type csvRecord struct {
	line   int
	fields []string
}

type csvTable struct {
	encoding   string
	delimiter  string // "CSV" or "TSV"
	header     map[string]int
	records    []csvRecord
	fileErrors []string
}

func (t csvTable) get(rec csvRecord, column string) string {
	i, ok := t.header[column]
	if !ok || i >= len(rec.fields) {
		return ""
	}
	return strings.TrimSpace(rec.fields[i])
}

// decodeCSV accepts UTF-8 (BOM or not, as Excel writes it) and
// Shift_JIS (as older office exports still write it). Valid UTF-8
// wins; anything else is read as Shift_JIS. UTF-16 is refused by
// name rather than silently mangled.
func decodeCSV(data []byte) (string, string, error) {
	switch {
	case bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}):
		rest := data[3:]
		if !utf8.Valid(rest) {
			return "", "", errors.New("UTF-8として読めません")
		}
		return string(rest), "UTF-8（BOM付き）", nil
	case bytes.HasPrefix(data, []byte{0xFF, 0xFE}), bytes.HasPrefix(data, []byte{0xFE, 0xFF}):
		return "", "", errors.New("UTF-16のCSVは読めません。UTF-8かShift_JISで保存し直してください")
	case utf8.Valid(data):
		return string(data), "UTF-8", nil
	default:
		out, _, err := transform.Bytes(japanese.ShiftJIS.NewDecoder(), data)
		if err != nil {
			return "", "", errors.New("Shift_JISとして読めません")
		}
		return string(out), "Shift_JIS", nil
	}
}

// readCSVTable decodes and checks the shape shared by both imports:
// the exact documented header (any order, nothing extra — an extra
// column is how a password column would sneak in), one field count,
// and a row bound. Shape problems are file errors; row problems are
// left to each import's own validation.
func readCSVTable(data []byte, columns []string) csvTable {
	return readDelimitedTable(data, columns, false)
}

// readDelimitedTable is readCSVTable plus, when allowTSV, the
// tab-separated shape a spreadsheet paste arrives in. The delimiter
// is read off the header line alone — the documented column names
// contain neither character, so a tab there is a TSV and anything
// else is a CSV; data rows are never sniffed.
func readDelimitedTable(data []byte, columns []string, allowTSV bool) csvTable {
	text, encoding, err := decodeCSV(data)
	if err != nil {
		return csvTable{fileErrors: []string{err.Error()}}
	}
	t := csvTable{encoding: encoding, delimiter: "CSV", header: map[string]int{}}
	r := csv.NewReader(strings.NewReader(text))
	if allowTSV {
		head := ""
		for _, line := range strings.Split(text, "\n") {
			if strings.TrimSpace(line) != "" {
				head = line
				break
			}
		}
		if strings.Contains(head, "\t") {
			t.delimiter = "TSV"
			r.Comma = '\t'
		}
	}
	r.FieldsPerRecord = -1
	var header []string
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.fileErrors = append(t.fileErrors, fmt.Sprintf("%sとして読めません（%v）", t.delimiter, err))
			return t
		}
		line, _ := r.FieldPos(0)
		if len(rec) > 32 {
			t.fileErrors = append(t.fileErrors, "列が多すぎます（32列まで）")
			return t
		}
		for _, field := range rec {
			if utf8.RuneCountInString(field) > 20000 {
				t.fileErrors = append(t.fileErrors, fmt.Sprintf("%d行目：項目が長すぎます", line))
				return t
			}
		}
		if len(t.fileErrors) >= 100 {
			t.fileErrors = append(t.fileErrors, "エラーが多すぎるため打ち切りました")
			return t
		}
		if header == nil {
			header = rec
			for i, h := range rec {
				h = strings.ToLower(strings.TrimSpace(h))
				if _, dup := t.header[h]; dup {
					t.fileErrors = append(t.fileErrors, fmt.Sprintf("見出し %q が重複しています", h))
				}
				t.header[h] = i
			}
			continue
		}
		if len(rec) != len(header) {
			t.fileErrors = append(t.fileErrors,
				fmt.Sprintf("%d行目：列数が見出しと合いません（%d列、見出しは%d列）", line, len(rec), len(header)))
			continue
		}
		t.records = append(t.records, csvRecord{line: line, fields: rec})
		if len(t.records) > MaxImportRows {
			t.fileErrors = append(t.fileErrors, fmt.Sprintf("1ファイルは%d行までです", MaxImportRows))
			return t
		}
	}
	if header == nil {
		t.fileErrors = append(t.fileErrors, "ファイルが空です")
		return t
	}
	want := map[string]bool{}
	for _, c := range columns {
		want[c] = true
		if _, ok := t.header[c]; !ok {
			t.fileErrors = append(t.fileErrors, fmt.Sprintf("見出しに %s がありません", c))
		}
	}
	for h := range t.header {
		if want[h] {
			continue
		}
		if strings.Contains(h, "password") || strings.Contains(h, "パスワード") {
			t.fileErrors = append(t.fileErrors, "パスワードの列は受け付けません。初期パスワードはシステムが利用者ごとに発行し、取り込み結果に一度だけ表示します")
		} else {
			t.fileErrors = append(t.fileErrors, fmt.Sprintf("見出し %q は使えません（列は %s）", h, strings.Join(columns, ",")))
		}
	}
	if len(t.records) == 0 && len(t.fileErrors) == 0 {
		t.fileErrors = append(t.fileErrors, "データ行がありません")
	}
	return t
}

func validImportEmail(s string) bool {
	if s == "" || len(s) > 254 || strings.Count(s, "@") != 1 {
		return false
	}
	local, domain, _ := strings.Cut(s, "@")
	if local == "" || domain == "" {
		return false
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// parseImportActive accepts what office files actually contain.
func parseImportActive(s string) (bool, bool) {
	switch strings.ToLower(s) {
	case "1", "true", "有効", "yes":
		return true, true
	case "0", "false", "無効", "no":
		return false, true
	}
	return false, false
}

func tooLong(s string, n int) bool { return utf8.RuneCountInString(s) > n }

func planFingerprint(plan any) string {
	b, _ := json.Marshal(plan)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (s *Store) importAudit(q querier, actorID int64, action, entityType string, entityID int64, detail string) error {
	return s.writeAudit(q, AuditRecord{actorID, action, entityType, entityID, detail})
}

// --- User import ---------------------------------------------------------

var userCSVColumns = []string{"login_id", "name", "unit_code", "role", "active"}

// UserCSVColumns is the documented header, for the upload screen.
func UserCSVColumns() string { return strings.Join(userCSVColumns, ",") }

type UserImportRow struct {
	Line     int
	LoginID  string
	Name     string
	UnitCode string
	UnitName string
	Role     string
	Active   bool
	Action   string
	Changes  []string
	Errors   []string

	UserID int64 // 0 = new account
	UnitID int64
	// WatcherCount is how many cases the person watches. A count,
	// never titles (see the file comment).
	WatcherCount       int
	NeedsWatcherChoice bool
	UnitChanged        bool
	RoleChanged        bool
	StatusChanged      bool
	WatcherAction      string // filled by the web layer for re-rendering only
}

func (r UserImportRow) ActionLabel() string { return importActionLabel(r.Action) }
func (r UserImportRow) RoleLabel() string   { return model.RoleLabel(r.Role) }

type UserImportPlan struct {
	Encoding   string
	ActorID    int64
	Rows       []UserImportRow
	FileErrors []string
}

func (p UserImportPlan) HasErrors() bool {
	if len(p.FileErrors) > 0 {
		return true
	}
	for _, r := range p.Rows {
		if len(r.Errors) > 0 {
			return true
		}
	}
	return false
}

func (p UserImportPlan) Count(action string) int {
	n := 0
	for _, r := range p.Rows {
		if r.Action == action {
			n++
		}
	}
	return n
}

// Fingerprint identifies exactly this diff against exactly this
// database state. WatcherAction is the administrator's answer, not
// part of the diff, so it is blanked before hashing.
func (p UserImportPlan) Fingerprint() string {
	rows := make([]UserImportRow, len(p.Rows))
	copy(rows, p.Rows)
	for i := range rows {
		rows[i].WatcherAction = ""
	}
	p.Rows = rows
	return planFingerprint(p)
}

// PreviewUserImport diffs a user CSV against the database. It
// writes nothing.
func (s *Store) PreviewUserImport(data []byte, actorID int64) (UserImportPlan, error) {
	return planUserImport(s.db, data, actorID)
}

func planUserImport(q querier, data []byte, actorID int64) (UserImportPlan, error) {
	t := readCSVTable(data, userCSVColumns)
	plan := UserImportPlan{Encoding: t.encoding, ActorID: actorID, FileErrors: t.fileErrors}
	if len(t.fileErrors) > 0 {
		return plan, nil
	}
	orgs, err := listOrganizationsRaw(q)
	if err != nil {
		return plan, err
	}
	byCode := map[string]model.Organization{}
	byID := map[int64]model.Organization{}
	for _, o := range orgs {
		byCode[o.Code] = o
		byID[o.ID] = o
	}
	users, err := listAuthUsers(q)
	if err != nil {
		return plan, err
	}
	byLogin := map[string]model.User{}
	for _, u := range users {
		byLogin[strings.ToLower(u.Email)] = u
	}
	watchers, err := watcherCounts(q)
	if err != nil {
		return plan, err
	}

	seen := map[string]int{}
	for _, rec := range t.records {
		row := UserImportRow{
			Line: rec.line, LoginID: t.get(rec, "login_id"), Name: t.get(rec, "name"),
			UnitCode: t.get(rec, "unit_code"),
		}
		bad := func(msg string) { row.Errors = append(row.Errors, msg) }

		if !validImportEmail(row.LoginID) {
			bad("login_id はメールアドレスの形にしてください")
		}
		if first, dup := seen[strings.ToLower(row.LoginID)]; dup && row.LoginID != "" {
			bad(fmt.Sprintf("login_id が%d行目と重複しています", first))
		} else {
			seen[strings.ToLower(row.LoginID)] = rec.line
		}
		if row.Name == "" {
			bad("name が空です")
		} else if tooLong(row.Name, 100) {
			bad("name が長すぎます（100文字まで）")
		}
		switch role := t.get(rec, "role"); role {
		case model.RoleAdmin, "管理者":
			row.Role = model.RoleAdmin
		case model.RoleStaff, "利用者":
			row.Role = model.RoleStaff
		case model.RoleViewer, "閲覧者":
			row.Role = model.RoleViewer
		default:
			row.Role = role
			bad("role は admin／staff／viewer（管理者／利用者／閲覧者）のどれかにしてください")
		}
		active, ok := parseImportActive(t.get(rec, "active"))
		if !ok {
			bad("active は 1（有効）か 0（無効化）にしてください")
		}
		row.Active = active

		existing, isExisting := byLogin[strings.ToLower(row.LoginID)]
		if isExisting {
			row.UserID = existing.ID
			row.WatcherCount = watchers[existing.ID]
			// The login ID is the key, so the stored spelling stays;
			// a case-only difference is the same person, not a new one.
			row.LoginID = existing.Email
		}
		unit, unitOK := byCode[row.UnitCode]
		switch {
		case row.UnitCode == "":
			bad("unit_code が空です")
		case !unitOK:
			bad(fmt.Sprintf("部署コード %q がありません", row.UnitCode))
		case unit.Kind != model.OrgKindInternal:
			bad(fmt.Sprintf("部署コード %q は外部組織です。外部組織にアカウントは作りません", row.UnitCode))
		case !unit.Active && !(isExisting && existing.OrgID == unit.ID):
			bad(fmt.Sprintf("部署 %s は廃止されています", unit.DisplayName()))
		default:
			row.UnitID, row.UnitName = unit.ID, unit.DisplayName()
		}

		if len(row.Errors) == 0 {
			switch {
			case !isExisting && !row.Active:
				bad("未登録の login_id を active=0 で作ることはできません")
			case !isExisting:
				row.Action = ImportNew
				row.Changes = append(row.Changes, "新規アカウント（初期パスワードを発行し、初回ログインで変更）")
			default:
				if row.Name != existing.Name {
					row.Changes = append(row.Changes, fmt.Sprintf("氏名：%s→%s", existing.Name, row.Name))
				}
				if row.UnitID != existing.OrgID {
					row.UnitChanged = true
					row.Changes = append(row.Changes,
						fmt.Sprintf("所属部署：%s→%s", byID[existing.OrgID].DisplayName(), row.UnitName))
				}
				if row.Role != model.EffectiveRole(existing.Role) {
					row.RoleChanged = true
					row.Changes = append(row.Changes,
						fmt.Sprintf("役割：%s→%s", model.RoleLabel(existing.Role), model.RoleLabel(row.Role)))
				}
				switch {
				case !row.Active && !existing.Disabled:
					row.StatusChanged = true
					row.Changes = append(row.Changes, "無効化")
				case row.Active && existing.Disabled:
					row.StatusChanged = true
					row.Changes = append(row.Changes, "有効化（パスワードは以前のまま。必要なら再発行してください）")
				}
				if actorID > 0 && existing.ID == actorID && (row.RoleChanged || (!row.Active && !existing.Disabled)) {
					bad("自分自身の役割変更・無効化はCSVではできません")
				}
				row.NeedsWatcherChoice = row.UnitChanged && row.WatcherCount > 0
				switch {
				case !row.Active && !existing.Disabled:
					row.Action = ImportDeactivate
				case len(row.Changes) > 0:
					row.Action = ImportUpdate
				default:
					row.Action = ImportUnchanged
				}
			}
		}
		if len(row.Errors) > 0 {
			row.Action = ImportError
			row.NeedsWatcherChoice = false
		}
		plan.Rows = append(plan.Rows, row)
	}

	// Last administrator, on the final state of the whole
	// organization. Only judged for a file that is otherwise clean:
	// with row errors the final state is not defined.
	if !plan.HasErrors() {
		admin := map[int64]bool{}
		for _, u := range users {
			admin[u.ID] = !u.Disabled && model.EffectiveRole(u.Role) == model.RoleAdmin &&
				byID[u.OrgID].Kind == model.OrgKindInternal
		}
		initial, final := 0, 0
		for _, v := range admin {
			if v {
				initial++
			}
		}
		for _, r := range plan.Rows {
			if r.UserID > 0 {
				admin[r.UserID] = r.Active && r.Role == model.RoleAdmin
			} else if r.Active && r.Role == model.RoleAdmin {
				final++ // a new administrator
			}
		}
		for _, v := range admin {
			if v {
				final++
			}
		}
		if initial > 0 && final == 0 {
			plan.FileErrors = append(plan.FileErrors,
				"このファイルを取り込むと、組織全体で有効な管理者がいなくなります")
		}
	}
	return plan, nil
}

func listAuthUsers(q querier) ([]model.User, error) {
	rows, err := q.Query(authUserSelect + ` ORDER BY org_id, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.User
	for rows.Next() {
		u, err := scanAuthUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func watcherCounts(q querier) (map[int64]int, error) {
	rows, err := q.Query(`SELECT user_id, COUNT(*) FROM case_watchers GROUP BY user_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// IssuedAccount is one created account with its generated initial
// password. The plaintext lives only here, for the one result page.
type IssuedAccount struct {
	LoginID  string
	Name     string
	UnitName string
	Role     string
	Password string
	// ExpiresAt is when the initial password stops working
	// (InitialPasswordTTL from the import), exactly as stored, so
	// the result page and any slip printed from it can say by when
	// the person has to sign in.
	ExpiresAt time.Time
}

func (a IssuedAccount) RoleLabel() string { return model.RoleLabel(a.Role) }

type UserImportResult struct {
	Plan   UserImportPlan
	Issued []IssuedAccount
}

// ApplyUserImport re-validates the exact bytes and writes the whole
// file in one transaction. expected is the preview's Fingerprint;
// watcherActions answers, by line, "keep" or "remove" for every row
// that needs the decision. Passwords are generated and hashed before
// the transaction opens (Argon2id is slow on purpose, and the single
// SQLite connection should not be held through it), then the plan is
// rebuilt inside the transaction and must still match.
func (s *Store) ApplyUserImport(data []byte, actorID int64, expected string, watcherActions map[int]string) (UserImportResult, error) {
	plan, err := planUserImport(s.db, data, actorID)
	if err != nil {
		return UserImportResult{}, err
	}
	if err := checkUserPlan(plan, expected, watcherActions); err != nil {
		return UserImportResult{Plan: plan}, err
	}

	type issued struct {
		account IssuedAccount
		hash    string
	}
	byLine := map[int]issued{}
	used := map[string]bool{}
	for _, r := range plan.Rows {
		if r.Action != ImportNew {
			continue
		}
		var pw string
		for {
			pw, err = GenerateInitialPassword()
			if err != nil {
				return UserImportResult{Plan: plan}, err
			}
			if !used[pw] && auth.ValidatePassword(pw, r.LoginID, "") == nil {
				break
			}
		}
		used[pw] = true
		hash, err := auth.HashPassword(pw)
		if err != nil {
			return UserImportResult{Plan: plan}, err
		}
		byLine[r.Line] = issued{IssuedAccount{
			LoginID: r.LoginID, Name: r.Name, UnitName: r.UnitName, Role: r.Role, Password: pw}, hash}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return UserImportResult{Plan: plan}, err
	}
	defer tx.Rollback()
	fresh, err := planUserImport(tx, data, actorID)
	if err != nil {
		return UserImportResult{Plan: plan}, err
	}
	if err := checkUserPlan(fresh, expected, watcherActions); err != nil {
		return UserImportResult{Plan: fresh}, err
	}
	plan = fresh

	// One expiry for the whole file, taken now that the accounts are
	// actually being written rather than when the hashing started
	// (a large file spends real time in Argon2id): everyone issued
	// from this import has the same deadline to be told.
	expiresAt := initialPasswordExpiry(time.Now())
	result := UserImportResult{Plan: plan}
	for _, r := range plan.Rows {
		switch r.Action {
		case ImportUnchanged:
			continue
		case ImportNew:
			iss, ok := byLine[r.Line]
			if !ok {
				return UserImportResult{Plan: plan}, ErrImportStale
			}
			res, err := tx.Exec(`INSERT INTO users (org_id, name, email, role, password_hash, must_change_password, disabled, initial_password_expires_at)
				VALUES (?, ?, ?, ?, ?, 1, 0, ?)`, r.UnitID, r.Name, r.LoginID, r.Role, iss.hash,
				expiresAt.Format(time.RFC3339))
			if err != nil {
				return UserImportResult{Plan: plan}, fmt.Errorf("%d行目: %w", r.Line, err)
			}
			id, _ := res.LastInsertId()
			if err := s.importAudit(tx, actorID, "auth.user_create", "user", id,
				fmt.Sprintf("利用者CSVでユーザーを作成（%s／%s／%s／%s）", r.Name, r.LoginID, r.UnitName, model.RoleLabel(r.Role))); err != nil {
				return UserImportResult{Plan: plan}, err
			}
			iss.account.ExpiresAt = expiresAt
			result.Issued = append(result.Issued, iss.account)
		default:
			disabled := 0
			if !r.Active {
				disabled = 1
			}
			if _, err := tx.Exec(`UPDATE users SET org_id=?, name=?, role=?, disabled=? WHERE id=?`,
				r.UnitID, r.Name, r.Role, disabled, r.UserID); err != nil {
				return UserImportResult{Plan: plan}, fmt.Errorf("%d行目: %w", r.Line, err)
			}
			changes := append([]string{}, r.Changes...)
			if r.NeedsWatcherChoice {
				if watcherActions[r.Line] == "remove" {
					removed, err := removeWatchersTx(tx, r.UserID)
					if err != nil {
						return UserImportResult{Plan: plan}, err
					}
					for _, caseID := range removed {
						if err := s.importAudit(tx, actorID, "case.watcher_remove", "case", caseID,
							fmt.Sprintf("%s の所属変更に伴い関係者から外した", r.Name)); err != nil {
							return UserImportResult{Plan: plan}, err
						}
					}
					changes = append(changes, fmt.Sprintf("関係者%d件を解除", len(removed)))
				} else {
					changes = append(changes, fmt.Sprintf("関係者%d件を維持", r.WatcherCount))
				}
			}
			// Unit, role and disabled are authorization inputs.
			if r.UnitChanged || r.RoleChanged || r.StatusChanged {
				if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id=?`, r.UserID); err != nil {
					return UserImportResult{Plan: plan}, err
				}
				changes = append(changes, "セッションを無効化")
			}
			action := "auth.user_update"
			if r.Action == ImportDeactivate {
				action = "auth.user_disable"
			}
			if err := s.importAudit(tx, actorID, action, "user", r.UserID,
				"利用者CSVでユーザーを編集（"+strings.Join(changes, "／")+"）"); err != nil {
				return UserImportResult{Plan: plan}, err
			}
		}
	}
	if err := s.importAudit(tx, actorID, "admin.user_import", "user", 0, fmt.Sprintf(
		"利用者CSVを取り込み（新規%d・変更%d・無効化%d・変更なし%d。ファイルにない利用者は変更していない）",
		plan.Count(ImportNew), plan.Count(ImportUpdate), plan.Count(ImportDeactivate), plan.Count(ImportUnchanged))); err != nil {
		return UserImportResult{Plan: plan}, err
	}
	if err := tx.Commit(); err != nil {
		return UserImportResult{Plan: plan}, err
	}
	return result, nil
}

func checkUserPlan(plan UserImportPlan, expected string, watcherActions map[int]string) error {
	if plan.HasErrors() {
		return ErrImportInvalid
	}
	if expected != "" && plan.Fingerprint() != expected {
		return ErrImportStale
	}
	for _, r := range plan.Rows {
		if r.NeedsWatcherChoice {
			if a := watcherActions[r.Line]; a != "keep" && a != "remove" {
				return ErrImportWatcherChoice
			}
		}
	}
	return nil
}

func removeWatchersTx(tx *sql.Tx, userID int64) ([]int64, error) {
	rows, err := tx.Query(`SELECT case_id FROM case_watchers WHERE user_id=? ORDER BY case_id`, userID)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	_, err = tx.Exec(`DELETE FROM case_watchers WHERE user_id=?`, userID)
	return ids, err
}
