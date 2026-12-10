package store

import (
	"fmt"
	"strconv"
	"strings"

	"shokai/internal/model"
)

// External counterparty CSV (see accounts_import.go for the shared
// preview / re-validate / one-transaction rules).
//
// The columns are code,name,sort_order,active,contact_name,
// contact_department,contact_email,contact_phone — the master row
// plus its one recorded contact set (migration 0017). This is an
// address book and nothing more: no login account is created for a
// contact, and nothing is ever sent to the address. A counterparty
// absent from the file is untouched, a code that belongs to an
// internal unit is an error rather than a conversion, and blank
// contact fields mean "no contact recorded" (an update clears
// them, and the preview says so). Blank sort_order / active keep
// the current value (0 / active for a new row), because those two
// are display bookkeeping an address-book export often omits.

var externalCSVColumns = []string{"code", "name", "sort_order", "active",
	"contact_name", "contact_department", "contact_email", "contact_phone"}

// ExternalCSVColumns is the documented header, for the upload screen.
func ExternalCSVColumns() string { return strings.Join(externalCSVColumns, ",") }

type ExternalImportRow struct {
	Line      int
	Code      string
	Name      string
	SortOrder int
	Active    bool
	Contact   string // one-line display of the contact set, "" = none
	Action    string
	Changes   []string
	Errors    []string

	OrgID             int64 // 0 = new counterparty
	ContactName       string
	ContactDepartment string
	ContactEmail      string
	ContactPhone      string
}

func (r ExternalImportRow) ActionLabel() string { return importActionLabel(r.Action) }

type ExternalImportPlan struct {
	Encoding   string
	ActorID    int64
	Rows       []ExternalImportRow
	FileErrors []string
}

func (p ExternalImportPlan) HasErrors() bool {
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

func (p ExternalImportPlan) Count(action string) int {
	n := 0
	for _, r := range p.Rows {
		if r.Action == action {
			n++
		}
	}
	return n
}

func (p ExternalImportPlan) Fingerprint() string { return planFingerprint(p) }

// ContactLine renders one contact set on one line, for lists and
// previews. Empty when nothing is recorded.
func ContactLine(name, department, email, phone string) string {
	var parts []string
	for _, s := range []string{department, name, email, phone} {
		if strings.TrimSpace(s) != "" {
			parts = append(parts, strings.TrimSpace(s))
		}
	}
	return strings.Join(parts, "／")
}

// PreviewExternalImport diffs an external-organization CSV against
// the database. It writes nothing.
func (s *Store) PreviewExternalImport(data []byte, actorID int64) (ExternalImportPlan, error) {
	return planExternalImport(s.db, data, actorID)
}

func planExternalImport(q querier, data []byte, actorID int64) (ExternalImportPlan, error) {
	t := readCSVTable(data, externalCSVColumns)
	plan := ExternalImportPlan{Encoding: t.encoding, ActorID: actorID, FileErrors: t.fileErrors}
	if len(t.fileErrors) > 0 {
		return plan, nil
	}
	orgs, err := listOrganizationsRaw(q)
	if err != nil {
		return plan, err
	}
	byCode := map[string]model.Organization{}
	for _, o := range orgs {
		byCode[o.Code] = o
	}

	seen := map[string]int{}
	for _, rec := range t.records {
		row := ExternalImportRow{
			Line: rec.line, Code: t.get(rec, "code"), Name: t.get(rec, "name"),
			ContactName: t.get(rec, "contact_name"), ContactDepartment: t.get(rec, "contact_department"),
			ContactEmail: t.get(rec, "contact_email"), ContactPhone: t.get(rec, "contact_phone"),
			Active: true,
		}
		row.Contact = ContactLine(row.ContactName, row.ContactDepartment, row.ContactEmail, row.ContactPhone)
		bad := func(msg string) { row.Errors = append(row.Errors, msg) }

		if row.Code == "" {
			bad("code が空です")
		} else if tooLong(row.Code, 64) {
			bad("code が長すぎます（64文字まで）")
		}
		if first, dup := seen[row.Code]; dup && row.Code != "" {
			bad(fmt.Sprintf("code が%d行目と重複しています", first))
		} else {
			seen[row.Code] = rec.line
		}
		if row.Name == "" {
			bad("name が空です")
		} else if tooLong(row.Name, 200) {
			bad("name が長すぎます（200文字まで）")
		}
		for _, f := range []struct{ label, v string }{
			{"contact_name", row.ContactName}, {"contact_department", row.ContactDepartment},
			{"contact_phone", row.ContactPhone},
		} {
			if tooLong(f.v, 100) {
				bad(f.label + " が長すぎます（100文字まで）")
			}
		}
		if row.ContactEmail != "" && !validImportEmail(row.ContactEmail) {
			bad("contact_email はメールアドレスの形にしてください（記録のみで、送信はしません）")
		}

		existing, isExisting := byCode[row.Code]
		if isExisting && existing.Kind != model.OrgKindExternal {
			bad(fmt.Sprintf("コード %q は自組織の部署です。外部組織CSVでは変更できません", row.Code))
			isExisting = false
		}
		if isExisting {
			row.OrgID, row.SortOrder, row.Active = existing.ID, existing.SortOrder, existing.Active
		}
		if v := t.get(rec, "sort_order"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				bad("sort_order は整数にしてください")
			} else {
				row.SortOrder = n
			}
		}
		if v := t.get(rec, "active"); v != "" {
			active, ok := parseImportActive(v)
			if !ok {
				bad("active は 1（有効）か 0（無効）にしてください")
			} else {
				row.Active = active
			}
		}

		if len(row.Errors) == 0 {
			if !isExisting {
				row.Action = ImportNew
				row.Changes = append(row.Changes, "新規の外部組織（記録のみ。アカウントは作りません）")
				if row.Contact != "" {
					row.Changes = append(row.Changes, "連絡先："+row.Contact)
				}
			} else {
				if row.Name != existing.Name {
					row.Changes = append(row.Changes, fmt.Sprintf("名称：%s→%s", existing.Name, row.Name))
				}
				if row.SortOrder != existing.SortOrder {
					row.Changes = append(row.Changes, fmt.Sprintf("表示順：%d→%d", existing.SortOrder, row.SortOrder))
				}
				old := ContactLine(existing.ContactName, existing.ContactDepartment, existing.ContactEmail, existing.ContactPhone)
				if row.ContactName != existing.ContactName || row.ContactDepartment != existing.ContactDepartment ||
					row.ContactEmail != existing.ContactEmail || row.ContactPhone != existing.ContactPhone {
					row.Changes = append(row.Changes, fmt.Sprintf("連絡先：%s→%s", orNone(old), orNone(row.Contact)))
				}
				switch {
				case !row.Active && existing.Active:
					row.Changes = append(row.Changes, "無効化（過去案件には残ります）")
				case row.Active && !existing.Active:
					row.Changes = append(row.Changes, "有効化")
				}
				switch {
				case !row.Active && existing.Active:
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
		}
		plan.Rows = append(plan.Rows, row)
	}
	return plan, nil
}

func orNone(s string) string {
	if s == "" {
		return "（なし）"
	}
	return s
}

// ApplyExternalImport re-validates the exact bytes inside one
// transaction and writes the whole file, or nothing.
func (s *Store) ApplyExternalImport(data []byte, actorID int64, expected string) (ExternalImportPlan, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return ExternalImportPlan{}, err
	}
	defer tx.Rollback()
	plan, err := planExternalImport(tx, data, actorID)
	if err != nil {
		return plan, err
	}
	if plan.HasErrors() {
		return plan, ErrImportInvalid
	}
	if expected != "" && plan.Fingerprint() != expected {
		return plan, ErrImportStale
	}
	for _, r := range plan.Rows {
		active := 0
		if r.Active {
			active = 1
		}
		switch r.Action {
		case ImportUnchanged:
			continue
		case ImportNew:
			var activated any
			if r.Active {
				activated = Now()
			}
			res, err := tx.Exec(`INSERT INTO organizations
				(name,code,kind,parent_id,sort_order,active,path,contact_name,contact_department,contact_email,contact_phone,activated_at)
				VALUES (?,?,'external',NULL,?,?,?,?,?,?,?,?)`,
				r.Name, r.Code, r.SortOrder, active, r.Name,
				r.ContactName, r.ContactDepartment, r.ContactEmail, r.ContactPhone, activated)
			if err != nil {
				return plan, fmt.Errorf("%d行目: %w", r.Line, err)
			}
			id, _ := res.LastInsertId()
			if err := s.importAudit(tx, actorID, "admin.org_create", "organization", id,
				fmt.Sprintf("外部組織CSVで外部組織を作成（%s／%s）", r.Name, r.Code)); err != nil {
				return plan, err
			}
		default:
			// kind stays external and parent stays NULL: the plan
			// already refused internal codes. A rename keeps its
			// former name here too (0020), in the same transaction.
			old, err := getOrganizationQ(tx, r.OrgID)
			if err != nil {
				return plan, err
			}
			if err := recordOrganizationRename(tx, actorID, old, r.Name); err != nil {
				return plan, err
			}
			activated, deactivated := timeOrNil(old.ActivatedAt), timeOrNil(old.DeactivatedAt)
			if r.Active && !old.Active {
				activated, deactivated = Now(), nil
			}
			if !r.Active && old.Active {
				deactivated = Now()
			}
			if _, err := tx.Exec(`UPDATE organizations SET name=?, sort_order=?, active=?, path=?,
				contact_name=?, contact_department=?, contact_email=?, contact_phone=?,
				activated_at=?, deactivated_at=?
				WHERE id=? AND kind='external'`,
				r.Name, r.SortOrder, active, r.Name,
				r.ContactName, r.ContactDepartment, r.ContactEmail, r.ContactPhone,
				activated, deactivated, r.OrgID); err != nil {
				return plan, fmt.Errorf("%d行目: %w", r.Line, err)
			}
			if err := s.importAudit(tx, actorID, "admin.org_update", "organization", r.OrgID,
				"外部組織CSVで外部組織を編集（"+strings.Join(r.Changes, "／")+"）"); err != nil {
				return plan, err
			}
		}
	}
	if err := s.importAudit(tx, actorID, "admin.external_import", "organization", 0, fmt.Sprintf(
		"外部組織CSVを取り込み（新規%d・変更%d・無効化%d・変更なし%d。ファイルにない外部組織は変更していない）",
		plan.Count(ImportNew), plan.Count(ImportUpdate), plan.Count(ImportDeactivate), plan.Count(ImportUnchanged))); err != nil {
		return plan, err
	}
	return plan, tx.Commit()
}
