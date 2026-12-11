package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"shokai/internal/model"
)

// Copy-ready handoff texts. Shokai sends nothing: the consolidating
// unit copies a plain-text announcement (or a reminder listing who
// is still missing) into whatever the organization already uses —
// mail, Teams, Slack, LoGoチャット. That keeps the ledger the one
// place status lives, without Shokai growing a mail or chat
// integration.
//
// Privacy rule: the texts are built from the case's own public
// fields (title, UID, kind, response method, deadlines, request
// text) and, for the reminder, missing recipients' organization
// names and statuses only. Submitted filenames, external references,
// notes and hashes are never inputs here, so they cannot leak into
// a pasted message. The section is shown only to case managers
// (CanManageCase: the consolidating unit's staff/admin).

type handoffTexts struct {
	Announcement string
	// Reminder is "" when nobody is remindable; the template then
	// says so instead of offering an empty text.
	Reminder   string
	Missing    int
	CaseURL    string
	ExternalOK bool // false for external_outgoing: the text is an internal record note
}

// caseURL is the URL copied into announcement and reminder texts:
// the operator's -public-url when one is configured (the address
// colleagues actually open, whatever proxy or Host this request
// arrived with), else the request-derived URL below.
func (srv *Server) caseURL(r *http.Request, caseID int64) string {
	if srv.deployment.PublicURL != "" {
		return fmt.Sprintf("%s/cases/%d", srv.deployment.PublicURL, caseID)
	}
	return caseAbsoluteURL(r, caseID)
}

// caseAbsoluteURL builds the case page URL from the request as this
// server actually received it: the scheme from r.TLS and the host
// from r.Host. X-Forwarded-* is deliberately not consulted — the
// rest of the app does not trust proxy headers either (Secure
// cookies come from the connection or the operator's flags),
// and a spoofed forwarded host would put someone else's address into a text the user pastes to
// colleagues. Behind a TLS-terminating proxy the copied URL may
// therefore say http; that is what -public-url is for. A host
// that does not parse back to itself (spaces, credentials, path or
// control characters) falls back to the relative path.
func caseAbsoluteURL(r *http.Request, caseID int64) string {
	relative := fmt.Sprintf("/cases/%d", caseID)
	host := r.Host
	if host == "" || strings.ContainsAny(host, " \t\r\n/@\\?#") {
		return relative
	}
	u, err := url.Parse("//" + host)
	if err != nil || u.Host != host || u.Hostname() == "" || u.User != nil {
		return relative
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + host + relative
}

func deadlineOrUnset(s string) string {
	if s == "" {
		return "（未設定）"
	}
	return s
}

// handoffHead is the block both texts share: what the case is, when
// it is due, and where it lives.
func handoffHead(c model.Case, caseURL string) []string {
	deadlineLabel := "回答期限"
	if c.Kind == model.CaseKindExternalIncoming {
		deadlineLabel = "外部への提出期限"
	}
	lines := []string{
		fmt.Sprintf("UID：%s（%s／%s）", c.UID(), model.CaseKindLabel(c.Kind), c.ResponseMethodLabel()),
	}
	if c.Kind == model.CaseKindExternalIncoming && c.SenderOrgName != "" {
		lines = append(lines, "発出元："+c.SenderOrgName)
	}
	if c.InternalDeadline != "" {
		lines = append(lines, "内部期限："+c.InternalDeadlineText())
	}
	lines = append(lines,
		deadlineLabel+"："+deadlineOrUnset(c.DeadlineText()),
		"案件ページ："+caseURL,
	)
	return lines
}

// handoffSubject is the labelled subject line both texts open
// with. Inside the organization it is simply the mail/chat subject
// to keep on replies, so a pasted reply subject finds the case in
// the quick-record entry. For external_outgoing the line is split
// deliberately: the subject alone — code and title, no URL — may
// travel in the real external mail, while everything under it,
// case page URL included, is the internal record note and says so.
func handoffSubject(c model.Case, marker string) []string {
	subject := model.CaseSubjectLine(c, marker)
	if c.Kind == model.CaseKindExternalOutgoing {
		return []string{
			"外部メールに使える件名（この1行だけ）：" + subject,
			"※以下の本文は組織内向けの記録共有です。案件ページのURLを外部へ送らないでください。返信がこの件名のままなら、件名をクイック記録に貼って代理記録できます。",
		}
	}
	return []string{
		"件名：" + subject,
		"※返信・提出の連絡では、この件名をそのまま使ってください。",
	}
}

// buildHandoffTexts renders the announcement and reminder for one
// case. External organizations never log in, so the
// external_outgoing texts are internal record notes (what was sent
// out, who has not come back) rather than a message implying the
// counterparty should open Shokai; the case URL in them is for
// colleagues, and the template warns against pasting it outside.
func buildHandoffTexts(c model.Case, recipients []model.Recipient, caseURL string) handoffTexts {
	out := handoffTexts{CaseURL: caseURL, ExternalOK: c.Kind != model.CaseKindExternalOutgoing}
	var missing []model.Recipient
	for _, rec := range recipients {
		// 該当なし・対象外 are not remindable, and a terminal case
		// chases nobody: its open rows are the record of how it ended.
		if c.IsOpenForWork() && remindableStatus(rec.Status) {
			missing = append(missing, rec)
		}
	}
	out.Missing = len(missing)

	var a []string
	if c.Status == model.CaseDraft {
		a = append(a, "※この案件はまだ下書きです。発出してから連絡してください。")
	}
	if c.Status == model.CaseCancelled {
		a = append(a, "※この案件は中止・無効です。提出は不要です。")
	}
	a = append(a, handoffSubject(c, "")...)
	switch c.Kind {
	case model.CaseKindExternalOutgoing:
		a = append(a, "外部への発照会をShokaiに記録しました。",
			"外部組織はShokaiにログインしません。送付と催促はメール・電話などで行い、返ってきた回答は担当者が代理記録します。")
	case model.CaseKindExternalIncoming:
		by := "期限"
		if c.InternalDeadline != "" {
			by = "内部期限"
		}
		a = append(a, "外部からの受照会をShokaiに登録しました。担当先のみなさんは、"+by+"までに提出し、案件ページに記録してください。")
	default:
		a = append(a, "Shokaiに照会を登録しました。担当先のみなさんは、期限までに提出し、案件ページに記録してください。")
	}
	a = append(a, handoffHead(c, caseURL)...)
	if c.IsForm() {
		a = append(a, "回答は案件ページの画面入力でお願いします。")
	} else if c.Kind != model.CaseKindExternalOutgoing {
		a = append(a, fileHandoffInstruction(c))
	}
	if desc := strings.TrimSpace(c.Description); desc != "" {
		a = append(a, "", "依頼内容：", desc)
	}
	out.Announcement = strings.Join(a, "\n")

	if len(missing) == 0 {
		return out
	}
	r := handoffSubject(c, "催促")
	if c.Kind == model.CaseKindExternalOutgoing {
		r = append(r, "外部への発照会で、まだ回答が返っていない相手先です。",
			"外部組織はShokaiにログインしません。メール・電話などで催促し、結果を案件ページに記録してください。")
	} else {
		r = append(r, "次の照会がまだそろっていません。担当先のみなさんは、期限までに提出し、案件ページに記録してください。")
	}
	r = append(r, handoffHead(c, caseURL)...)
	if !c.IsForm() && c.Kind != model.CaseKindExternalOutgoing {
		r = append(r, fileHandoffInstruction(c))
	}
	r = append(r, "", "未提出・対応中：")
	for _, rec := range missing {
		line := fmt.Sprintf("- %s（%s）", rec.OrgName, model.RecipientStatusLabel(rec.Status))
		if rec.DeadlineOverride != "" {
			line += " 例外期限：" + c.RecipientDeadline(rec)
		}
		r = append(r, line)
	}
	out.Reminder = strings.Join(r, "\n")
	return out
}

func fileHandoffInstruction(c model.Case) string {
	if c.AllowsFileUpload() {
		return "様式・原本の参照は案件ページにあります。この案件はアップロード例外です。既存経路で提出した分は文書・受付番号または保存先とハッシュを記録し、経路がない分だけ実体をShokaiへ置いてください。"
	}
	return "様式・原本の参照は案件ページにあります。記入したファイルは決裁・承認システム、メール、共有フォルダ、国・相手先システムなど実際の既存経路で提出し、その後、経路・文書・受付番号または保存先・ファイル名・ハッシュを案件ページに記録してください。Shokaiは提出ファイルの実体を受け取りません。"
}
