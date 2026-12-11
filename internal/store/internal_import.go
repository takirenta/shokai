package store

import (
	"fmt"
	"strconv"
	"strings"

	"shokai/internal/model"
)

// Internal-unit CSV, preview first like the user and external
// counterparty imports (accounts_import.go). The web layer keeps the
// uploaded bytes server-side; applying re-parses and re-validates
// them inside one transaction and refuses a diff that moved since
// the preview.
//
// The columns stay code,name,parent_code,sort_order,active. A unit
// absent from the file is untouched, a parent may be an existing
// internal unit or another row of the same file in any order, and
// the hierarchy is judged in its final state, so swapping a parent
// and child in one file works. Deactivating an existing active unit
// is still refused: that is the restructuring preview's decision
// (successor, open work, watchers), never a spreadsheet column.
// Creating a row already inactive, and reactivating, stay ordinary
// import work.

var internalUnitCSVColumns = []string{"code", "name", "parent_code", "sort_order", "active"}

// InternalUnitCSVColumns is the documented header, for the upload screen.
func InternalUnitCSVColumns() string { return strings.Join(internalUnitCSVColumns, ",") }

type InternalUnitImportRow struct {
	Line       int
	Code       string
	Name       string
	ParentCode string
	ParentName string // final name, when the parent is renamed in the same file
	SortOrder  int
	Active     bool
	Action     string
	Changes    []string
	Errors     []string

	OrgID          int64 // 0 = new unit
	ParentID       int64 // existing parent only; 0 = root or a parent created by this file
	SuccessorOrgID int64 // part of the previewed state: reactivating clears it
}

func (r InternalUnitImportRow) ActionLabel() string { return importActionLabel(r.Action) }

type InternalUnitImportPlan struct {
	Encoding   string
	ActorID    int64
	Rows       []InternalUnitImportRow
	FileErrors []string
}

func (p InternalUnitImportPlan) HasErrors() bool {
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

func (p InternalUnitImportPlan) Count(action string) int {
	n := 0
	for _, r := range p.Rows {
		if r.Action == action {
			n++
		}
	}
	return n
}

func (p InternalUnitImportPlan) Fingerprint() string { return planFingerprint(p) }

func internalUnitParentLabel(name, code string) string {
	if code == "" {
		return "最上位"
	}
	if name == "" {
		return code
	}
	return fmt.Sprintf("%s（%s）", name, code)
}

// PreviewInternalUnitImport diffs an internal-unit CSV against the
// database. It writes nothing.
func (s *Store) PreviewInternalUnitImport(data []byte, actorID int64) (InternalUnitImportPlan, error) {
	return planInternalUnitImport(s.db, data, actorID)
}

func planInternalUnitImport(q querier, data []byte, actorID int64) (InternalUnitImportPlan, error) {
	t := readCSVTable(data, internalUnitCSVColumns)
	plan := InternalUnitImportPlan{Encoding: t.encoding, ActorID: actorID, FileErrors: t.fileErrors}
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

	seen := map[string]int{}
	listed := map[string]int{} // code -> index of its first row
	for _, rec := range t.records {
		row := InternalUnitImportRow{
			Line: rec.line, Code: t.get(rec, "code"), Name: t.get(rec, "name"),
			ParentCode: t.get(rec, "parent_code"),
		}
		bad := func(msg string) { row.Errors = append(row.Errors, msg) }
		if row.Code == "" {
			bad("code が空です")
		} else if first, dup := seen[row.Code]; dup {
			bad(fmt.Sprintf("code が%d行目と重複しています", first))
		} else {
			seen[row.Code] = rec.line
			listed[row.Code] = len(plan.Rows)
		}
		if row.Name == "" {
			bad("name が空です")
		}
		if v := t.get(rec, "sort_order"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				bad("sort_order は整数にしてください（空欄は0）")
			} else {
				row.SortOrder = n
			}
		}
		active, activeOK := parseImportActive(t.get(rec, "active"))
		if !activeOK {
			bad("active は 1（有効）か 0（無効）にしてください")
		}
		row.Active = active
		if existing, ok := byCode[row.Code]; ok && row.Code != "" {
			if existing.Kind != model.OrgKindInternal {
				bad(fmt.Sprintf("コード %q は外部組織です。部署CSVでは変更できません", row.Code))
			} else {
				row.OrgID, row.SuccessorOrgID = existing.ID, existing.SuccessorOrgID
				if activeOK && existing.Active && !row.Active {
					bad("既存部署の廃止はCSVではできません。組織改編・廃止の画面で、後継部署と開いている案件・利用者の扱いを確認して行ってください")
				}
			}
		}
		plan.Rows = append(plan.Rows, row)
	}

	// Parents: an existing internal unit, or another row of this
	// file. An external counterparty is never a parent.
	for i := range plan.Rows {
		row := &plan.Rows[i]
		if row.ParentCode == "" {
			continue
		}
		if row.ParentCode == row.Code {
			row.Errors = append(row.Errors, "自分自身は親部署にできません")
			continue
		}
		existing, isExisting := byCode[row.ParentCode]
		if isExisting && existing.Kind != model.OrgKindInternal {
			row.Errors = append(row.Errors, fmt.Sprintf("親部署コード %q は外部組織です", row.ParentCode))
			continue
		}
		if parent, inFile := listed[row.ParentCode]; inFile {
			row.ParentName = plan.Rows[parent].Name
		} else if isExisting {
			row.ParentName = existing.Name
		} else {
			row.Errors = append(row.Errors, fmt.Sprintf("親部署コード %q が見つかりません（既存の部署か、このCSVの別の行にしてください）", row.ParentCode))
			continue
		}
		if isExisting {
			row.ParentID = existing.ID
		}
	}

	// The hierarchy in its final state: listed rows take the parent
	// the file says, everyone else keeps theirs. A cycle or a chain
	// deeper than an ordinary edit allows (validateOrganizationQ)
	// is an error on the row that would sit in it.
	finalParent := map[string]string{}
	finalInternal := map[string]bool{}
	for _, o := range orgs {
		if o.Kind != model.OrgKindInternal {
			continue
		}
		finalInternal[o.Code] = true
		if parent, ok := byID[o.ParentID]; ok {
			finalParent[o.Code] = parent.Code
		}
	}
	for code, i := range listed {
		if existing, ok := byCode[code]; ok && existing.Kind != model.OrgKindInternal {
			continue
		}
		finalInternal[code] = true
		finalParent[code] = plan.Rows[i].ParentCode
	}
	for i := range plan.Rows {
		row := &plan.Rows[i]
		if row.Code == "" || !finalInternal[row.Code] || row.ParentCode == row.Code {
			continue
		}
		visited := map[string]bool{row.Code: true}
		current, ancestors := row.Code, 0
		for parent := finalParent[current]; parent != ""; parent = finalParent[current] {
			ancestors++
			switch {
			case ancestors > 101:
				row.Errors = append(row.Errors, "部署の階層が深すぎます")
			case visited[parent]:
				row.Errors = append(row.Errors, "親部署をたどると循環します")
			case !finalInternal[parent]:
				if current != row.Code { // a direct missing/external parent already has its error
					row.Errors = append(row.Errors, "親部署の階層に、部署ではないものがあります")
				}
			default:
				visited[parent] = true
				current = parent
				continue
			}
			break
		}
	}

	for i := range plan.Rows {
		row := &plan.Rows[i]
		if len(row.Errors) > 0 {
			row.Action = ImportError
			continue
		}
		existing, isExisting := byCode[row.Code]
		if !isExisting {
			row.Action = ImportNew
			row.Changes = append(row.Changes, "新規の部署",
				"親部署："+internalUnitParentLabel(row.ParentName, row.ParentCode))
			if !row.Active {
				row.Changes = append(row.Changes, "廃止（無効）の状態で作成")
			}
			continue
		}
		if row.Name != existing.Name {
			row.Changes = append(row.Changes, fmt.Sprintf("名称：%s→%s（旧名は残ります）", existing.Name, row.Name))
		}
		oldParent := byID[existing.ParentID]
		if row.ParentCode != oldParent.Code {
			row.Changes = append(row.Changes, fmt.Sprintf("親部署：%s→%s",
				internalUnitParentLabel(oldParent.Name, oldParent.Code),
				internalUnitParentLabel(row.ParentName, row.ParentCode)))
		}
		if row.SortOrder != existing.SortOrder {
			row.Changes = append(row.Changes, fmt.Sprintf("表示順：%d→%d", existing.SortOrder, row.SortOrder))
		}
		if row.Active && !existing.Active {
			change := "有効化"
			if existing.SuccessorOrgID > 0 {
				change += "（後継部署の指定は外れます）"
			}
			row.Changes = append(row.Changes, change)
		}
		if len(row.Changes) > 0 {
			row.Action = ImportUpdate
		} else {
			row.Action = ImportUnchanged
		}
	}
	return plan, nil
}

// ApplyInternalUnitImport re-validates the exact bytes inside one
// transaction and writes the whole file, audit included, or nothing.
func (s *Store) ApplyInternalUnitImport(data []byte, actorID int64, expected string) (InternalUnitImportPlan, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return InternalUnitImportPlan{}, err
	}
	defer tx.Rollback()
	plan, err := planInternalUnitImport(tx, data, actorID)
	if err != nil {
		return plan, err
	}
	if plan.HasErrors() {
		return plan, ErrImportInvalid
	}
	if expected != "" && plan.Fingerprint() != expected {
		return plan, ErrImportStale
	}

	// New rows first, without parents, so a child may precede its
	// parent in the file; parents land in a second pass below, in
	// the final state the plan already validated.
	for i := range plan.Rows {
		r := &plan.Rows[i]
		if r.Action != ImportNew {
			continue
		}
		active := 0
		var activated any
		if r.Active {
			active, activated = 1, Now()
		}
		res, err := tx.Exec(`INSERT INTO organizations
			(name,code,kind,parent_id,sort_order,active,path,activated_at)
			VALUES (?,?,'internal',NULL,?,?,?,?)`,
			r.Name, r.Code, r.SortOrder, active, r.Name, activated)
		if err != nil {
			return plan, fmt.Errorf("%d行目: %w", r.Line, err)
		}
		r.OrgID, _ = res.LastInsertId()
		if err := s.importAudit(tx, actorID, "admin.org_create", "organization", r.OrgID,
			fmt.Sprintf("部署CSVで部署を作成（%s／%s）", r.Name, r.Code)); err != nil {
			return plan, err
		}
	}
	for _, r := range plan.Rows {
		if r.Action != ImportUpdate {
			continue
		}
		old, err := getOrganizationQ(tx, r.OrgID)
		if err != nil {
			return plan, err
		}
		if err := recordOrganizationRename(tx, actorID, old, r.Name); err != nil {
			return plan, err
		}
		active := 0
		if r.Active {
			active = 1
		}
		// The plan refused deactivating an active unit, so the only
		// transition here is reactivating, which clears the successor
		// exactly as an ordinary edit does. A unit that stays inactive
		// keeps its successor and its times.
		activated, deactivated := timeOrNil(old.ActivatedAt), timeOrNil(old.DeactivatedAt)
		successor := any(nil)
		if old.SuccessorOrgID > 0 {
			successor = old.SuccessorOrgID
		}
		if r.Active && !old.Active {
			activated, deactivated = Now(), nil
		}
		if r.Active {
			successor = nil
		}
		if _, err := tx.Exec(`UPDATE organizations SET name=?, sort_order=?, active=?,
			successor_org_id=?, activated_at=?, deactivated_at=?
			WHERE id=? AND kind='internal'`,
			r.Name, r.SortOrder, active, successor, activated, deactivated, r.OrgID); err != nil {
			return plan, fmt.Errorf("%d行目: %w", r.Line, err)
		}
		if err := s.importAudit(tx, actorID, "admin.org_update", "organization", r.OrgID,
			"部署CSVで部署を編集（"+strings.Join(r.Changes, "／")+"）"); err != nil {
			return plan, err
		}
	}

	orgs, err := listOrganizationsRaw(tx)
	if err != nil {
		return plan, err
	}
	idByCode := map[string]int64{}
	for _, o := range orgs {
		if o.Kind == model.OrgKindInternal {
			idByCode[o.Code] = o.ID
		}
	}
	for _, r := range plan.Rows {
		if r.Action != ImportNew && r.Action != ImportUpdate {
			continue
		}
		var parent any
		if r.ParentCode != "" {
			id, ok := idByCode[r.ParentCode]
			if !ok { // the plan validated it; never write a guess
				return plan, fmt.Errorf("%d行目: %w", r.Line, ErrInvalidOrganization)
			}
			parent = id
		}
		if _, err := tx.Exec(`UPDATE organizations SET parent_id=? WHERE id=? AND kind='internal'`,
			parent, r.OrgID); err != nil {
			return plan, fmt.Errorf("%d行目: %w", r.Line, err)
		}
	}
	if err := refreshOrganizationPathsQ(tx); err != nil {
		return plan, err
	}
	if err := s.importAudit(tx, actorID, "admin.org_import", "organization", 0, fmt.Sprintf(
		"部署CSVを取り込み（新規%d・変更%d・変更なし%d。ファイルにない部署は変更していない）",
		plan.Count(ImportNew), plan.Count(ImportUpdate), plan.Count(ImportUnchanged))); err != nil {
		return plan, err
	}
	return plan, tx.Commit()
}
