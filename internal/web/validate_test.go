package web

import (
	"strings"
	"testing"

	"shokai/internal/model"
)

func TestValidateAnswerValue(t *testing.T) {
	reqText := model.Question{Type: model.QuestionText, Required: true}
	optNum := model.Question{Type: model.QuestionNumber}
	sel := model.Question{Type: model.QuestionSelect, Options: "はい\nいいえ", Required: true}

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
	}
	for _, c := range cases {
		if got := validateAnswerValue(c.q, c.value); (got != "") != c.wantErr {
			t.Errorf("%s: validateAnswerValue(%q) = %q, wantErr=%v", c.name, c.value, got, c.wantErr)
		}
	}
}
