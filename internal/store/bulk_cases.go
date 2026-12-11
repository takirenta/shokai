package store

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"shokai/internal/model"
)

// Case creation from a table: several draft cases at once, not one
// case with many recipients. The recipient picker on the ordinary
// creation screen already searches and selects everything visible,
// so addressing one case widely is not the friction; re-typing a
// year's list of inquiries — a spreadsheet somebody already keeps —
// is. One row is one draft, previewed first, applied in one
// transaction, exactly as the bulk reference table works.
//
// The decisions that keep the drafts usable and the ledger honest:
//
//   - Drafts only, never issued, never notified. That limits the
//     table to internal-origin cases, the only new cases with a
//     draft. An external-origin case has no draft state — creating
//     one is 受付, immediately visible to the responsible units —
//     so its registration stays on the individual screen, where
//     the origin, the internal deadline and the original document
//     are in front of the person. The row error says so rather
//     than silently receiving work. The kind column stays for
//     compatibility with tables people already keep: internal,
//     起点：組織内 and the former 組織内照会 are accepted, and a legacy
//     external-outgoing value or label gets a clear row error
//     instead of a new case.
//   - File cases only (reference by default, upload as the stated
//     exception). A direct-form case without its questions is an
//     unusable draft, and a question definition does not fit a
//     table row; form cases are created individually.
//   - The sender and consolidating unit are always the actor's own
//     unit, as on the individual screen, so there is no sender
//     column to get wrong. The owner is the actor unless a login ID
//     names an enabled worker of the same unit. Recipients are
//     exact codes of active internal units, never the actor's own
//     and never an external organization. Nothing is guessed and
//     no master row is created from here.
//   - Duplicate titles are not necessarily duplicates (the same
//     survey to different recipients is ordinary), so an exact
//     duplicate row in the table and an identical kind/title/
//     deadline already owned by the actor's unit are warnings on
//     the preview, never errors and never a silent skip. The
//     single-use preview token stops a double apply; a later
//     re-upload is the person's decision, made with the warning
//     in front of them.
//   - No cadence column: a periodic series is a decision about
//     editions, taken on the case or through the next-edition
//     preview, not a spreadsheet cell.

const maxBulkCases = 500

var bulkCaseColumns = []string{
	"kind", "title", "deadline", "deadline_time", "file_handoff",
	"recipient_codes", "owner_login_id", "description",
	"doc_number", "basis",
}

// BulkCaseColumns is the documented header, for the screen.
func BulkCaseColumns() string { return strings.Join(bulkCaseColumns, ",") }

type BulkCaseRow struct {
	Line          int
	Kind          string // normalized, or as pasted when invalid
	Title         string
	Deadline      string // normalized YYYY-MM-DD or ""
	DeadlineTime  string // normalized HH:MM or ""
	FileHandoff   string
	RecipientIDs  []int64
	RecipientText []string // "名前（コード）", in table order
	OwnerUserID   int64
	OwnerName     string
	OwnerLoginID  string
	Description   string
	DocNumber     string
	Basis         string
	Warnings      []string
	Errors        []string

	CaseID int64  // set by apply
	UID    string // set by apply
}

func (r BulkCaseRow) KindLabel() string { return model.CaseKindLabel(r.Kind) }
func (r BulkCaseRow) DeadlineText() string {
	return model.DeadlineText(r.Deadline, r.DeadlineTime)
}
func (r BulkCaseRow) FileHandoffLabel() string { return model.FileHandoffLabel(r.FileHandoff) }

type BulkCasePlan struct {
	Encoding     string
	Delimiter    string
	ActorID      int64
	ActorOrgID   int64
	ActorOrgName string
	Rows         []BulkCaseRow
	FileErrors   []string
}

func (p BulkCasePlan) HasErrors() bool {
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

// Fingerprint identifies exactly this table planned against exactly
// this master state: resolved units, owners, names and duplicate
// warnings are all in the plan, so a database that moved after the
// preview gets a new preview, not a stale write.
func (p BulkCasePlan) Fingerprint() string { return planFingerprint(p) }

func parseBulkCaseDate(raw string) (string, bool) {
	for _, layout := range []string{"2006-01-02", "2006/01/02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.Format("2006-01-02"), true
		}
	}
	return "", false
}

// parseBulkCaseClock accepts "15:04" and the "9:30" a spreadsheet
// writes, and nothing else.
func parseBulkCaseClock(raw string) (string, bool) {
	h, m, ok := strings.Cut(raw, ":")
	if !ok || len(h) < 1 || len(h) > 2 || len(m) != 2 {
		return "", false
	}
	if len(h) == 1 {
		h = "0" + h
	}
	clock := h + ":" + m
	return clock, model.ValidClock(clock) && clock != ""
}

// PreviewBulkCases plans a table against the database. It writes
// nothing.
func (s *Store) PreviewBulkCases(data []byte, actor model.User) (BulkCasePlan, error) {
	return planBulkCases(s.db, data, actor)
}

func planBulkCases(q querier, data []byte, actor model.User) (BulkCasePlan, error) {
	t := readDelimitedTable(data, bulkCaseColumns, true)
	plan := BulkCasePlan{Encoding: t.encoding, Delimiter: t.delimiter,
		ActorID: actor.ID, ActorOrgID: actor.OrgID, FileErrors: t.fileErrors}
	if role := model.EffectiveRole(actor.Role); role != model.RoleAdmin && role != model.RoleStaff {
		plan.FileErrors = append(plan.FileErrors, "表からの案件作成は利用者・管理者だけが使えます")
	}
	if len(t.records) > maxBulkCases {
		plan.FileErrors = append(plan.FileErrors,
			fmt.Sprintf("1回に作れる下書きは%d件までです（%d行あります）", maxBulkCases, len(t.records)))
	}
	if len(plan.FileErrors) > 0 {
		return plan, nil
	}
	orgs, err := listOrganizationsRaw(q)
	if err != nil {
		return plan, err
	}
	byCode := map[string]model.Organization{}
	var actorOrg model.Organization
	for _, o := range orgs {
		byCode[o.Code] = o
		if o.ID == actor.OrgID {
			actorOrg = o
		}
	}
	if actorOrg.ID == 0 || actorOrg.Kind != model.OrgKindInternal || !actorOrg.Active {
		plan.FileErrors = append(plan.FileErrors, "あなたの部署が有効な組織内部署ではないため、案件を作れません")
		return plan, nil
	}
	plan.ActorOrgName = actorOrg.DisplayName()
	users, err := listAuthUsers(q)
	if err != nil {
		return plan, err
	}
	byLogin := map[string]model.User{}
	for _, u := range users {
		byLogin[strings.ToLower(u.Email)] = u
	}
	// Identical kind/title/deadline already owned by the actor's
	// unit, for the duplicate warning. Owned cases only: they are
	// inside the actor's visibility by construction, and no other
	// unit's titles are ever read here.
	existing := map[string]int{}
	rows, err := q.Query(`SELECT kind, title, COALESCE(deadline,'') FROM cases WHERE owner_org_id = ?`, actor.OrgID)
	if err != nil {
		return plan, err
	}
	for rows.Next() {
		var kind, title, deadline string
		if err := rows.Scan(&kind, &title, &deadline); err != nil {
			rows.Close()
			return plan, err
		}
		existing[planFingerprint([]any{kind, title, deadline})]++
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return plan, err
	}
	rows.Close()

	seenRow := map[string]int{}
	for _, rec := range t.records {
		row := BulkCaseRow{
			Line: rec.line, Title: t.get(rec, "title"),
			Description: t.get(rec, "description"), DocNumber: t.get(rec, "doc_number"),
			Basis: t.get(rec, "basis"), OwnerLoginID: t.get(rec, "owner_login_id"),
		}
		bad := func(msg string) { row.Errors = append(row.Errors, msg) }

		switch kind := t.get(rec, "kind"); kind {
		// "組織内照会" is the label before the origin wording; tables
		// people already keep must not break over a rename.
		case model.CaseKindInternal, model.CaseKindLabel(model.CaseKindInternal), "組織内照会":
			row.Kind = model.CaseKindInternal
		case model.CaseKindExternalOutgoing, model.CaseKindLabel(model.CaseKindExternalOutgoing), "外部への発照会（記録）":
			row.Kind = kind
			bad("旧・外部への発照会（記録）は新規に作成できません。表で作れるのは起点：組織内の下書きだけです（既存の旧案件はそのまま閲覧・完了できます）")
		case model.CaseKindExternalIncoming, model.CaseKindLabel(model.CaseKindExternalIncoming), "外部からの受照会":
			row.Kind = kind
			bad("起点：外部の案件は表では作れません。下書きはなく、登録した時点で受付になって担当部署に見えるため、案件作成画面で1件ずつ登録してください")
		case model.ResponseForm, "画面入力":
			row.Kind = kind
			bad("画面入力の案件は表では作れません。調査項目のない下書きは使えないため、案件作成画面で1件ずつ作ってください")
		default:
			row.Kind = kind
			bad("kind は internal（起点：組織内）にしてください")
		}
		switch {
		case row.Title == "":
			bad("title が空です")
		case strings.ContainsAny(row.Title, "\r\n"):
			bad("title に改行は入れられません")
		case tooLong(row.Title, 500):
			bad("title が長すぎます（500文字まで）")
		}
		if tooLong(row.Description, 10000) {
			bad("description が長すぎます（10000文字まで）")
		}
		if tooLong(row.DocNumber, 200) {
			bad("doc_number が長すぎます（200文字まで）")
		}
		if tooLong(row.Basis, 500) {
			bad("basis が長すぎます（500文字まで）")
		}
		if raw := t.get(rec, "deadline"); raw != "" {
			if d, ok := parseBulkCaseDate(raw); ok {
				row.Deadline = d
			} else {
				bad("deadline は 2026-12-20 の形の日付（2026/12/20 も可）か空にしてください")
			}
		}
		if raw := t.get(rec, "deadline_time"); raw != "" {
			clock, ok := parseBulkCaseClock(raw)
			switch {
			case !ok:
				bad("deadline_time は 15:00 の形の時刻か空にしてください")
			case row.Deadline == "":
				bad("deadline がないのに deadline_time があります。日付のない時刻は期限になりません")
			default:
				row.DeadlineTime = clock
			}
		}
		switch h := t.get(rec, "file_handoff"); h {
		case "", model.FileHandoffReference:
			row.FileHandoff = model.FileHandoffReference
		case model.FileHandoffUpload:
			row.FileHandoff = model.FileHandoffUpload
		default:
			row.FileHandoff = h
			bad("file_handoff は空か reference（既存経路で受け渡し、参照を記録。標準）か upload（例外：Shokaiへ実体も置ける）にしてください")
		}

		// Recipients: exact codes separated by ";", the one
		// separator neither CSV nor TSV claims.
		rawCodes := t.get(rec, "recipient_codes")
		if rawCodes == "" {
			bad("recipient_codes が空です。担当先の部署コードを ; 区切りで1つ以上入れてください")
		}
		seenCode := map[string]bool{}
		codes := strings.Split(rawCodes, ";")
		if len(codes) > 500 {
			bad("宛先コードは1行500件までです")
			codes = codes[:500]
		}
		for _, code := range codes {
			code = strings.TrimSpace(code)
			if code == "" {
				if rawCodes != "" {
					bad("recipient_codes に空のコードがあります（; の前後を確認してください）")
				}
				continue
			}
			if seenCode[code] {
				bad(fmt.Sprintf("宛先コード %q がこの行で重複しています", code))
				continue
			}
			seenCode[code] = true
			org, ok := byCode[code]
			switch {
			case !ok:
				bad(fmt.Sprintf("部署・組織コード %q がありません（コードは完全一致です。マスタはここでは作りません）", code))
			case !org.Active:
				bad(fmt.Sprintf("%s（%s）は廃止・無効になっています", org.DisplayName(), code))
			case org.Kind != model.OrgKindInternal:
				bad(fmt.Sprintf("%s（%s）は外部組織です。担当先は組織内の部署だけです", org.DisplayName(), code))
			case org.ID == actor.OrgID:
				bad("自分の部署は宛先にできません")
			default:
				row.RecipientIDs = append(row.RecipientIDs, org.ID)
				row.RecipientText = append(row.RecipientText,
					fmt.Sprintf("%s（%s）", org.DisplayName(), code))
			}
		}

		// Owner: the actor, or an enabled worker of the actor's
		// unit named by login ID. A viewer or a disabled account
		// cannot work the draft, so the table refuses them even
		// though the individual select is laxer.
		owner := actor
		if row.OwnerLoginID != "" {
			u, ok := byLogin[strings.ToLower(row.OwnerLoginID)]
			switch {
			case !ok:
				bad("owner_login_id は担当者として指定できません（自部署の有効な担当者を確認してください）")
			case u.OrgID != actor.OrgID:
				bad("owner_login_id は担当者として指定できません（自部署の有効な担当者を確認してください）")
			case u.Disabled:
				bad("owner_login_id は担当者として指定できません（自部署の有効な担当者を確認してください）")
			case model.EffectiveRole(u.Role) == model.RoleViewer:
				bad("owner_login_id は担当者として指定できません（自部署の有効な担当者を確認してください）")
			default:
				owner = u
			}
		}
		row.OwnerUserID, row.OwnerName, row.OwnerLoginID = owner.ID, owner.Name, owner.Email

		if len(row.Errors) == 0 {
			ids := append([]int64(nil), row.RecipientIDs...)
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			key := planFingerprint([]any{row.Kind, row.Title, row.Deadline, row.DeadlineTime,
				row.FileHandoff, ids, row.OwnerUserID, row.Description, row.DocNumber, row.Basis})
			if first, dup := seenRow[key]; dup {
				row.Warnings = append(row.Warnings,
					fmt.Sprintf("%d行目とまったく同じ行です。意図した重複でなければ、どちらかを消してください", first))
			} else {
				seenRow[key] = row.Line
			}
			if n := existing[planFingerprint([]any{row.Kind, row.Title, row.Deadline})]; n > 0 {
				row.Warnings = append(row.Warnings,
					fmt.Sprintf("同じ種類・件名・期限の案件が自部署に既に%d件あります。同じ表の入れ直しではないか確認してください", n))
			}
		}
		plan.Rows = append(plan.Rows, row)
	}
	return plan, nil
}

// ApplyBulkCases re-plans the exact bytes inside the transaction,
// refuses a stale or invalid plan, and writes every draft with its
// audit row in that one transaction. No notification is sent: a
// draft calls nobody.
func (s *Store) ApplyBulkCases(data []byte, actor model.User, expected string) (BulkCasePlan, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return BulkCasePlan{}, err
	}
	defer tx.Rollback()
	plan, err := planBulkCases(tx, data, actor)
	if err != nil {
		return plan, err
	}
	if plan.HasErrors() {
		return plan, ErrImportInvalid
	}
	if expected != "" && plan.Fingerprint() != expected {
		return plan, ErrImportStale
	}
	for i := range plan.Rows {
		r := &plan.Rows[i]
		nc, err := normalizeNewCase(NewCase{
			Kind: r.Kind, OwnerOrgID: actor.OrgID, SenderOrgID: actor.OrgID,
			Title: r.Title, Description: r.Description, OwnerUserID: r.OwnerUserID,
			Deadline: r.Deadline, DeadlineTime: r.DeadlineTime,
			FileHandoff: r.FileHandoff, Status: model.CaseDraft,
			ResponseMethod: model.ResponseFile, RecipientOrg: r.RecipientIDs,
			Basis: r.Basis, DocNumber: r.DocNumber,
		})
		if err != nil {
			return plan, err
		}
		id, err := insertCaseQ(tx, nc)
		if err != nil {
			return plan, err
		}
		r.CaseID = id
		r.UID = model.Case{ID: id}.UID()
		if err := s.importAudit(tx, actor.ID, "case.create", "case", id, fmt.Sprintf(
			"%s案件「%s」を表から下書きとして作成（まだ発出していない）",
			model.CaseKindLabel(r.Kind), r.Title)); err != nil {
			return plan, err
		}
	}
	if err := s.importAudit(tx, actor.ID, "case.bulk_create", "case", 0, fmt.Sprintf(
		"表から下書き案件を%d件作成（発出・通知はしていない）", len(plan.Rows))); err != nil {
		return plan, err
	}
	if err := tx.Commit(); err != nil {
		return plan, err
	}
	return plan, nil
}
