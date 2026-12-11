package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"shokai/internal/model"
)

// formValues is a posted form kept for one re-render, so a
// validation error does not throw the person's typing away. It is
// only ever built from the current request (never stored), and file
// inputs are deliberately absent: a browser will not let a page put
// a chosen file back, so the screens say to choose it again.
type formValues struct {
	Values url.Values
}

func postedForm(r *http.Request) formValues {
	out := url.Values{}
	for k, vs := range r.Form {
		if k == "csrf_token" || strings.Contains(k, "password") {
			continue
		}
		out[k] = append([]string(nil), vs...)
	}
	return formValues{Values: out}
}

func (f formValues) Get(name string) string { return f.Values.Get(name) }

// Or is Get with the screen's usual default when nothing was posted.
func (f formValues) Or(name, fallback string) string {
	if _, ok := f.Values[name]; ok {
		return f.Values.Get(name)
	}
	return fallback
}

func (f formValues) At(name string, i int) string {
	if vs := f.Values[name]; i >= 0 && i < len(vs) {
		return vs[i]
	}
	return ""
}

func (f formValues) Has(name, value string) bool {
	for _, v := range f.Values[name] {
		if v == value {
			return true
		}
	}
	return false
}

func (f formValues) Present() bool { return len(f.Values) > 0 }

// Q is one field of question row i (q{i}_{name}).
func (f formValues) Q(i int, name string) string { return f.Get(fmt.Sprintf("q%d_%s", i, name)) }

// confirmChecked enforces the confirmation checkbox on the forms
// that carry one. The hidden marker is what the current screens
// send; a post without it is an older direct caller, whose
// authorization is checked exactly as before. The checkbox guards
// against a stray click, it is not an authorization rule.
func confirmChecked(w http.ResponseWriter, r *http.Request, what string) bool {
	if r.FormValue("confirm_required") == "1" && r.FormValue("confirm") != "1" {
		fail(w, http.StatusBadRequest, what+"前に、確認のチェックを入れてください。何も変更していません")
		return false
	}
	return true
}

// withWeekday adds the weekday to a displayed deadline
// ("2026-12-11" or "2026-12-11 15:00" -> "2026-12-11（金） 15:00").
// Display only: model.DeadlineText itself is untouched, because CSV,
// JSON and audit text also use it and must stay machine-plain.
func withWeekday(s string) string {
	if len(s) < 10 {
		return s
	}
	t, err := time.Parse("2006-01-02", s[:10])
	if err != nil {
		return s
	}
	return s[:10] + "（" + string([]rune("日月火水木金土")[t.Weekday()]) + "）" + s[10:]
}

// --- External reference rows -------------------------------------------

type referenceRowData struct {
	Number int
	Index  int
	Prefix string
	Form   formValues
}

type referenceRowsData struct {
	First     []referenceRowData
	Extra     []referenceRowData
	ExtraOpen bool
}

// OptionalOpen keeps a re-rendered form's optional reference fields
// visible when the person had typed (or the browser had hashed)
// anything into them. A fresh row starts with only the minimum:
// the route, and a document number or a location.
func (r referenceRowData) OptionalOpen() bool {
	for _, name := range []string{"label", "file_name", "size", "sha256", "note"} {
		if strings.TrimSpace(r.Form.At("ref_"+name, r.Index)) != "" {
			return true
		}
	}
	return false
}

// makeReferenceRows builds the shared reference fields: the first
// row in the open, the rest folded away unless a re-rendered form
// has typing in them. prefix keeps element IDs unique when one page
// carries two reference forms.
func makeReferenceRows(prefix string, n int, form formValues) referenceRowsData {
	var out referenceRowsData
	for i := 0; i < n; i++ {
		row := referenceRowData{Number: i + 1, Index: i, Prefix: prefix, Form: form}
		if i == 0 {
			out.First = append(out.First, row)
			continue
		}
		out.Extra = append(out.Extra, row)
		for _, name := range []string{"route", "document_number", "location", "label", "file_name", "size", "sha256", "note"} {
			if strings.TrimSpace(form.At("ref_"+name, i)) != "" {
				out.ExtraOpen = true
			}
		}
	}
	return out
}

// --- Case detail: what to do next --------------------------------------

type nextAction struct {
	Text  string
	URL   string
	Label string
}

// buildNextAction says, in one line near the title, what this viewer
// most likely came to do. It only points at screens and anchors the
// page already offers this viewer; it grants nothing.
func buildNextAction(d caseDetailData) *nextAction {
	c := d.Case
	switch {
	case c.IsArchived():
		return &nextAction{Text: "アーカイブ済みで読み取り専用です。検索と書き出しはできます。"}
	case c.Status == model.CaseCancelled && c.Kind == model.CaseKindExternalOutgoing:
		return &nextAction{Text: "中止・無効の旧記録です。再開も複写もできません。"}
	case c.Status == model.CaseCancelled:
		return &nextAction{Text: "中止・無効の案件です。再開はできません。必要なら複写または次回分から新しい案件を作ってください。"}
	case d.MyRecipient != nil && d.CanWork && submissionEditable(c, *d.MyRecipient, false) &&
		(!d.CanManageCase || d.MyRecipient.Status != model.RecipientAnswered):
		label, text := "提出を記録する", "実際の既存経路で提出してから、その参照を記録してください。"
		if c.IsForm() {
			label, text = "回答を入力する", "自部署の回答を入力できます。"
		}
		if d.MyRecipient.Status == model.RecipientAnswered {
			text = "提出済みです。確認が始まるまでは新しい版で訂正できます。"
		}
		if d.MyRecipient.Status == model.RecipientReturned {
			text = "差し戻されています。理由を見て、直した版を出してください。"
		}
		return &nextAction{Text: text, URL: fmt.Sprintf("/cases/%d/recipients/%d/answer", c.ID, d.MyRecipient.ID), Label: label}
	case d.CanManageCase && c.Status == model.CaseDraft:
		return &nextAction{Text: "まだ下書きです。内容と担当先を確認してから発出してください。発出は右側のステータス変更から行います。",
			URL: fmt.Sprintf("/cases/%d/edit", c.ID), Label: "内容を確認・編集する"}
	case d.CanManageCase && c.IsOpenForWork():
		var waiting, review int
		for _, rec := range d.Recipients {
			switch rec.Status {
			case model.RecipientSent, model.RecipientDrafting, model.RecipientReturned:
				waiting++
			case model.RecipientAnswered, model.RecipientReviewing:
				review++
			}
		}
		switch {
		case review > 0 && waiting > 0:
			return &nextAction{Text: fmt.Sprintf("確認する担当先が%d件、まだ提出されていない担当先が%d件あります。連絡は既存のメール・チャットで行い、催促はここに記録します。", review, waiting), URL: "#recipients", Label: "担当先ごとの状況へ"}
		case review > 0:
			return &nextAction{Text: fmt.Sprintf("そろった分を確認してください（%d件）。", review), URL: "#recipients", Label: "担当先ごとの状況へ"}
		case waiting > 0:
			return &nextAction{Text: fmt.Sprintf("まだ提出されていない担当先が%d件あります。連絡は既存のメール・チャットで行い、催促はここに記録します。", waiting), URL: "#recipients", Label: "担当先ごとの状況へ"}
		default:
			return &nextAction{Text: "担当先はすべて決着しています。集計を見て、締切や最終提出の記録へ進めます。",
				URL: fmt.Sprintf("/cases/%d/aggregate", c.ID), Label: "集計・提出物一覧を見る"}
		}
	case c.IsTerminal():
		return &nextAction{Text: "終了した案件です。提出物と履歴はそのまま残ります。"}
	}
	return nil
}

func (srv *Server) helpPage(w http.ResponseWriter, r *http.Request) {
	srv.render(w, r, "help.html", "使い方", nil)
}

// offeredCaseStatuses is what the status select offers: the current
// status (selected) and the moves that make sense from it, never
// 中止・無効 — that has its own confirmed form — and never a move
// the handler would refuse, like an issued case back to draft. The
// handler still checks everything; this only stops the screen from
// inviting a refusal.
func offeredCaseStatuses(c model.Case) []statusOption {
	var values []string
	if c.Direction == model.DirectionOutgoing {
		switch c.Status {
		case model.CaseDraft:
			values = []string{model.CaseDraft, model.CaseSent}
		case model.CaseClosed:
			values = []string{model.CaseClosed, model.CaseSent}
		default:
			values = []string{model.CaseSent, model.CaseClosed}
		}
	} else {
		switch c.Status {
		case model.CaseAnswered:
			values = []string{model.CaseAnswered, model.CaseInProgress, model.CaseInReview}
		default:
			values = []string{model.CaseNotStarted, model.CaseInProgress, model.CaseInReview, model.CaseAnswered}
		}
	}
	out := make([]statusOption, len(values))
	for i, v := range values {
		out[i] = statusOption{Value: v, Label: model.CaseStatusLabel(c.Direction, v)}
	}
	return out
}
