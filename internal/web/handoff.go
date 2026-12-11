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
	Reminder string
	Missing  int
	CaseURL  string
	// SuppressedMixedLegacy is set when a current-origin case
	// still has an external assignee row from migrated mixed
	// legacy data. No copy-ready text (and therefore no internal
	// case or submission URL) is generated for such a case.
	SuppressedMixedLegacy bool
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

// handoffActionable reports whether a text may still ask anyone
// to act: open for work, or a draft whose text is being prepared.
// Terminal and archived cases ask nothing.
func handoffActionable(c model.Case) bool {
	return !c.IsArchived() && (c.IsOpenForWork() || c.Status == model.CaseDraft)
}

// submitLinkLines is the block both texts lead with while work is
// still possible (a draft included: its text says not to send it
// until issuance, and the same link works once issued). The one
// shared link resolves each reader to their own unit's screen
// after login (submit_link.go), so no unit's row URL — and nothing
// private — rides in a text pasted to everyone. It is the case URL
// plus /submit, so it inherits caseURL's safety whole: the
// operator's -public-url when configured, else the request's own
// scheme and host, never a forwarded header, and a relative path
// when the host does not parse back to itself. A terminal or
// archived case gets no link: nothing is being asked of anyone.
func submitLinkLines(c model.Case, caseURL string) []string {
	if !handoffActionable(c) {
		return nil
	}
	submit := caseURL + "/submit"
	switch {
	case c.IsForm():
		return []string{
			"■回答入力はこちら",
			submit,
			"ログインすると、自部署の入力画面が直接開きます。",
			"",
		}
	case c.AllowsFileUpload():
		return []string{
			"■提出・提出記録はこちら",
			submit,
			"既存の経路で提出した分は、提出後に開いて記録してください。経路がない分は、この画面へ置いてください。ログインすると、自部署の画面が直接開きます。",
			"",
		}
	default:
		return []string{
			"■提出記録はこちら",
			submit,
			"先に既存の経路で提出し、その後に開いて記録してください。ログインすると、自部署の記録画面が直接開きます。",
			"",
		}
	}
}

// handoffHead is the block both texts share: the direct submission
// link first, then what the case is, when it is due, and the case
// page for the templates and details.
func handoffHead(c model.Case, caseURL string) []string {
	deadlineLabel := "回答期限"
	if c.Kind == model.CaseKindExternalIncoming {
		deadlineLabel = "外部への提出期限"
	}
	lines := submitLinkLines(c, caseURL)
	lines = append(lines,
		fmt.Sprintf("UID：%s（%s／%s）", c.UID(), model.CaseKindLabel(c.Kind), c.ResponseMethodLabel()),
	)
	if c.Kind == model.CaseKindExternalIncoming && c.SenderOrgName != "" {
		lines = append(lines, "発出元："+c.SenderOrgName)
	}
	if c.InternalDeadline != "" {
		lines = append(lines, "内部期限："+c.InternalDeadlineText())
	}
	lines = append(lines,
		deadlineLabel+"："+deadlineOrUnset(c.DeadlineText()),
		"案件ページ："+caseURL+"（様式・原本・詳細はこちら）",
	)
	return lines
}

// handoffSubject is the labelled subject line both texts open
// with: the mail/chat subject internal staff keep on replies, so a
// pasted reply subject finds the case in the quick-record entry.
func handoffSubject(c model.Case, marker string) []string {
	return []string{
		"件名：" + model.CaseSubjectLine(c, marker),
		"※返信・提出の連絡では、この件名をそのまま使ってください。",
	}
}

// hasExternalAssignee reports whether any assignee row belongs
// to an external organization. New current cases cannot have
// one, but migration can preserve such rows on a mixed legacy
// case whose stored kind became an internal or external origin.
// Contact-text safety therefore follows the rows actually on
// the case, not the kind alone. An unknown kind is treated as
// unsafe too: generated text is a convenience, not worth
// risking an internal URL on data we cannot classify.
func hasExternalAssignee(recipients []model.Recipient) bool {
	for _, rec := range recipients {
		if rec.OrgKind != model.OrgKindInternal {
			return true
		}
	}
	return false
}

// buildHandoffTexts renders the announcement and reminder for one
// current case whose assignees are all internal units, so both
// texts are addressed to internal staff and may carry the case
// URL. A legacy external-outgoing record gets no text at all. A
// migrated mixed legacy case also gets none whenever any external
// assignee row remains, whatever its stored origin or that row's
// status: one shared text could otherwise be pasted to an outside
// counterparty with the internal case/submission URL in it. The
// data and in-app finishing paths stay; contact uses the existing
// mail/document routes, unassisted.
func buildHandoffTexts(c model.Case, recipients []model.Recipient, caseURL string) handoffTexts {
	if c.Kind == model.CaseKindExternalOutgoing {
		return handoffTexts{}
	}
	if hasExternalAssignee(recipients) {
		return handoffTexts{SuppressedMixedLegacy: true}
	}
	out := handoffTexts{CaseURL: caseURL}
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
	if c.Kind == model.CaseKindExternalIncoming {
		by := "期限"
		if c.InternalDeadline != "" {
			by = "内部期限"
		}
		intro := "外部から届いた照会（起点：外部）をShokaiに登録しました。"
		if handoffActionable(c) {
			intro += "担当先の組織内部署のみなさんは、" + by + "までに対応してください。"
		}
		a = append(a, intro+"外部への最終提出は取りまとめ部署が既存の経路で行います。")
	} else {
		intro := "組織内で始まる照会（起点：組織内）をShokaiに登録しました。"
		if handoffActionable(c) {
			intro += "担当先の組織内部署のみなさんは、期限までに対応してください。"
		}
		a = append(a, intro)
	}
	a = append(a, handoffHead(c, caseURL)...)
	if handoffActionable(c) {
		if c.IsForm() {
			a = append(a, "回答は上のリンクの画面入力でお願いします。")
		} else {
			a = append(a, fileHandoffInstruction(c))
		}
	}
	if desc := strings.TrimSpace(c.Description); desc != "" {
		a = append(a, "", "依頼内容：", desc)
	}
	out.Announcement = strings.Join(a, "\n")

	if len(missing) == 0 {
		return out
	}
	r := handoffSubject(c, "催促")
	r = append(r, "次の照会がまだそろっていません。担当先の組織内部署のみなさんは、期限までに対応してください。")
	r = append(r, handoffHead(c, caseURL)...)
	if !c.IsForm() {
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
		return "様式・原本の参照は案件ページにあります。この案件はアップロード例外です。既存経路で提出した分は上のリンクから経路と、文書・受付番号または保存先のどちらかを記録し（ファイル名・ハッシュは任意）、経路がない分だけ実体をその画面へ置いてください。"
	}
	return "様式・原本の参照は案件ページにあります。記入したファイルは決裁・承認システム、メール、共有フォルダ、国・相手先システムなど実際の既存経路で提出し、その後、上の提出記録リンクから記録してください。最低限は経路と、文書・受付番号または保存先のどちらかだけです。ファイル名・サイズ・ハッシュは任意で、ファイルを選べばブラウザが計算します。Shokaiは提出ファイルの実体を受け取りません。"
}
