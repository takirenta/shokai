package web

import (
	"net/http"
	"strconv"
	"strings"

	"shokai/internal/model"
)

// Shared parsing of question definitions from the case create /
// edit forms (Q-01〜Q-03). Both forms render one block of fields
// per question with the prefix "q{n}_":
//
//	q{n}_label     項目名
//	q{n}_type      型 (one of the model.Question* keys)
//	q{n}_options   選択肢 (select / select_multi, one per line)
//	q{n}_required  必須
//	q{n}_section   セクション見出し (Q-03)
//	q{n}_help      補足説明・記入要領 (Q-02)
//	q{n}_example   記入例 (Q-02)
//	q{n}_unit      単位 (number only, Q-02)
//	q{n}_decimals  小数桁数 (number only; blank = unconstrained)
//	q{n}_min       入力値の下限 (number / amount; blank = none)
//	q{n}_max       入力値の上限 (number / amount; blank = none)

// parseQuestionFields reads one question definition. The second
// return value is a Japanese error message about the definition
// itself (an invalid 小数桁数 or 範囲）; "" means the definition is
// usable. An unrecognized type falls back to 短文， following the
// forms' long-standing convention.
func parseQuestionFields(r *http.Request, prefix string) (model.Question, string) {
	qtype := r.FormValue(prefix + "_type")
	switch qtype {
	case model.QuestionText, model.QuestionNumber, model.QuestionAmount,
		model.QuestionSelect, model.QuestionSelectMulti, model.QuestionDate, model.QuestionFree:
	default:
		qtype = model.QuestionText
	}
	q := model.Question{
		Label:         strings.TrimSpace(r.FormValue(prefix + "_label")),
		Type:          qtype,
		Options:       strings.TrimSpace(r.FormValue(prefix + "_options")),
		Required:      r.FormValue(prefix+"_required") != "",
		Section:       strings.TrimSpace(r.FormValue(prefix + "_section")),
		HelpText:      strings.TrimSpace(r.FormValue(prefix + "_help")),
		Example:       strings.TrimSpace(r.FormValue(prefix + "_example")),
		Unit:          strings.TrimSpace(r.FormValue(prefix + "_unit")),
		DecimalPlaces: -1,
		MinValue:      strings.TrimSpace(r.FormValue(prefix + "_min")),
		MaxValue:      strings.TrimSpace(r.FormValue(prefix + "_max")),
	}
	if raw := strings.TrimSpace(r.FormValue(prefix + "_decimals")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 10 {
			return q, "小数桁数は0〜10の整数で入力してください。"
		}
		q.DecimalPlaces = n
	}
	for _, bound := range []struct {
		name  string
		value string
	}{{"下限", q.MinValue}, {"上限", q.MaxValue}} {
		if bound.value != "" && !numberPattern.MatchString(bound.value) {
			return q, "入力値の範囲（" + bound.name + "）は数値で入力してください。"
		}
	}
	if q.MinValue != "" && q.MaxValue != "" {
		min, _ := strconv.ParseFloat(q.MinValue, 64)
		max, _ := strconv.ParseFloat(q.MaxValue, 64)
		if min > max {
			return q, "入力値の範囲は、下限が上限以下になるよう入力してください。"
		}
	}
	return q, ""
}

// questionGroup is a run of consecutive questions sharing one
// section heading (Q-03), in position order. An empty Section is
// an ungrouped run and renders without a heading.
type questionGroup struct {
	Section   string
	Questions []model.Question
}

// groupQuestions groups position-ordered questions into
// consecutive same-section runs for display.
func groupQuestions(qs []model.Question) []questionGroup {
	var groups []questionGroup
	for _, q := range qs {
		if n := len(groups); n > 0 && groups[n-1].Section == q.Section {
			groups[n-1].Questions = append(groups[n-1].Questions, q)
		} else {
			groups = append(groups, questionGroup{Section: q.Section, Questions: []model.Question{q}})
		}
	}
	return groups
}
