package web

import (
	"strings"
	"testing"

	"shokai/internal/model"
)

func TestValidateAnswerValue(t *testing.T) {
	reqText := model.Question{Type: model.QuestionText, Required: true}
	optNum := model.Question{Type: model.QuestionNumber, DecimalPlaces: -1}
	sel := model.Question{Type: model.QuestionSelect, Options: "はい\nいいえ", Required: true}
	amt := model.Question{Type: model.QuestionAmount, MinValue: "0"}
	dt := model.Question{Type: model.QuestionDate}
	multi := model.Question{Type: model.QuestionSelectMulti, Options: "甲\n乙\n丙"}
	reqMulti := model.Question{Type: model.QuestionSelectMulti, Options: "甲\n乙", Required: true}
	intNum := model.Question{Type: model.QuestionNumber, DecimalPlaces: 0}
	oneDec := model.Question{Type: model.QuestionNumber, DecimalPlaces: 1}
	ranged := model.Question{Type: model.QuestionNumber, DecimalPlaces: -1, MinValue: "0", MaxValue: "100"}

	cases := []struct {
		name    string
		q       model.Question
		value   string
		wantErr bool
	}{
		{"required empty", reqText, "", true},
		{"required filled", reqText, "環境局", false},
		{"number empty optional", optNum, "", false},
		{"number integer", optNum, "128", false},
		{"number decimal", optNum, "12.5", false},
		{"number negative", optNum, "-3", false},
		{"number text", optNum, "abc", true},
		{"number comma", optNum, "1,000", true},
		{"number exponent", optNum, "1e5", true},
		{"number fullwidth", optNum, "１２３", true},
		{"select valid", sel, "はい", false},
		{"select out of range", sel, "どちらでもない", true},
		{"select required empty", sel, "", true},
		{"text too long", reqText, strings.Repeat("あ", maxTextAnswerRunes+1), true},
		// 金額 (Q-01): integers only, commas accepted, range applies.
		{"amount plain", amt, "12000", false},
		{"amount commas", amt, "12,000", false},
		{"amount decimal", amt, "12.5", true},
		{"amount text", amt, "abc", true},
		{"amount below min", amt, "-100", true},
		{"amount empty optional", amt, "", false},
		// 日付 (Q-01): real calendar dates only.
		{"date valid", dt, "2026-04-01", false},
		{"date leap day", dt, "2028-02-29", false},
		{"date impossible", dt, "2026-02-30", true},
		{"date non-leap feb29", dt, "2026-02-29", true},
		{"date slashes", dt, "2026/04/01", true},
		{"date unpadded", dt, "2026-4-1", true},
		// 複数選択 (Q-01): every token must be a defined option.
		{"multi one", multi, "甲", false},
		{"multi two", multi, "甲\n丙", false},
		{"multi undefined token", multi, "甲\n丁", true},
		{"multi empty optional", multi, "", false},
		{"multi required empty", reqMulti, "", true},
		// 小数桁数 (Q-02).
		{"decimals zero ok", intNum, "12", false},
		{"decimals zero rejects fraction", intNum, "12.5", true},
		{"decimals one ok", oneDec, "12.5", false},
		{"decimals one rejects two", oneDec, "12.55", true},
		// 入力値の範囲 (Q-02).
		{"range inside", ranged, "50", false},
		{"range below", ranged, "-1", true},
		{"range above", ranged, "101", true},
		{"range at bounds", ranged, "100", false},
	}
	for _, c := range cases {
		if got := validateAnswerValue(c.q, c.value); (got != "") != c.wantErr {
			t.Errorf("%s: validateAnswerValue(%q) = %q, wantErr=%v", c.name, c.value, got, c.wantErr)
		}
	}
}
