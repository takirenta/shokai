package web

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"shokai/internal/model"
)

// Answer input validation (requirement Q-05, 必須）.
//
// Validation is server-side and authoritative: it runs in
// submitAnswer on the 提出 (submit) action only. 下書き保存 (draft
// save) is deliberately NOT validated — a draft may be incomplete
// or mid-correction (Q-06), and blocking it would lose work.
//
// When validation fails, submitAnswer re-renders the answer form
// with the posted values still in the fields and a per-question
// error message next to each offending item, so the problem is
// visible その場で (Q-05). Nothing is persisted on a failed
// submit and the recipient status does not change; the user can
// then either fix the values and resubmit, or press 下書き保存 to
// keep them as a draft.
//
// Rules per question type (the data model implements text / number
// / select / free — see model.QuestionType*):
//
//	required  empty (after trimming) is an error for every type.
//	number    ASCII digits with an optional sign and an optional
//	          decimal part ("123", "-4", "12.5"). Commas, units,
//	          full-width digits, exponents ("1e5") and the
//	          ParseFloat specials ("NaN", "Inf") are rejected so
//	          that stored values are always machine-summable.
//	select    the value must be exactly one of the question's
//	          defined options (a crafted POST with an out-of-range
//	          value is rejected). This is also the
//	          definition-consistency （整合） check: Q-04 calculated
//	          questions are not implemented in the model, so no
//	          cross-question consistency rules exist to check.
//	text/free length sanity caps below. The requirements set no
//	          explicit limits (Q-02 ranges are not in the schema),
//	          so the caps are generous and only stop absurd input.
const (
	maxTextAnswerRunes   = 1000
	maxFreeAnswerRunes   = 10000
	maxNumberAnswerRunes = 64
)

// numberPattern matches a plain decimal number: optional sign,
// integer part, optional fractional part.
var numberPattern = regexp.MustCompile(`^[+-]?[0-9]+(\.[0-9]+)?$`)

// validateAnswers checks every question's value and returns the
// per-question error messages (empty map = all valid). Values are
// expected to be already trimmed, as submitAnswer does.
func validateAnswers(questions []model.Question, values map[int64]string) map[int64]string {
	errs := map[int64]string{}
	for _, q := range questions {
		if msg := validateAnswerValue(q, values[q.ID]); msg != "" {
			errs[q.ID] = msg
		}
	}
	return errs
}

// validateAnswerValue returns "" when the value is acceptable for
// the question, otherwise a Japanese error message for display
// next to the field.
func validateAnswerValue(q model.Question, value string) string {
	if value == "" {
		if q.Required {
			if q.Type == model.QuestionSelect {
				return "必須項目です。選択してください。"
			}
			return "必須項目です。入力してください。"
		}
		return ""
	}
	switch q.Type {
	case model.QuestionNumber:
		if utf8.RuneCountInString(value) > maxNumberAnswerRunes || !numberPattern.MatchString(value) {
			return "数値で入力してください（例：123、12.5）。カンマ・単位・全角文字は使えません。"
		}
	case model.QuestionSelect:
		for _, opt := range strings.Split(q.Options, "\n") {
			if strings.TrimSpace(opt) == value {
				return ""
			}
		}
		return "選択肢の中から選んでください。"
	case model.QuestionFree:
		if utf8.RuneCountInString(value) > maxFreeAnswerRunes {
			return fmt.Sprintf("文字数が上限（%d文字）を超えています。", maxFreeAnswerRunes)
		}
	default: // text and any future single-line type
		if utf8.RuneCountInString(value) > maxTextAnswerRunes {
			return fmt.Sprintf("文字数が上限（%d文字）を超えています。", maxTextAnswerRunes)
		}
	}
	return ""
}
