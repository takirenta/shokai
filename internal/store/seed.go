package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"shokai/internal/auth"
	"shokai/internal/model"
)

const SeedPassword = "shokai-demo-1234"

// Demo kinds accepted by SeedDemo (and `shokai seed -demo`).
const (
	DemoGovernment = "government"
	DemoCompany    = "company"
)

// Seed inserts the government demo. It is the historical default:
// `shokai seed` and `shokai serve -seed` keep behaving exactly as
// before the company demo existed.
func (s *Store) Seed() (bool, error) {
	return s.SeedDemo(DemoGovernment)
}

// SeedDemo inserts one fictional demo organization — DemoGovernment
// or DemoCompany — but only into an empty database: when any
// organization already exists it reports false and changes nothing,
// so a demo can never be mixed into real data. An unknown kind is an
// error even on a non-empty database, so a mistyped flag is never
// silently ignored.
func (s *Store) SeedDemo(kind string) (bool, error) {
	if kind != DemoGovernment && kind != DemoCompany {
		return false, fmt.Errorf("不明なデモです: %q（government または company を指定してください）", kind)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM organizations`).Scan(&count); err != nil {
		return false, err
	}
	if count > 0 {
		return false, nil
	}
	if kind == DemoCompany {
		return s.seedCompany()
	}
	return s.seedGovernment()
}

func seedDate(days int) string { return time.Now().AddDate(0, 0, days).Format("2006-01-02") }

// writeSeedFile writes one small CSV under the case's attachment
// folder and returns it in submission-file shape; callers either
// submit it or copy its fields into a template attachment.
func (s *Store) writeSeedFile(caseID int64, name, body string) (model.SubmissionFile, error) {
	storage, err := NewStorageName()
	if err != nil {
		return model.SubmissionFile{}, err
	}
	path := s.AttachmentFilePath(caseID, storage)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return model.SubmissionFile{}, err
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		return model.SubmissionFile{}, err
	}
	sum := sha256.Sum256([]byte(body))
	return model.SubmissionFile{FileName: name, ContentType: "text/csv; charset=utf-8", Size: int64(len(body)), StorageName: storage, SHA256: hex.EncodeToString(sum[:])}, nil
}

// seedReference makes fictional declared metadata for a file that
// stays in an existing system. The body is used only to give the demo
// a coherent size/hash; it is not written to Shokai.
func seedReference(route, doc, location, name, body string) model.ExternalFileReference {
	sum := sha256.Sum256([]byte(body))
	return model.ExternalFileReference{Route: route, DocumentNumber: doc, Location: location,
		FileName: name, Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
}

// seedGovernment inserts one fictional city hall, あおぞら市役所: an internal
// 部門・課・チーム tree, the external origin of its external-origin
// cases, and internal-consolidation cases of both origins. Nobody
// outside logs in or is an assignee; the external master exists
// only to name where an external-origin case came from.
func (s *Store) seedGovernment() (bool, error) {
	ids := map[string]int64{}
	addOrg := func(code, name, kind, parent string, order int) error {
		id, err := s.CreateOrganizationFull(model.Organization{Name: name, Code: code, Kind: kind, ParentID: ids[parent], SortOrder: order, Active: true})
		ids[code] = id
		return err
	}
	for _, o := range []struct {
		code, name, kind, parent string
		order                    int
	}{
		{"city", "あおぞら市役所", "internal", "", 10}, {"general-dept", "総務部", "internal", "city", 10},
		{"general-affairs", "総務課", "internal", "general-dept", 10}, {"finance", "財政課", "internal", "general-dept", 20},
		{"personnel", "人事課", "internal", "general-dept", 30}, {"planning-dept", "企画部", "internal", "city", 20},
		{"info-policy", "情報政策課", "internal", "planning-dept", 10}, {"citizen-dept", "市民部", "internal", "city", 30},
		{"prefecture", "あおぞら県", "external", "", 10},
	} {
		if err := addOrg(o.code, o.name, o.kind, o.parent, o.order); err != nil {
			return false, err
		}
	}
	hash, err := auth.HashPassword(SeedPassword)
	if err != nil {
		return false, err
	}
	users := map[string]int64{}
	for _, u := range []struct{ org, name, mail, role string }{
		{"general-affairs", "山田 太郎", "yamada@aozora-city.example.com", model.RoleAdmin},
		{"general-affairs", "佐藤 花子", "sato@aozora-city.example.com", model.RoleStaff},
		{"finance", "鈴木 一郎", "suzuki@aozora-city.example.com", model.RoleStaff},
		{"info-policy", "高橋 美咲", "takahashi@aozora-city.example.com", model.RoleStaff},
		{"personnel", "田中 健", "tanaka@aozora-city.example.com", model.RoleStaff},
	} {
		id, err := s.CreateUser(ids[u.org], u.name, u.mail, u.role, hash, false)
		if err != nil {
			return false, err
		}
		users[u.mail] = id
	}
	owner := ids["general-affairs"]
	yamada := users["yamada@aozora-city.example.com"]
	case1, err := s.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "令和8年度 庁内業務量調査",
		Description: "架空のあおぞら市役所で、既存の様式により関係部署の昨年度実績と今年度計画を回収します。ファイルは決裁システム等で受け渡し、Shokaiには文書番号・ハッシュ等の参照を記録します。", SenderOrgID: owner, OwnerOrgID: owner,
		OwnerUserID: yamada, Deadline: seedDate(14), Status: model.CaseSent, ResponseMethod: model.ResponseFile, Cadence: model.CadenceAnnual,
		RecipientOrg: []int64{ids["finance"], ids["info-policy"], ids["personnel"]}})
	if err != nil {
		return false, fmt.Errorf("seed internal: %w", err)
	}
	recs, _ := s.ListRecipients(case1)
	for _, r := range recs {
		if r.OrgID == ids["finance"] {
			_ = s.AssignRecipientUser(r.ID, users["suzuki@aozora-city.example.com"])
		}
	}
	tmplRef := seedReference(model.ReferenceSharedFolder, "", `\\fileserver\総務部\庁内業務量調査\様式.xlsx`, "庁内業務量調査_様式.xlsx", "demo template")
	_, _ = s.CreateAttachment(model.Attachment{CaseID: case1, FileName: tmplRef.FileName, Size: tmplRef.Size, SHA256: tmplRef.SHA256, UploadedBy: yamada, Kind: model.AttachmentTemplate, TemplateState: model.TemplateCurrent, Route: tmplRef.Route, Location: tmplRef.Location})
	for _, rec := range recs {
		switch rec.OrgID {
		case ids["finance"]:
			ref := seedReference(model.ReferenceApprovalSystem, "デモ決裁-業務量-1", "", "財政課_回答.xlsx", "demo finance answer")
			_, _ = s.CreateSubmission(rec.ID, users["suzuki@aozora-city.example.com"], "決裁システムで提出済み（デモ）", false, nil, []model.SubmissionLink{{ExternalFileReference: ref}})
		case ids["info-policy"]:
			ref := seedReference(model.ReferenceSharedFolder, "", `\\fileserver\総務部\庁内業務量調査\情報政策課.xlsx`, "情報政策課.xlsx", "demo info answer")
			_, _ = s.CreateSubmission(rec.ID, users["takahashi@aozora-city.example.com"], "共有フォルダで提出済み（デモ）", false, nil, []model.SubmissionLink{{ExternalFileReference: ref}})
		}
	}
	case2, err := s.CreateCase(NewCase{Kind: model.CaseKindExternalIncoming, Title: "自治体DX推進状況について（照会）",
		Description: "あおぞら県からの照会。原本の所在を記録し、関係部署で分担して総務課が取りまとめます。",
		SenderOrgID: ids["prefecture"], OwnerOrgID: owner, OwnerUserID: yamada, Deadline: seedDate(10), InternalDeadline: seedDate(5),
		Status: model.CaseInProgress, Questions: []model.Question{{Label: "オンライン手続の件数", Type: model.QuestionNumber, Required: true, DecimalPlaces: 0}, {Label: "代表的な取組の概要", Type: model.QuestionFree}},
		RecipientOrg: []int64{owner, ids["finance"], ids["info-policy"]}})
	if err != nil {
		return false, err
	}
	// External origin, file method: the prefecture's inquiry is
	// registered by the consolidating unit, internal units submit
	// their shares over existing routes, and the final submission
	// back to the prefecture will be recorded here when it is sent.
	case3, err := s.CreateCase(NewCase{Kind: model.CaseKindExternalIncoming, Title: "あおぞら県 行政手続オンライン化状況調査（庁内取りまとめ）",
		Description: "あおぞら県からの照会を総務課が登録し、関係部署で分担します。各部署の提出は決裁システム等の既存経路で受け渡して参照を記録し、あおぞら県への最終提出も既存経路で送ってここに記録します。",
		SenderOrgID: ids["prefecture"], OwnerOrgID: owner, OwnerUserID: yamada, Deadline: seedDate(21), InternalDeadline: seedDate(14),
		Status: model.CaseInProgress, ResponseMethod: model.ResponseFile, Cadence: model.CadenceAnnual,
		RecipientOrg: []int64{owner, ids["finance"], ids["info-policy"]}})
	if err != nil {
		return false, err
	}
	if recs3, _ := s.ListRecipients(case3); true {
		for _, rec := range recs3 {
			if rec.OrgID == ids["finance"] {
				ref := seedReference(model.ReferenceApprovalSystem, "デモ決裁-オンライン化-1", "", "財政課_回答.xlsx", "demo finance consolidation answer")
				_, _ = s.CreateSubmission(rec.ID, users["suzuki@aozora-city.example.com"], "決裁システムで提出済み（デモ）", false, nil, []model.SubmissionLink{{ExternalFileReference: ref}})
			}
		}
	}
	_, _ = s.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "組織内ペーパーレス化の進捗確認",
		Description: "項目が少ない定型数値のため画面入力を使う例。下書き。", SenderOrgID: owner, OwnerOrgID: owner,
		OwnerUserID: yamada, Deadline: seedDate(30), Status: model.CaseDraft,
		Questions:    []model.Question{{Label: "会議資料の電子化率", Type: model.QuestionNumber, Unit: "％", DecimalPlaces: 1, MinValue: "0", MaxValue: "100"}},
		RecipientOrg: []int64{ids["finance"], ids["personnel"]}})
	_ = s.Audit(yamada, "case.create", "case", case1, "起点：組織内の案件を作成（シードデータ）")
	_ = s.Audit(yamada, "case.create", "case", case2, "起点：外部の案件を登録（シードデータ）")
	_ = s.Audit(yamada, "case.create", "case", case3, "起点：外部の案件を登録（シードデータ）")
	return true, nil
}

// seedCompany inserts one clearly fictional company, デモ製造株式会社:
// a head office with departments, two branches and a factory, plus
// external origin records (auditor, customer) that never log in and
// are never assignees. Every case is owned by 本社 経営企画部 so the
// demo administrator there can see and manage all of them, while
// branch and factory users still have cases of their own to submit.
// The same internal consolidation of both origins as the government
// demo — the product is one inquiry/submission ledger, only the
// names differ.
func (s *Store) seedCompany() (bool, error) {
	ids := map[string]int64{}
	addOrg := func(code, name, kind, parent string, order int) error {
		id, err := s.CreateOrganizationFull(model.Organization{Name: name, Code: code, Kind: kind, ParentID: ids[parent], SortOrder: order, Active: true})
		ids[code] = id
		return err
	}
	for _, o := range []struct {
		code, name, kind, parent string
		order                    int
	}{
		{"demo-company", "デモ製造株式会社", "internal", "", 10},
		{"hq", "本社", "internal", "demo-company", 10},
		{"planning", "経営企画部", "internal", "hq", 10},
		{"accounting", "経理部", "internal", "hq", 20},
		{"it", "情報システム部", "internal", "hq", 30},
		{"east", "東日本支店", "internal", "demo-company", 20},
		{"west", "西日本支店", "internal", "demo-company", 30},
		{"factory", "北関東工場", "internal", "demo-company", 40},
		{"auditor", "デモ監査法人", "external", "", 10},
		{"customer", "デモ取引先株式会社", "external", "", 20},
	} {
		if err := addOrg(o.code, o.name, o.kind, o.parent, o.order); err != nil {
			return false, err
		}
	}
	hash, err := auth.HashPassword(SeedPassword)
	if err != nil {
		return false, err
	}
	users := map[string]int64{} // internal unit code -> its demo user
	for _, u := range []struct{ org, name, mail, role string }{
		{"planning", "青木 遥", "planning@example.com", model.RoleAdmin},
		{"accounting", "石川 健", "accounting@example.com", model.RoleStaff},
		{"it", "中西 葵", "it@example.com", model.RoleStaff},
		{"east", "高田 翔", "east@example.com", model.RoleStaff},
		{"west", "森 結衣", "west@example.com", model.RoleStaff},
		{"factory", "小林 大地", "factory@example.com", model.RoleStaff},
	} {
		id, err := s.CreateUser(ids[u.org], u.name, u.mail, u.role, hash, false)
		if err != nil {
			return false, err
		}
		users[u.org] = id
	}
	owner := ids["planning"]
	aoki := users["planning"]
	year := time.Now().Year()
	sites := []int64{ids["east"], ids["west"], ids["factory"]}

	recipient := func(caseID int64, org string) (model.Recipient, error) {
		recs, err := s.ListRecipients(caseID)
		if err != nil {
			return model.Recipient{}, err
		}
		for _, r := range recs {
			if r.OrgID == ids[org] {
				return r, nil
			}
		}
		return model.Recipient{}, fmt.Errorf("seed company: recipient %s not on case %d", org, caseID)
	}
	// assignSiteUsers puts each site's demo user on its recipient row.
	assignSiteUsers := func(caseID int64) error {
		for _, org := range []string{"east", "west", "factory"} {
			r, err := recipient(caseID, org)
			if err != nil {
				return err
			}
			if err := s.AssignRecipientUser(r.ID, users[org]); err != nil {
				return err
			}
		}
		return nil
	}
	attach := func(caseID int64, kind, name, body string) error {
		f, err := s.writeSeedFile(caseID, name, body)
		if err != nil {
			return err
		}
		_, err = s.CreateAttachment(model.Attachment{CaseID: caseID, FileName: f.FileName, ContentType: f.ContentType, Size: f.Size, StorageName: f.StorageName, SHA256: f.SHA256, UploadedBy: aoki, Kind: kind})
		return err
	}
	submitFile := func(caseID int64, org string, by int64, note string, proxy bool, name, body string) error {
		r, err := recipient(caseID, org)
		if err != nil {
			return err
		}
		f, err := s.writeSeedFile(caseID, name, body)
		if err != nil {
			return err
		}
		// A demo proxy row carries its received date/time and channel,
		// like a real one must.
		received, method := time.Time{}, ""
		if proxy {
			received, method = time.Now().Add(-26*time.Hour), model.ReceivedByMail
		}
		_, err = s.CreateSubmissionRecord(r.ID, by, note, proxy, received, method, []model.SubmissionFile{f}, nil)
		return err
	}

	submitReference := func(caseID int64, org string, by int64, note string, proxy bool, ref model.ExternalFileReference) error {
		r, err := recipient(caseID, org)
		if err != nil {
			return err
		}
		received, method := time.Time{}, ""
		if proxy {
			received, method = time.Now().Add(-26*time.Hour), model.ReceivedByMail
		}
		_, err = s.CreateSubmissionRecord(r.ID, by, note, proxy, received, method, nil,
			[]model.SubmissionLink{{ExternalFileReference: ref}})
		return err
	}
	attachReference := func(caseID int64, kind string, ref model.ExternalFileReference) error {
		a := model.Attachment{CaseID: caseID, FileName: ref.FileName, Size: ref.Size, SHA256: ref.SHA256,
			UploadedBy: aoki, Kind: kind, Route: ref.Route, DocumentNumber: ref.DocumentNumber,
			Location: ref.Location, Note: ref.Note}
		if kind == model.AttachmentTemplate {
			a.TemplateState = model.TemplateCurrent
		}
		_, err := s.CreateAttachment(a)
		return err
	}

	// (a) Annual periodic collection: approval-system and
	// shared-folder references, one site still missing.
	security, err := s.CreateCase(NewCase{Kind: model.CaseKindInternal,
		Title:       fmt.Sprintf("%d年度 情報セキュリティ点検（支店・工場）", year),
		Description: "本社 経営企画部から支店・工場へ、毎年の情報セキュリティ点検を依頼します。既存の様式に記入し、承認システムまたは共有フォルダで提出して、Shokaiには参照を記録してください。実在しないデモ案件です。",
		SenderOrgID: owner, OwnerOrgID: owner, OwnerUserID: aoki, Deadline: seedDate(14),
		Status: model.CaseSent, ResponseMethod: model.ResponseFile, Cadence: model.CadenceAnnual, RecipientOrg: sites})
	if err != nil {
		return false, fmt.Errorf("seed company security: %w", err)
	}
	if err := assignSiteUsers(security); err != nil {
		return false, err
	}
	if err := attachReference(security, model.AttachmentTemplate, seedReference(model.ReferenceSharedFolder, "", `\\fileserver\経営企画部\情報セキュリティ点検\様式.xlsx`, "情報セキュリティ点検_様式.xlsx", "demo security template")); err != nil {
		return false, err
	}
	if err := submitReference(security, "east", users["east"], "承認システムで提出済み（デモ）", false, seedReference(model.ReferenceApprovalSystem, "デモ承認-点検-東-1", "", "東日本支店_情報セキュリティ点検.xlsx", "demo east security")); err != nil {
		return false, err
	}
	if err := submitReference(security, "west", users["west"], "共有フォルダで提出済み（デモ）", false, seedReference(model.ReferenceSharedFolder, "", `\\fileserver\経営企画部\情報セキュリティ点検\西日本支店.xlsx`, "西日本支店.xlsx", "demo west security")); err != nil {
		return false, err
	}
	// 北関東工場 stays unsubmitted, so the missing-site view has content.

	// (a') A real monthly series: last month closed with submissions,
	// this month created as its next edition, so the previous
	// submission is one click away. Nobody scheduled it — the seed
	// plays the person who pressed 次回分を作成.
	currentDeadline := seedDate(7)
	previousDeadline := advanceDateMonths(currentDeadline, -1, 0)
	previousMonth, _ := time.Parse("2006-01-02", previousDeadline)
	monthlyPrev, err := s.CreateCase(NewCase{Kind: model.CaseKindInternal,
		Title:       fmt.Sprintf("%d年%d月分 支店・工場 月次業務報告", previousMonth.Year(), int(previousMonth.Month())),
		Description: "月次業務報告を添付の様式で回収します。これは既存の受け渡し経路がない場合の、Shokaiへ実体も置く例外例です。実在しないデモ案件です。",
		SenderOrgID: owner, OwnerOrgID: owner, OwnerUserID: aoki, Deadline: previousDeadline,
		DeadlineAnchorDay: dateAnchorDay(currentDeadline),
		Status:            model.CaseSent, ResponseMethod: model.ResponseFile, FileHandoff: model.FileHandoffUpload, Cadence: model.CadenceMonthly, RecipientOrg: sites})
	if err != nil {
		return false, fmt.Errorf("seed company monthly previous: %w", err)
	}
	if err := assignSiteUsers(monthlyPrev); err != nil {
		return false, err
	}
	if err := submitFile(monthlyPrev, "factory", users["factory"], "前月のデモ提出", false, "北関東工場_月次業務報告.csv",
		"項目,今月実績,前月との差,コメント\n生産量,1150,+20,デモ数値\n"); err != nil {
		return false, err
	}
	if err := submitFile(monthlyPrev, "east", users["east"], "前月のデモ提出", false, "東日本支店_月次業務報告.csv",
		"項目,今月実績,前月との差,コメント\n受注件数,86,+3,デモ数値\n"); err != nil {
		return false, err
	}
	if err := s.UpdateCaseStatus(monthlyPrev, model.CaseClosed); err != nil {
		return false, err
	}
	monthly, err := s.CreateNextEdition(monthlyPrev, aoki)
	if err != nil {
		return false, fmt.Errorf("seed company monthly: %w", err)
	}
	if err := s.IssueCase(monthly); err != nil {
		return false, err
	}
	if err := assignSiteUsers(monthly); err != nil {
		return false, err
	}
	if err := attach(monthly, model.AttachmentTemplate, "月次業務報告_様式.csv", "項目,今月実績,前月との差,コメント\n"); err != nil {
		return false, err
	}
	if err := submitFile(monthly, "factory", users["factory"], "デモ提出", false, "北関東工場_月次業務報告.csv",
		"項目,今月実績,前月との差,コメント\n生産量,1200,+50,デモ数値\n"); err != nil {
		return false, err
	}

	// (b) An external request split internally, with an internal
	// deadline ahead of the auditor's. Approval itself stays in the
	// existing procedure; Shokai only records deadlines and files.
	audit, err := s.CreateCase(NewCase{Kind: model.CaseKindExternalIncoming, Title: "デモ監査法人 監査証憑の提出依頼",
		Description: "監査法人から届いた証憑依頼を登録し、経理部・情報システム部と分担して経営企画部が取りまとめます。社内の承認は既存の手続きで進め、Shokaiには期限と提出物だけを記録します。実在しないデモ案件です。",
		SenderOrgID: ids["auditor"], OwnerOrgID: owner, OwnerUserID: aoki, Deadline: seedDate(10), InternalDeadline: seedDate(5),
		Status: model.CaseInProgress, ResponseMethod: model.ResponseFile,
		RecipientOrg: []int64{owner, ids["accounting"], ids["it"]}})
	if err != nil {
		return false, fmt.Errorf("seed company audit: %w", err)
	}
	if err := attachReference(audit, model.AttachmentOriginal, seedReference(model.ReferenceEmail, "デモ監査依頼-1", "", "監査証憑依頼リスト.xlsx", "demo audit request")); err != nil {
		return false, err
	}
	if err := submitReference(audit, "accounting", users["accounting"], "承認システムで提出済み（デモ）", false, seedReference(model.ReferenceApprovalSystem, "デモ承認-監査-1", "", "経理部_監査証憑.xlsx", "demo accounting evidence")); err != nil {
		return false, err
	}

	// (c) External origin from a customer: its survey is registered
	// by 経営企画部, the sites submit their shares over existing
	// routes, and the final submission back to the customer will be
	// recorded here when it is sent. The customer never logs in.
	customer, err := s.CreateCase(NewCase{Kind: model.CaseKindExternalIncoming,
		Title:       fmt.Sprintf("%d年度 デモ取引先 サステナビリティ調査（社内取りまとめ）", year),
		Description: "取引先から届いた調査を経営企画部が登録し、支店・工場で分担します。各拠点の提出は既存経路で受け渡して参照を記録し、取引先への最終提出も既存経路で送ってここに記録します。実在しないデモ案件です。",
		SenderOrgID: ids["customer"], OwnerOrgID: owner, OwnerUserID: aoki, Deadline: seedDate(21), InternalDeadline: seedDate(14),
		Status: model.CaseInProgress, ResponseMethod: model.ResponseFile, Cadence: model.CadenceAnnual,
		RecipientOrg: sites})
	if err != nil {
		return false, fmt.Errorf("seed company customer: %w", err)
	}
	if err := assignSiteUsers(customer); err != nil {
		return false, err
	}
	if err := submitReference(customer, "east", users["east"], "承認システムで提出済み（デモ）", false, seedReference(model.ReferenceApprovalSystem, "デモ承認-取引先調査-東-1", "", "東日本支店_回答.xlsx", "demo east customer answer")); err != nil {
		return false, err
	}

	// (d) Direct form input stays the exception: a few fixed numbers
	// worth totalling on screen. No emissions calculation is implied.
	quarterDeadline, _ := time.Parse("2006-01-02", seedDate(12))
	form, err := s.CreateCase(NewCase{Kind: model.CaseKindInternal,
		Title:       fmt.Sprintf("%d年Q%d 拠点別 電力使用量の定型数値確認", quarterDeadline.Year(), (int(quarterDeadline.Month())-1)/3+1),
		Description: "四半期ごとの定型数値のため画面入力を使う例です。請求書等で確認した今期の電力使用量を入れてください。排出量の計算はしません。実在しないデモ案件です。",
		SenderOrgID: owner, OwnerOrgID: owner, OwnerUserID: aoki, Deadline: seedDate(12),
		Status: model.CaseSent, ResponseMethod: model.ResponseForm, Cadence: model.CadenceQuarterly,
		Questions: []model.Question{
			{Label: "今期の電力使用量", Type: model.QuestionNumber, Unit: "kWh", Required: true, DecimalPlaces: 0, MinValue: "0"},
			{Label: "備考", Type: model.QuestionFree},
		},
		RecipientOrg: sites})
	if err != nil {
		return false, fmt.Errorf("seed company form: %w", err)
	}
	if err := assignSiteUsers(form); err != nil {
		return false, err
	}
	questions, err := s.ListQuestions(form)
	if err != nil {
		return false, err
	}
	if r, err := recipient(form, "east"); err != nil {
		return false, err
	} else if len(questions) > 0 {
		if err := s.SubmitAnswers(r.ID, map[int64]string{questions[0].ID: "12345"}); err != nil {
			return false, err
		}
		if err := s.UpdateRecipientStatus(r.ID, model.RecipientAnswered); err != nil {
			return false, err
		}
	}

	_ = s.Audit(aoki, "case.create", "case", security, "起点：組織内の案件を作成（会社デモ）")
	_ = s.Audit(aoki, "case.create", "case", audit, "起点：外部の案件を登録（会社デモ）")
	_ = s.Audit(aoki, "case.create", "case", customer, "起点：外部の案件を登録（会社デモ）")
	return true, nil
}

func (s *Store) HasDemoUsers() bool {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE disabled=0 AND (email LIKE '%@aozora-city.example.com' OR email IN ('planning@example.com','accounting@example.com','it@example.com','east@example.com','west@example.com','factory@example.com'))`).Scan(&n)
	return n > 0
}
