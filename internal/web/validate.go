package web

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"shokai/internal/model"
)

// Answer input validation (requirement Q-05, 必須）.
//
// Validation is server-side and authoritative: it runs in
// submitAnswer on the 提出 (submit) action only. 下書き保存 (draft
// save) is deliberately NOT validated — a draft may be incomplete
// or mid-correction (Q-06), and blocking it would lose work. The
// Q-02 definition settings （入力値の範囲） follow the same rule:
// they constrain submissions, never drafts.
//
// When validation fails, submitAnswer re-renders the answer form
// with the posted values still in the fields and a per-question
// error message next to each offending item, so the problem is
// visible その場で (Q-05). Nothing is persisted on a failed
// submit and the recipient status does not change; the user can
// then either fix the values and resubmit, or press 下書き保存 to
// keep them as a draft.
//
// Rules per question type (Q-01; see model.QuestionType*):
//
//	required  empty (after trimming) is an error for every type.
//	          For select_multi, empty means "nothing chosen".
//	number    ASCII digits with an optional sign and an optional
//	          decimal part ("123", "-4", "12.5"). Commas, units,
//	          full-width digits, exponents ("1e5") and the
//	          ParseFloat specials ("NaN", "Inf") are rejected so
//	          that stored values are always machine-summable.
//	          The question's 小数桁数 (DecimalPlaces, Q-02) caps
//	          the digits after the decimal point when set, and
//	          its 入力値の範囲 (MinValue/MaxValue) bounds the value.
//	amount    an integer number of yen. Commas are accepted on
//	          input ("12,000") and normalized away when the answer
//	          is saved (see normalizeAmountValue); decimals are
//	          rejected. The range bounds apply as for number.
//	date      a real calendar date in "YYYY-MM-DD" form; the
//	          HTML date input produces exactly this, and an
//	          impossible date (2026-02-30) is rejected.
//	select    the value must be exactly one of the question's
//	          defined options (a crafted POST with an out-of-range
//	          value is rejected). This is also the
//	          definition-consistency （整合） check: Q-04 calculated
//	          questions are not implemented in the model, so no
//	          cross-question consistency rules exist to check.
//	select_multi every stored token (the stored value joins the
//	          chosen options with newlines) must be one of the
//	          defined options.
//	text/free length sanity caps below. The requirements set no
//	          explicit limits for these types, so the caps are
//	          generous and only stop absurd input.
const (
	maxTextAnswerRunes   = 1000
	maxFreeAnswerRunes   = 10000
	maxNumberAnswerRunes = 64
)

// numberPattern matches a plain decimal number: optional sign,
// integer part, optional fractional part.
var numberPattern = regexp.MustCompile(`^[+-]?[0-9]+(\.[0-9]+)?$`)

// amountPattern matches an integer amount (after commas have been
// stripped): optional sign, digits only.
var amountPattern = regexp.MustCompile(`^[+-]?[0-9]+$`)

// datePattern matches the "YYYY-MM-DD" shape; calendar validity
// (leap years, month lengths) is checked separately by time.Parse.
var datePattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)

// normalizeAmountValue strips the separators accepted in amount
// input (commas and spaces) so the stored value is a plain integer
// string. It is applied when an answer is saved — drafts and
// submissions alike — so aggregation can always sum stored values.
func normalizeAmountValue(v string) string {
	v = strings.ReplaceAll(v, ",", "")
	v = strings.ReplaceAll(v, " ", "")
	v = strings.ReplaceAll(v, "　", "")
	return v
}

// splitMultiValue splits a stored select_multi answer into its
// chosen options (newline-joined by the answer handler).
func splitMultiValue(v string) []string {
	var out []string
	for _, tok := range strings.Split(v, "\n") {
		if tok = strings.TrimSpace(tok); tok != "" {
			out = append(out, tok)
		}
	}
	return out
}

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
			switch q.Type {
			case model.QuestionSelect:
				return "必須項目です。選択してください。"
			case model.QuestionSelectMulti:
				return "必須項目です。1つ以上選択してください。"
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
		if q.DecimalPlaces >= 0 {
			frac := 0
			if i := strings.IndexByte(value, '.'); i >= 0 {
				frac = len(value) - i - 1
			}
			if frac > q.DecimalPlaces {
				if q.DecimalPlaces == 0 {
					return "整数で入力してください。"
				}
				return fmt.Sprintf("小数第%d位までで入力してください。", q.DecimalPlaces)
			}
		}
		return checkRange(q, value)
	case model.QuestionAmount:
		digits := normalizeAmountValue(value)
		if utf8.RuneCountInString(digits) > maxNumberAnswerRunes || !amountPattern.MatchString(digits) {
			return "金額は整数で入力してください（例：12000、12,000）。小数・単位・全角文字は使えません。"
		}
		return checkRange(q, digits)
	case model.QuestionDate:
		if !datePattern.MatchString(value) {
			return "日付で入力してください（例：2026-04-01）。"
		}
		if _, err := time.Parse("2006-01-02", value); err != nil {
			return "存在する日付を入力してください。"
		}
	case model.QuestionSelect:
		for _, opt := range q.OptionsList() {
			if opt == value {
				return ""
			}
		}
		return "選択肢の中から選んでください。"
	case model.QuestionSelectMulti:
		opts := map[string]bool{}
		for _, opt := range q.OptionsList() {
			opts[opt] = true
		}
		for _, tok := range splitMultiValue(value) {
			if !opts[tok] {
				return "選択肢の中から選んでください。"
			}
		}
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

// checkRange enforces a question's 入力値の範囲 (Q-02) on an
// already format-validated numeric value. Bounds are stored as
// plain numeric text and were themselves validated when the
// question was defined; an unparseable bound (only possible for
// hand-edited data) is ignored rather than blocking answers.
func checkRange(q model.Question, value string) string {
	f, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return ""
	}
	unit := q.DisplayUnit()
	if q.MinValue != "" {
		if min, err := strconv.ParseFloat(q.MinValue, 64); err == nil && f < min {
			return fmt.Sprintf("%s%s以上で入力してください。", q.MinValue, unit)
		}
	}
	if q.MaxValue != "" {
		if max, err := strconv.ParseFloat(q.MaxValue, 64); err == nil && f > max {
			return fmt.Sprintf("%s%s以下で入力してください。", q.MaxValue, unit)
		}
	}
	return ""
}
