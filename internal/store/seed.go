package store

import (
	"fmt"
	"time"

	"shokai/internal/auth"
	"shokai/internal/model"
)

// SeedPassword is the password given to every seeded demo user.
// It is documented in docs/development.md. Demo only — real accounts
// are created with `shokai create-admin` and the admin flow.
const SeedPassword = "shokai-demo-1234"

// Seed inserts demo data (organizations, users, three cases in
// different states) so a fresh install can be tried immediately.
// It is a no-op when organizations already exist.
// Returns true when data was inserted.
func (s *Store) Seed() (bool, error) {
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM organizations`).Scan(&count); err != nil {
		return false, err
	}
	if count > 0 {
		return false, nil
	}

	// --- organizations & users -------------------------------------
	orgIDs := map[string]int64{}
	for _, o := range []model.Organization{
		{Name: "あおぞら県庁", Code: "aozora-pref"},
		{Name: "さくら市", Code: "aozora-city"},
		{Name: "北九州市", Code: "kitakyushu-city"},
		{Name: "みどり市", Code: "midori-city"},
		{Name: "環境省", Code: "moe"},
	} {
		res, err := s.db.Exec(`INSERT INTO organizations (name, code) VALUES (?, ?)`, o.Name, o.Code)
		if err != nil {
			return false, fmt.Errorf("seed org %s: %w", o.Code, err)
		}
		id, _ := res.LastInsertId()
		orgIDs[o.Code] = id
	}

	seedHash, err := auth.HashPassword(SeedPassword)
	if err != nil {
		return false, fmt.Errorf("seed password hash: %w", err)
	}
	userIDs := map[string]int64{}
	for _, u := range []struct {
		org  string
		name string
		mail string
		role string
	}{
		{"aozora-pref", "山田 太郎", "yamada@aozora-city.example.com", model.RoleAdmin},
		{"aozora-pref", "佐藤 花子", "sato@aozora-city.example.com", model.RoleSender},
		{"aozora-city", "鈴木 一郎", "suzuki@example.city.aozora.jp", model.RoleResponder},
		{"kitakyushu-city", "高橋 美咲", "takahashi@example.city.kitakyushu.jp", model.RoleResponder},
		{"midori-city", "田中 健", "tanaka@example.city.midori.jp", model.RoleResponder},
	} {
		res, err := s.db.Exec(`INSERT INTO users (org_id, name, email, role, password_hash) VALUES (?, ?, ?, ?, ?)`,
			orgIDs[u.org], u.name, u.mail, u.role, seedHash)
		if err != nil {
			return false, fmt.Errorf("seed user %s: %w", u.mail, err)
		}
		id, _ := res.LastInsertId()
		userIDs[u.mail] = id
	}

	pref := orgIDs["aozora-pref"]
	yamada := userIDs["yamada@aozora-city.example.com"]
	deadline := func(days int) string {
		return time.Now().AddDate(0, 0, days).Format("2006-01-02")
	}

	// --- case 1: outgoing, sent, one organization has answered -----
	case1, err := s.CreateCase(NewCase{
		Direction:   model.DirectionOutgoing,
		Title:       "令和8年度 食品ロス削減取組状況調査",
		Description: "各市の令和7年度の取組実績と令和8年度の計画をお聞かせください。",
		SenderOrgID: pref,
		OwnerUserID: yamada,
		Deadline:    deadline(14),
		Status:      model.CaseSent,
		Questions: []model.Question{
			{Label: "食品ロス削減の取組の有無", Type: model.QuestionSelect, Options: "実施している\n実施していない\n検討中", Required: true, Section: "取組状況"},
			{Label: "令和7年度の食品ロス削減量", Type: model.QuestionNumber, Section: "取組状況",
				Unit: "トン", DecimalPlaces: 1, MinValue: "0",
				HelpText: "令和7年度に削減できた食品ロスの量を記入してください。", Example: "128.5"},
			{Label: "令和7年度の食品ロス削減関連予算額", Type: model.QuestionAmount, Section: "取組状況",
				MinValue: "0", HelpText: "関連事業の予算額の合計を記入してください。", Example: "1,500,000"},
			{Label: "実施している取組", Type: model.QuestionSelectMulti, Section: "取組の内容",
				Options:  "フードドライブ\n学校給食の残渣削減\n食品関連事業者との連携\n住民啓発\nその他",
				HelpText: "当てはまるものをすべて選択してください。"},
			{Label: "現在の取組を開始した日", Type: model.QuestionDate, Section: "取組の内容"},
			{Label: "担当部署名", Type: model.QuestionText, Required: true, Section: "担当・詳細"},
			{Label: "取組の概要・課題", Type: model.QuestionFree, Section: "担当・詳細"},
		},
		RecipientOrg: []int64{orgIDs["aozora-city"], orgIDs["kitakyushu-city"], orgIDs["midori-city"]},
	})
	if err != nil {
		return false, fmt.Errorf("seed case1: %w", err)
	}

	// さくら市 answers.
	recipients, err := s.ListRecipients(case1)
	if err != nil {
		return false, err
	}
	questions, err := s.ListQuestions(case1)
	if err != nil {
		return false, err
	}
	for _, r := range recipients {
		if r.OrgID != orgIDs["aozora-city"] {
			continue
		}
		answers := map[int64]string{}
		for _, q := range questions {
			switch q.Position {
			case 1:
				answers[q.ID] = "実施している"
			case 2:
				answers[q.ID] = "128.5"
			case 3:
				answers[q.ID] = "1500000"
			case 4:
				answers[q.ID] = "フードドライブ\n学校給食の残渣削減"
			case 5:
				answers[q.ID] = "2025-04-01"
			case 6:
				answers[q.ID] = "環境局 循環型社会推進課"
			case 7:
				answers[q.ID] = "学校給食の残渣削減とフードドライブを実施。課題は食品関連事業者との連携。"
			}
		}
		if err := s.SaveAnswers(r.ID, answers); err != nil {
			return false, err
		}
		if err := s.UpdateRecipientStatus(r.ID, model.RecipientAnswered); err != nil {
			return false, err
		}
	}

	// --- case 2: incoming from the ministry, in progress ------------
	case2, err := s.CreateCase(NewCase{
		Direction:   model.DirectionIncoming,
		Title:       "地域循環共生圏の取組状況について（照会）",
		Description: "環境省からの照会。県内の取組状況を取りまとめて回答すること。",
		SenderOrgID: orgIDs["moe"],
		OwnerUserID: yamada,
		Deadline:    deadline(7),
		Status:      model.CaseInProgress,
		Questions: []model.Question{
			{Label: "県内の取組件数", Type: model.QuestionNumber, Required: true, DecimalPlaces: -1},
			{Label: "代表的な取組の概要", Type: model.QuestionFree},
		},
		RecipientOrg: []int64{pref},
	})
	if err != nil {
		return false, fmt.Errorf("seed case2: %w", err)
	}

	// --- case 3: outgoing draft --------------------------------------
	if _, err := s.CreateCase(NewCase{
		Direction:   model.DirectionOutgoing,
		Title:       "庁内ペーパーレス化の進捗確認",
		Description: "下書き。発出前に項目を確認すること。",
		SenderOrgID: pref,
		OwnerUserID: yamada,
		Deadline:    deadline(30),
		Status:      model.CaseDraft,
		Questions: []model.Question{
			{Label: "会議資料の電子化率", Type: model.QuestionNumber, Unit: "％", DecimalPlaces: 1, MinValue: "0", MaxValue: "100"},
		},
		RecipientOrg: []int64{orgIDs["aozora-city"]},
	}); err != nil {
		return false, fmt.Errorf("seed case3: %w", err)
	}

	// --- audit trail ---------------------------------------------------
	_ = s.Audit(yamada, "case.create", "case", case1, "案件を作成（シードデータ）")
	_ = s.Audit(yamada, "case.create", "case", case2, "受照会を登録（シードデータ）")
	_ = s.Audit(userIDs["suzuki@example.city.aozora.jp"], "recipient.answer", "case", case1, "さくら市が回答を提出")
	return true, nil
}
