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

// Seed inserts one prefectural office: an internal 部・課・係 tree,
// external counterparty records, and the three Phase 1 case kinds.
// Municipalities never log in; staff record and proxy-enter replies.
func (s *Store) Seed() (bool, error) {
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM organizations`).Scan(&count); err != nil {
		return false, err
	}
	if count > 0 {
		return false, nil
	}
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
		{"env", "環境部", "internal", "", 10}, {"env-policy", "環境政策課", "internal", "env", 10},
		{"env-planning", "企画係", "internal", "env-policy", 10}, {"waste", "廃棄物対策課", "internal", "env", 20},
		{"general", "総務部", "internal", "", 20}, {"personnel", "人事課", "internal", "general", 10},
		{"agri", "農林水産部", "internal", "", 30}, {"food", "食の安全・地産地消課", "internal", "agri", 10},
		{"moe", "環境省", "external", "", 10}, {"aozora-city", "さくら市", "external", "", 20},
		{"kitakyushu-city", "北九州市", "external", "", 30}, {"midori-city", "みどり市", "external", "", 40},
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
		{"env-planning", "山田 太郎", "yamada@aozora-city.example.com", model.RoleAdmin},
		{"env-planning", "佐藤 花子", "sato@aozora-city.example.com", model.RoleStaff},
		{"waste", "鈴木 一郎", "suzuki@aozora-city.example.com", model.RoleStaff},
		{"food", "高橋 美咲", "takahashi@aozora-city.example.com", model.RoleStaff},
		{"personnel", "田中 健", "tanaka@aozora-city.example.com", model.RoleStaff},
	} {
		id, err := s.CreateUser(ids[u.org], u.name, u.mail, u.role, hash, false)
		if err != nil {
			return false, err
		}
		users[u.mail] = id
	}
	owner := ids["env-planning"]
	yamada := users["yamada@aozora-city.example.com"]
	date := func(days int) string { return time.Now().AddDate(0, 0, days).Format("2006-01-02") }
	case1, err := s.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "令和8年度 庁内食品ロス削減取組状況調査",
		Description: "添付の様式で関係部署の昨年度実績と今年度計画を回収します。ファイル提出が標準で、共有フォルダの保存先リンクも使えます。", SenderOrgID: owner, OwnerOrgID: owner,
		OwnerUserID: yamada, Deadline: date(14), Status: model.CaseSent, ResponseMethod: model.ResponseFile, IsPeriodic: true,
		RecipientOrg: []int64{ids["waste"], ids["food"], ids["personnel"]}})
	if err != nil {
		return false, fmt.Errorf("seed internal: %w", err)
	}
	recs, _ := s.ListRecipients(case1)
	for _, r := range recs {
		if r.OrgID == ids["waste"] {
			_ = s.AssignRecipientUser(r.ID, users["suzuki@aozora-city.example.com"])
		}
	}
	writeSeedFile := func(caseID int64, name, body string) (model.SubmissionFile, error) {
		storage, err := NewStorageName()
		if err != nil {
			return model.SubmissionFile{}, err
		}
		path := s.AttachmentFilePath(caseID, storage)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return model.SubmissionFile{}, err
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			return model.SubmissionFile{}, err
		}
		sum := sha256.Sum256([]byte(body))
		return model.SubmissionFile{FileName: name, ContentType: "text/csv; charset=utf-8", Size: int64(len(body)), StorageName: storage, SHA256: hex.EncodeToString(sum[:])}, nil
	}
	if tmpl, err := writeSeedFile(case1, "食品ロス削減取組状況調査_様式.csv", "取組の有無,昨年度の実績量（トン）,関連予算額（円）,概要・課題\n"); err == nil {
		_, _ = s.CreateAttachment(model.Attachment{CaseID: case1, FileName: tmpl.FileName, ContentType: tmpl.ContentType, Size: tmpl.Size, StorageName: tmpl.StorageName, UploadedBy: yamada})
	}
	for _, rec := range recs {
		switch rec.OrgID {
		case ids["waste"]:
			if f, err := writeSeedFile(case1, "廃棄物対策課_回答.csv", "取組の有無,昨年度の実績量（トン）,関連予算額（円）,概要・課題\n実施している,128.5,1500000,庁内食堂と連携\n"); err == nil {
				_, _ = s.CreateSubmission(rec.ID, users["suzuki@aozora-city.example.com"], "デモ提出", false, []model.SubmissionFile{f}, nil)
			}
		case ids["food"]:
			_, _ = s.CreateSubmission(rec.ID, users["takahashi@aozora-city.example.com"], "共有フォルダで共同編集したため保存先を提出（デモ）", false, nil,
				[]model.SubmissionLink{{Location: `\\fileserver\環境部\食品ロス調査\食の安全・地産地消課.xlsx`, Label: "共有フォルダ"}})
		}
	}
	case2, err := s.CreateCase(NewCase{Kind: model.CaseKindExternalIncoming, Title: "地域循環共生圏の取組状況について（照会）",
		Description: "環境省からの照会。原本は添付し、関係部署で分担して企画係が取りまとめます。",
		SenderOrgID: ids["moe"], OwnerOrgID: owner, OwnerUserID: yamada, Deadline: date(10), InternalDeadline: date(5),
		Status: model.CaseInProgress, Questions: []model.Question{{Label: "担当分野の取組件数", Type: model.QuestionNumber, Required: true, DecimalPlaces: 0}, {Label: "代表的な取組の概要", Type: model.QuestionFree}},
		RecipientOrg: []int64{owner, ids["waste"], ids["food"]}})
	if err != nil {
		return false, err
	}
	case3, err := s.CreateCase(NewCase{Kind: model.CaseKindExternalOutgoing, Title: "令和8年度 市町村食品ロス削減取組状況調査（記録）",
		Description: "市町村へ文書・メールで照会。相手はログインせず、返ってきたファイルを職員が代理登録します。",
		SenderOrgID: owner, OwnerOrgID: owner, OwnerUserID: yamada, Deadline: date(21), Status: model.CaseSent, ResponseMethod: model.ResponseFile, IsPeriodic: true,
		RecipientOrg: []int64{ids["aozora-city"], ids["kitakyushu-city"], ids["midori-city"]}})
	if err != nil {
		return false, err
	}
	if recs3, _ := s.ListRecipients(case3); true {
		for _, rec := range recs3 {
			if rec.OrgID == ids["aozora-city"] {
				if f, err := writeSeedFile(case3, "さくら市_回答.csv", "取組の有無,昨年度の実績量（トン）\n実施している,210.0\n"); err == nil {
					_, _ = s.CreateSubmission(rec.ID, yamada, "メールで受領（デモ）", true, []model.SubmissionFile{f}, nil)
				}
			}
		}
	}
	_, _ = s.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "庁内ペーパーレス化の進捗確認",
		Description: "項目が少ない定型数値のため画面入力を使う例。下書き。", SenderOrgID: owner, OwnerOrgID: owner,
		OwnerUserID: yamada, Deadline: date(30), Status: model.CaseDraft,
		Questions:    []model.Question{{Label: "会議資料の電子化率", Type: model.QuestionNumber, Unit: "％", DecimalPlaces: 1, MinValue: "0", MaxValue: "100"}},
		RecipientOrg: []int64{ids["waste"], ids["personnel"]}})
	_ = s.Audit(yamada, "case.create", "case", case1, "庁内照会を作成（シードデータ）")
	_ = s.Audit(yamada, "case.create", "case", case2, "外部からの受照会を登録（シードデータ）")
	_ = s.Audit(yamada, "recipient.answer", "case", case3, "職員が外部機関「さくら市」から受け取ったファイル・リンクを代理登録（第1版）")
	return true, nil
}
