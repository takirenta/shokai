package store

import (
	"fmt"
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
	questions := []model.Question{
		{Label: "取組の有無", Type: model.QuestionSelect, Options: "実施している\n実施していない\n検討中", Required: true, Section: "取組状況"},
		{Label: "昨年度の実績量", Type: model.QuestionNumber, Unit: "トン", DecimalPlaces: 1, MinValue: "0", Section: "取組状況", Example: "128.5"},
		{Label: "関連予算額", Type: model.QuestionAmount, MinValue: "0", Section: "取組状況"},
		{Label: "概要・課題", Type: model.QuestionFree, Section: "詳細"},
	}
	case1, err := s.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "令和8年度 庁内食品ロス削減取組状況調査",
		Description: "関係部署の昨年度実績と今年度計画を庁内で取りまとめます。", SenderOrgID: owner, OwnerOrgID: owner,
		OwnerUserID: yamada, Deadline: date(14), Status: model.CaseSent, Questions: questions, IsPeriodic: true,
		RecipientOrg: []int64{ids["waste"], ids["food"], ids["personnel"]}})
	if err != nil {
		return false, fmt.Errorf("seed internal: %w", err)
	}
	answer := func(caseID, orgID int64, vals ...string) error {
		recs, _ := s.ListRecipients(caseID)
		qs, _ := s.ListQuestions(caseID)
		for _, r := range recs {
			if r.OrgID == orgID {
				m := map[int64]string{}
				for i, v := range vals {
					if i < len(qs) {
						m[qs[i].ID] = v
					}
				}
				if err := s.SaveAnswers(r.ID, m); err != nil {
					return err
				}
				return s.UpdateRecipientStatus(r.ID, model.RecipientAnswered)
			}
		}
		return nil
	}
	_ = answer(case1, ids["waste"], "実施している", "128.5", "1500000", "庁内食堂と連携。")
	recs, _ := s.ListRecipients(case1)
	for _, r := range recs {
		if r.OrgID == ids["waste"] {
			_ = s.AssignRecipientUser(r.ID, users["suzuki@aozora-city.example.com"])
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
		Description: "市町村へ文書・メールで照会。相手はログインせず、返ってきた回答を職員が記録・代理入力します。",
		SenderOrgID: owner, OwnerOrgID: owner, OwnerUserID: yamada, Deadline: date(21), Status: model.CaseSent, Questions: questions, IsPeriodic: true,
		RecipientOrg: []int64{ids["aozora-city"], ids["kitakyushu-city"], ids["midori-city"]}})
	if err != nil {
		return false, err
	}
	_ = answer(case3, ids["aozora-city"], "実施している", "210.0", "3000000", "メールで受領した調査票を転記。")
	_, _ = s.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "庁内ペーパーレス化の進捗確認",
		Description: "下書き。発出すると宛先部署全てが送付済になります。", SenderOrgID: owner, OwnerOrgID: owner,
		OwnerUserID: yamada, Deadline: date(30), Status: model.CaseDraft,
		Questions:    []model.Question{{Label: "会議資料の電子化率", Type: model.QuestionNumber, Unit: "％", DecimalPlaces: 1, MinValue: "0", MaxValue: "100"}},
		RecipientOrg: []int64{ids["waste"], ids["personnel"]}})
	_ = s.Audit(yamada, "case.create", "case", case1, "庁内照会を作成（シードデータ）")
	_ = s.Audit(yamada, "case.create", "case", case2, "外部からの受照会を登録（シードデータ）")
	_ = s.Audit(yamada, "recipient.answer", "case", case3, "職員が外部機関「さくら市」から受け取った回答を代理入力（提出）")
	return true, nil
}
