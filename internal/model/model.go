// Package model defines the core data types of Shokai.
//
// Shokai models inquiry work （照会） as "cases". Phase 1 has one
// case concept, internal consolidation: only our own staff log in,
// new assignees are always internal units, and cases differ only by
// origin — internal, or external (registered by the consolidating
// unit, worked by internal units, with the final submission over
// an existing route recorded here). Every internal unit a case is
// assigned to gets a case_recipients row that tracks that unit's
// answer status independently. The stored external_outgoing kind
// survives only so cases created before this correction stay
// readable and finishable; no new such case can be created.
// Migration may also preserve an external row on a current-origin
// case, so contact-text safety must inspect rows, not kind alone.
package model

import (
	"fmt"
	"strings"
	"time"
)

// Direction remains the workflow/status axis. Kind records the
// origin (plus the legacy external-outgoing shape): keeping both
// avoids rebuilding every status and periodic-edition path, and
// keeping the stored values avoids a needless migration.
const (
	DirectionOutgoing = "outgoing"
	DirectionIncoming = "incoming"

	CaseKindInternal         = "internal"          // 起点：組織内
	CaseKindExternalIncoming = "external_incoming" // 起点：外部
	CaseKindExternalOutgoing = "external_outgoing" // 旧・外部への発照会（記録）。既存案件のみ

	OrgKindInternal = "internal"
	OrgKindExternal = "external"

	ResponseFile = "file" // 既存様式のファイル（参照記録が標準、実体は例外）
	ResponseForm = "form" // 画面入力（定型・自動集計向け）

	// Periodic cadences. "" is a one-off case. The UID deliberately
	// does not encode the cadence: SHK-P42-000123 says "an edition
	// of series 42" whatever the rhythm, and a series whose cadence
	// is corrected keeps its identifiers.
	CadenceMonthly   = "monthly"   // 月次
	CadenceQuarterly = "quarterly" // 四半期
	CadenceAnnual    = "annual"    // 年次
)

func CadenceLabel(cadence string) string {
	switch cadence {
	case CadenceMonthly:
		return "月次"
	case CadenceQuarterly:
		return "四半期"
	case CadenceAnnual:
		return "年次"
	}
	return ""
}

// ValidCadence reports whether cadence is one-off or a known rhythm.
func ValidCadence(cadence string) bool {
	return cadence == "" || cadence == CadenceMonthly || cadence == CadenceQuarterly || cadence == CadenceAnnual
}

func CaseKindLabel(kind string) string {
	switch kind {
	case CaseKindInternal:
		return "起点：組織内"
	case CaseKindExternalIncoming:
		return "起点：外部"
	case CaseKindExternalOutgoing:
		return "旧・外部への発照会（記録）"
	}
	return kind
}

func DirectionForKind(kind string) string {
	if kind == CaseKindExternalIncoming {
		return DirectionIncoming
	}
	return DirectionOutgoing
}

// Case statuses. Outgoing and incoming cases use different workflows,
// so the status set depends on Direction.
const (
	// Outgoing case statuses.
	CaseDraft  = "draft"  // 下書き
	CaseSent   = "sent"   // 発出済
	CaseClosed = "closed" // 締切・完了

	// Incoming case statuses.
	CaseNotStarted = "not_started" // 未着手
	CaseInProgress = "in_progress" // 作成中
	CaseInReview   = "in_review"   // 承認手続き中
	CaseAnswered   = "answered"    // 回答済

	// Either direction. 中止・無効 is terminal and is never reopened:
	// a revived inquiry is a new case (duplicate / next edition), so
	// the cancelled record, its reason and whatever had already been
	// submitted stay exactly as they were.
	CaseCancelled = "cancelled" // 中止・無効
)

// Recipient (per-organization) answer statuses.
const (
	RecipientNotSent   = "not_sent"  // 未送付
	RecipientSent      = "sent"      // 送付済（未回答）
	RecipientDrafting  = "drafting"  // 作成中（下書きあり・未提出）
	RecipientAnswered  = "answered"  // 回答済
	RecipientReviewing = "reviewing" // 確認中
	RecipientReturned  = "returned"  // 差し戻し
	RecipientDone      = "done"      // 完了
	// Exceptions, recorded as what they are instead of being forced
	// into 完了 or left looking like missing work. Both require a
	// reason, neither is a submission, and neither is chased.
	// 該当なし is the submitting side's declaration that it has
	// nothing to report; 対象外 is the consolidating unit's decision
	// that the row should not have been asked (the only exit for a
	// recipient with history — rows are never silently removed).
	RecipientNotApplicable = "not_applicable" // 該当なし
	RecipientExcluded      = "excluded"       // 対象外
)

// RecipientIsException reports whether a row is 該当なし or 対象外:
// out of the collection and out of the progress denominator, but
// always shown as itself, never as a completed submission.
func RecipientIsException(status string) bool {
	return status == RecipientNotApplicable || status == RecipientExcluded
}

// RecipientIsResolved reports whether a row needs nothing more:
// 完了, 該当なし or 対象外. A case closed with any other row needs a
// stated reason.
func RecipientIsResolved(status string) bool {
	return status == RecipientDone || RecipientIsException(status)
}

// Question types （調査項目， Q-01). The stored answer of a
// select_multi question joins the chosen options with newlines —
// the same separator the Options definition uses. An amount answer
// is stored as a plain integer string (commas accepted on input
// are normalized away on save); a date answer is "YYYY-MM-DD".
const (
	QuestionText        = "text"         // 短文
	QuestionNumber      = "number"       // 数値
	QuestionAmount      = "amount"       // 金額
	QuestionSelect      = "select"       // 単一選択
	QuestionSelectMulti = "select_multi" // 複数選択
	QuestionDate        = "date"         // 日付
	QuestionFree        = "free"         // 自由記述（長文）
)

// Organization is either an internal unit （部門・課・チーム・支店・拠点など） or an
// external counterparty record. Only internal units hold accounts.
type Organization struct {
	ID        int64
	Name      string
	Code      string
	Kind      string
	ParentID  int64
	SortOrder int
	Active    bool
	Path      string // e.g. 環境部／環境政策課／企画係
	CreatedAt time.Time

	// One recorded contact set (migration 0017), external
	// counterparties only. A record, never an account: nobody logs
	// in with it and Shokai sends nothing to the address.
	ContactName       string // 担当者名
	ContactDepartment string // 担当部署
	ContactEmail      string
	ContactPhone      string

	// Restructuring (migration 0020). SuccessorOrgID is the active
	// internal unit an administrator named when this internal unit
	// was deactivated; 0 = none named. It is a pointer for formal
	// transfer and next-edition suggestions only — never inherited
	// case visibility, and never a rewrite of closed history.
	SuccessorOrgID int64
	SuccessorName  string // joined current path of the successor
	ActivatedAt    time.Time
	DeactivatedAt  time.Time
}

// OrganizationNameHistory is one former name of an organization
// (migration 0020), internal or external. Rows, not a display
// string, so search can join old_name / old_path directly.
type OrganizationNameHistory struct {
	ID            int64
	OrgID         int64
	OldName       string
	OldPath       string // hierarchy as it read at the rename
	NewName       string
	ChangedBy     int64 // 0 = system / unknown caller
	ChangedByName string
	ChangedAt     time.Time
}

func (o Organization) DisplayName() string {
	if o.Path != "" {
		return o.Path
	}
	return o.Name
}

// User roles (architecture doc §3.2). Role is stored on the user row
// and enforced on mutating routes; see internal/web/auth.go.
const (
	RoleAdmin  = "admin"  // 管理者
	RoleStaff  = "staff"  // 利用者
	RoleViewer = "viewer" // 閲覧者
	// Legacy stored values; EffectiveRole maps all of them to staff.
	RoleSender    = "sender"
	RoleResponder = "responder"
)

// EffectiveRole collapses the old global sender/responder split.
// Internally the same person sends one inquiry and answers another;
// authority comes from their relationship to each case.
func EffectiveRole(role string) string {
	switch role {
	case RoleStaff, RoleSender, RoleResponder, "member":
		return RoleStaff
	}
	return role
}

func RoleLabel(role string) string {
	switch EffectiveRole(role) {
	case RoleAdmin:
		return "管理者"
	case RoleStaff:
		return "利用者"
	case RoleViewer:
		return "閲覧者"
	}
	return role
}

// User belongs to exactly one Organization.
type User struct {
	ID        int64
	OrgID     int64
	Name      string
	Email     string // doubles as the login ID
	Role      string // one of the Role* constants
	CreatedAt time.Time

	// Authentication fields. These are populated only by the
	// auth-specific store queries (GetUserByLoginID); the plain
	// ListUsers/GetUser queries deliberately do not select the
	// password hash.
	PasswordHash       string
	MustChangePassword bool
	Disabled           bool
	// LastLoginAt is the last successful real login (migration
	// 0017); zero means never recorded — a new account, or one
	// that has not logged in since the column existed.
	LastLoginAt time.Time
	// InitialPasswordExpiresAt is when an issued (initial or
	// reissued) password stops working (migration 0028). Zero
	// means no expiry is recorded: either the person has chosen
	// their own password, or the initial password is a legacy one
	// issued before expiries existed — see InitialPasswordExpiredAt.
	InitialPasswordExpiresAt time.Time
}

// InitialPasswordExpiredAt reports whether the account's issued
// password is past its expiry at now (the expiry instant itself is
// already expired). Only a must-change account can be expired: a
// password the person chose themselves never expires here, whatever
// a stale column says. A must-change account with no recorded expiry
// is a legacy one from before migration 0028 and is never expired
// either — upgrading must not suddenly lock anyone out; an
// administrator who wants a deadline on it reissues the password,
// and the reissue carries one.
func (u User) InitialPasswordExpiredAt(now time.Time) bool {
	return u.MustChangePassword && !u.InitialPasswordExpiresAt.IsZero() &&
		!now.Before(u.InitialPasswordExpiresAt)
}

// Session is a server-side login session (architecture doc §3.3).
// The browser holds only the opaque ID in a cookie.
type Session struct {
	ID         string // base64url of 256 random bits
	UserID     int64
	CSRFToken  string
	CreatedAt  time.Time
	LastSeenAt time.Time
}

// Case is one inquiry （案件）.
type Case struct {
	ID               int64
	Direction        string
	Kind             string
	OwnerOrgID       int64 // consolidating internal unit
	Title            string
	Description      string
	SenderOrgID      int64
	OwnerUserID      int64  // 担当者； 0 = unassigned
	Deadline         string // external/answer deadline "2006-01-02" or ""
	InternalDeadline string // earlier internal collection deadline, if any
	// Deadline times (0022), "15:04" or "" = no time stated. Kept
	// beside the dates so cadence anchors and date comparisons
	// never have to parse them out of a timestamp.
	DeadlineTime         string
	InternalDeadlineTime string
	// LinksAllowed is the retired 0022 link choice, retained in the
	// database and exports for compatibility. FileHandoff (0024)
	// decides policy now.
	LinksAllowed bool
	// FileHandoff is reference (ordinary) or upload (explicit
	// exception); see file_reference.go.
	FileHandoff    string
	ResponseMethod string // ResponseFile (standard) or ResponseForm
	Status         string
	CreatedAt      time.Time
	UpdatedAt      time.Time

	// C-02 fields (migration 0010).
	Basis          string // 根拠・参考（任意。規程・契約・依頼文書・法令など）
	DocNumber      string // 文書・依頼番号（任意）
	SentDate       string // 発出日 "2006-01-02" or "" (not issued / unknown yet)
	ApproverUserID int64  // 承認者（記録のみ）； 0 = unassigned. A named reference
	// only: approval itself stays in the organization's existing
	// systems; Shokai holds no approval route, and the status
	// 承認手続き中 merely records that it is under way.

	// Periodic editions (migrations 0012, 0015). 0 = unlinked.
	// Cadence is "" for a one-off case; IsPeriodic is kept in sync
	// with it. The anchor days stop a clamped month-end deadline
	// (Jan 31 -> Feb 28) from drifting (the next edition is Mar 31).
	PreviousCaseID            int64
	SeriesID                  int64
	IsPeriodic                bool
	Cadence                   string
	DeadlineAnchorDay         int
	InternalDeadlineAnchorDay int

	// The reason recorded with the current status (migration 0016):
	// why the case was 中止・無効, or closed / submitted with rows
	// still unresolved. "" when the current status needed none. The
	// audit log keeps every earlier reason.
	StatusReason    string
	StatusSetBy     int64
	StatusSetByName string
	StatusSetAt     time.Time

	// Retention / hold / archive (migration 0026). One explicit
	// review date ("" = none stated, never inferred from a policy),
	// at most one active hold, and archive beside the workflow
	// status. HoldReason is consolidating-unit information: read
	// paths that serve other units must not print it (web layer).
	RetentionReviewDate string // "2006-01-02" or ""
	HoldKind            string // "", HoldLegal or HoldAdministrative
	HoldReason          string
	HoldPlacedBy        int64
	HoldPlacedByName    string
	HoldPlacedAt        time.Time
	ArchivedAt          time.Time // zero = not archived
	ArchivedBy          int64
	ArchivedByName      string

	// Joined / computed fields, filled by store queries.
	SenderOrgName  string
	SenderOrgKind  string
	OwnerOrgName   string
	OwnerName      string
	ApproverName   string
	RecipientTotal int
	// RecipientDone is the progress-bar numerator: answered +
	// reviewing + done, i.e. everyone who has submitted and has
	// not been sent back. Reviewing must be in it — otherwise a
	// submission the consolidating unit starts checking would
	// make the bar move backwards. A return does move it back,
	// deliberately: that recipient has to submit again.
	RecipientDone int

	// Progress buckets (filled by the same store query as the two
	// counts above, so every case list can show the breakdown).
	// Not-sent rows of a draft count as unsubmitted: the buckets
	// always add up to RecipientTotal. 該当なし and 対象外 have their
	// own buckets — folding them into 完了 would make the ledger lie
	// about who submitted, and leaving them in 未提出 would keep
	// chasing people who owe nothing.
	ProgressUnsubmitted   int // not_sent + sent + drafting （未提出）
	ProgressSubmitted     int // answered （提出済み）
	ProgressReviewing     int // reviewing （確認中）
	ProgressReturned      int // returned （差し戻し）
	ProgressCompleted     int // done （完了）
	ProgressNotApplicable int // not_applicable （該当なし）
	ProgressExcluded      int // excluded （対象外）
}

// ApplicableRecipients is the progress denominator: everyone asked
// minus 該当なし and 対象外, who owe no submission. RecipientDone
// stays the submitted-or-completed numerator, so an exception
// is never counted as a submission on either side of the fraction.
func (c Case) ApplicableRecipients() int {
	n := c.RecipientTotal - c.ProgressNotApplicable - c.ProgressExcluded
	if n < 0 {
		return 0
	}
	return n
}

// Hold kinds (0026). A hold blocks archiving and the server
// purge-hidden command for that case; it does not freeze ordinary
// work on an open case.
const (
	HoldLegal          = "legal"          // 法務ホールド
	HoldAdministrative = "administrative" // 事務ホールド
)

func HoldKindLabel(kind string) string {
	switch kind {
	case HoldLegal:
		return "法務ホールド"
	case HoldAdministrative:
		return "事務ホールド"
	}
	return ""
}

func (c Case) IsArchived() bool  { return !c.ArchivedAt.IsZero() }
func (c Case) HasHold() bool     { return c.HoldKind != "" }
func (c Case) HoldLabel() string { return HoldKindLabel(c.HoldKind) }

// IsTerminal reports whether the case has no work left in it:
// 締切・完了, 提出済 (incoming) or 中止・無効.
func (c Case) IsTerminal() bool {
	return c.Status == CaseClosed || c.Status == CaseAnswered || c.Status == CaseCancelled
}

// IsOpenForWork reports whether recipient work may still happen:
// issued (not a draft) and not terminal.
func (c Case) IsOpenForWork() bool {
	return !c.IsArchived() && c.Status != CaseDraft && !c.IsTerminal()
}

// ProgressBreakdown is the compact one-line breakdown shown next
// to the progress bar, e.g. "未提出2・提出済み1・確認中1・差し戻し1・完了1".
// Zero buckets are omitted; a case with no recipients (or one built
// by hand without the counts) returns "".
func (c Case) ProgressBreakdown() string {
	parts := []struct {
		label string
		n     int
	}{
		{"未提出", c.ProgressUnsubmitted},
		{"提出済み", c.ProgressSubmitted},
		{"確認中", c.ProgressReviewing},
		{"差し戻し", c.ProgressReturned},
		{"完了", c.ProgressCompleted},
		{"該当なし", c.ProgressNotApplicable},
		{"対象外", c.ProgressExcluded},
	}
	var out []string
	for _, p := range parts {
		if p.n > 0 {
			out = append(out, fmt.Sprintf("%s%d", p.label, p.n))
		}
	}
	return strings.Join(out, "・")
}

// IsPeriodicCase reports whether the case is periodic for display
// purposes: given a cadence, or structurally linked into an
// edition series even if the flag was later turned off.
func (c Case) KindLabel() string { return CaseKindLabel(c.Kind) }

func ResponseMethodLabel(m string) string {
	if m == ResponseForm {
		return "画面入力"
	}
	return "ファイル提出"
}
func (c Case) ResponseMethodLabel() string { return ResponseMethodLabel(c.ResponseMethod) }
func (c Case) IsForm() bool                { return c.ResponseMethod == ResponseForm }
func (c Case) FileHandoffLabel() string    { return FileHandoffLabel(c.FileHandoff) }
func (c Case) AllowsFileUpload() bool      { return c.FileHandoff == FileHandoffUpload }

// EffectiveDeadline is the date internal work should be chased by.
func (c Case) EffectiveDeadline() string {
	if c.Kind == CaseKindExternalIncoming && c.InternalDeadline != "" {
		return c.InternalDeadline
	}
	return c.Deadline
}

// DeadlineText renders a date with its stated time, if any.
func DeadlineText(date, clock string) string {
	if date == "" {
		return ""
	}
	if clock == "" {
		return date
	}
	return date + " " + clock
}

func (c Case) DeadlineText() string { return DeadlineText(c.Deadline, c.DeadlineTime) }
func (c Case) InternalDeadlineText() string {
	return DeadlineText(c.InternalDeadline, c.InternalDeadlineTime)
}

// EffectiveDeadlineText is EffectiveDeadline with its time.
func (c Case) EffectiveDeadlineText() string {
	if c.Kind == CaseKindExternalIncoming && c.InternalDeadline != "" {
		return c.InternalDeadlineText()
	}
	return c.DeadlineText()
}

// RecipientDeadline is the date/time one row is chased by: its
// exception deadline when one was recorded, else the case's
// effective deadline.
func (c Case) RecipientDeadline(r Recipient) string {
	if r.DeadlineOverride != "" {
		return DeadlineText(r.DeadlineOverride, r.DeadlineOverrideTime)
	}
	return c.EffectiveDeadlineText()
}

func (c Case) IsPeriodicCase() bool {
	return c.Cadence != "" || c.IsPeriodic || c.SeriesID != 0 || c.PreviousCaseID != 0
}

// EffectiveCadence is the rhythm next-edition and dashboard logic
// should use: the stored cadence, or annual for a periodic case
// that somehow has none (the pre-0015 model was annual only).
func (c Case) EffectiveCadence() string {
	if c.Cadence != "" {
		return c.Cadence
	}
	if c.IsPeriodicCase() {
		return CadenceAnnual
	}
	return ""
}

func (c Case) CadenceLabel() string { return CadenceLabel(c.EffectiveCadence()) }

// UID is the derived human-readable case identifier. One-off cases
// are SHK-000123; periodic cases are SHK-P42-000123, where P42 is
// shared by editions of series 42. A periodic case with no series
// yet uses its own ID as the series part. This does not replace the
// database primary key or URL: the numeric case ID and URL remain
// stable, while the P/series part reflects the case's current
// periodic classification and linkage.
func (c Case) UID() string {
	if !c.IsPeriodicCase() {
		return fmt.Sprintf("SHK-%06d", c.ID)
	}
	series := c.SeriesID
	if series == 0 {
		series = c.ID
	}
	return fmt.Sprintf("SHK-P%d-%06d", series, c.ID)
}

// OwnedByOrg reports whether orgID is the consolidating unit.
// OwnerOrgID is authoritative; the sender fallback is only for a
// hand-built or very old row that somehow carries no owner.
func (c Case) OwnedByOrg(orgID int64) bool {
	if c.OwnerOrgID > 0 {
		return c.OwnerOrgID == orgID
	}
	return c.SenderOrgID == orgID
}

// SubmissionEditable is the one window rule for recipient work,
// shared by the individual screens and bulk reference recording so
// the two can never drift apart.
//
// A draft or terminal case （締切・完了 / 提出済 / 中止・無効） accepts
// nothing. In a file case the submitting unit may also
// self-correct while its row is 回答済 — a new complete version,
// before anyone starts checking — and the consolidating unit's
// proxy registration has exactly the same window. 確認中 closes both
// (a correction then goes through 差し戻し, so the checker is never
// reading a set that changes under them), as do 完了・該当なし・対象外.
// Form input has versions since 0022, so it has the same
// self-correction window, with a mandatory correction reason; the
// external form proxy may still correct a transcription until the
// row is resolved.
func SubmissionEditable(c Case, rec Recipient, proxy bool) bool {
	if !c.IsOpenForWork() || rec.Status == RecipientNotSent {
		return false
	}
	working := rec.Status == RecipientSent || rec.Status == RecipientDrafting ||
		rec.Status == RecipientReturned
	if c.IsForm() {
		return working || rec.Status == RecipientAnswered ||
			(proxy && !RecipientIsResolved(rec.Status))
	}
	return working || rec.Status == RecipientAnswered
}

// Deadline change sources (D-05).
const (
	DeadlineChangeDirect           = "direct"            // 期限変更の直接操作
	DeadlineChangeExtensionRequest = "extension_request" // 延長依頼の承認による変更
)

// DeadlineChange is one recorded change of a case's answer
// deadline (D-05): the before/after deadlines, who changed it and
// the mandatory reason. When the change came from approving an
// extension request, Source says so and ExtensionRequestID points
// at the request.
type DeadlineChange struct {
	ID                 int64
	CaseID             int64
	OldDeadline        string // "2006-01-02" or "" (was unset)
	NewDeadline        string
	OldDeadlineTime    string // "15:04" or "" (0022)
	NewDeadlineTime    string
	ChangedBy          int64 // 0 = unknown / system
	Reason             string
	Source             string // one of the DeadlineChange* constants
	ExtensionRequestID int64  // 0 unless Source is extension_request
	CreatedAt          time.Time

	ChangedByName string // joined
}

// Extension request statuses （延長依頼， 3.2 / D-05). The state
// machine is deliberately minimal: a request is filed, then the
// sending organization approves or rejects it.
const (
	ExtensionRequested = "requested" // 依頼中
	ExtensionApproved  = "approved"  // 承認
	ExtensionRejected  = "rejected"  // 却下
)

// ExtensionRequestStatusLabel returns the Japanese label for an
// extension request status.
func ExtensionRequestStatusLabel(status string) string {
	switch status {
	case ExtensionRequested:
		return "依頼中"
	case ExtensionApproved:
		return "承認"
	case ExtensionRejected:
		return "却下"
	}
	return status
}

// ExtensionRequest is one recipient-side request to extend a
// case's answer deadline (3.2 補足 / D-05), filed against one
// recipient assignment. Because deadlines are case-level in this
// schema, approving a request moves the whole case's deadline; the
// application is recorded as a DeadlineChange with source
// 'extension_request'.
type ExtensionRequest struct {
	ID                int64
	CaseID            int64
	CaseRecipientID   int64
	RequestedBy       int64  // 0 = unknown
	RequestedDeadline string // "2006-01-02"
	Reason            string
	Status            string // one of the Extension* constants
	DecidedBy         int64  // 0 = not decided yet
	DecisionNote      string
	DecidedAt         time.Time // zero = not decided yet
	CreatedAt         time.Time

	// Joined fields.
	RecipientOrgName string
	RequestedByName  string
	DecidedByName    string
}

// Recipient is one organization's assignment within a case.
type Recipient struct {
	ID             int64
	CaseID         int64
	OrgID          int64
	AssignedUserID int64 // 0 = unassigned
	Status         string
	RespondedAt    string // "" until answered
	CreatedAt      time.Time
	UpdatedAt      time.Time

	// The reason recorded with the current status (migration 0016):
	// 該当なし・対象外, a 差し戻し, completion with nothing submitted,
	// or a reopening. "" when the current status needed none; the
	// audit log (and, for a return, the Q&A thread) keeps the rest.
	StatusReason    string
	StatusSetBy     int64
	StatusSetByName string
	StatusSetAt     time.Time

	OrgName          string
	OrgKind          string
	OrgActive        bool
	AssignedUserName string

	// Reminder display fields （催促， D-03), filled by the store's
	// reminder queries: how many reminders this recipient has
	// received and when the most recent one was issued (formatted
	// date, "" when none). Remindable is set by the web layer when
	// the current user may issue a reminder for this row.
	ReminderCount  int
	LastRemindedAt string
	Remindable     bool

	// Per-recipient exception deadline (0022): this row alone was
	// given a different date/time, reason required. "" = the case
	// deadline applies. The case deadline itself never moves.
	DeadlineOverride       string
	DeadlineOverrideTime   string
	DeadlineOverrideReason string
	DeadlineOverrideSetBy  int64
	DeadlineOverrideByName string
	DeadlineOverrideSetAt  time.Time
}

// Question is one survey item （調査項目） of a case.
//
// The definition settings beyond label/type come from Q-02 and
// Q-03 (migration 0011): Section groups questions under a heading
// on the forms and in the aggregation; HelpText （記入要領） and
// Example （記入例） guide the answerer; Unit and DecimalPlaces
// belong to number questions (an amount's unit is fixed to 円）;
// MinValue / MaxValue bound number and amount answers and are
// stored as plain numeric text ("" = no bound), enforced on
// submission only (Q-05) — drafts are never blocked by them.
type Question struct {
	ID       int64
	CaseID   int64
	Position int
	Label    string
	Type     string
	Options  string // newline-separated choices, for select / select_multi
	Required bool

	// Q-03 grouping: the section heading this question belongs
	// to; "" = ungrouped.
	Section string
	// Q-02 definition settings.
	HelpText      string // 補足説明（記入要領）
	Example       string // 記入例
	Unit          string // 単位 (number only)
	DecimalPlaces int    // 小数桁数 (number only); -1 = unconstrained
	MinValue      string // 入力値の下限 (number / amount); "" = none
	MaxValue      string // 入力値の上限 (number / amount); "" = none
	// PreviousQuestionID is the copied-from question in the previous
	// periodic edition; 0 when there is no durable link.
	PreviousQuestionID int64
}

// OptionsList returns the defined options of a select /
// select_multi question, trimmed and without blank lines.
func (q Question) OptionsList() []string {
	var out []string
	for _, line := range strings.Split(q.Options, "\n") {
		if opt := strings.TrimSpace(line); opt != "" {
			out = append(out, opt)
		}
	}
	return out
}

// DisplayUnit returns the unit shown next to a number / amount
// input and in aggregation displays: 円 for amounts (fixed), the
// question's Unit for numbers, "" for everything else.
func (q Question) DisplayUnit() string {
	switch q.Type {
	case QuestionAmount:
		return "円"
	case QuestionNumber:
		return q.Unit
	}
	return ""
}

// Answer is one recipient's answer to one question.
//
// Value is the formally submitted value — the only one the sending
// organization, other recipients and watchers may see. DraftValue
// is the answering organization's unsubmitted working value
// (requirements Q-06, U-03): it must only ever be exposed to users
// of the answering organization itself. HasDraft reports whether a
// draft exists (a draft may legitimately be the empty string, so
// presence is tracked separately from the value).
type Answer struct {
	ID              int64
	CaseRecipientID int64
	QuestionID      int64
	Value           string
	DraftValue      string
	HasDraft        bool
	UpdatedAt       time.Time
}

// Comment is one user post on a case. Comments and audit entries
// together form the case's activity stream (issue-page style).
//
// RecipientID is 0 for a case-level comment (M-01). A non-zero
// RecipientID makes the post part of the Q&A thread of that one
// recipient assignment (M-02, 疑義照会）: the back-and-forth between
// the sender organization and that single recipient organization.
// Thread posts are visible ONLY to users of those two organizations
// — in particular, watchers of the case who belong to a third
// organization never see them (watchers see case-level comments
// only). Comments are append-only (M-03): no edit, no delete;
// corrections are new posts.
// Comment kinds (migration 0019). A notice is still a case-level
// comment row — same visibility (everyone who can see the case,
// watchers included), same append-only rule, same accident hiding —
// marked as the consolidating unit speaking to everyone, so it can
// be labelled as such and notified to unfinished units. Q&A thread
// posts are always plain comments: a notice never carries a
// recipient, so it cannot become a second private channel.
const (
	CommentPlain  = "comment" // コメント・質疑投稿
	CommentNotice = "notice"  // 共通連絡（取りまとめ部署から全員へ）
)

type Comment struct {
	ID          int64
	CaseID      int64
	RecipientID int64  // 0 = case-level comment
	Kind        string // CommentPlain or CommentNotice
	AuthorID    int64
	Body        string
	CreatedAt   time.Time

	AuthorName       string
	RecipientOrgName string // joined; set for thread posts

	// Accident hiding (0018). The one exception to append-only: a
	// hidden post's Body is blanked by the store, tombstone only.
	AccidentHiding
}

// Notification kinds (requirement N-01). The event → recipients
// mapping is fixed; there is no per-user configuration.
const (
	NotifyCaseSent          = "case_sent"           // 照会が発出された
	NotifyAnswerSubmitted   = "answer_submitted"    // 回答が提出された
	NotifyAnswerReturned    = "answer_returned"     // 回答が差し戻された
	NotifyRecipientDone     = "recipient_done"      // 確認が完了した
	NotifyComment           = "comment"             // 案件コメントが投稿された
	NotifyThreadComment     = "thread_comment"      // 質疑スレッドに投稿された
	NotifyDeadlineReminder  = "deadline_reminder"   // 期限リマインド（別機能が生成）
	NotifyExtensionAsked    = "extension_requested" // 延長依頼が提出された
	NotifyExtensionDecided  = "extension_decided"   // 延長依頼が承認／却下された
	NotifyAssignmentChanged = "assignment_changed"  // 案件担当者・担当先担当者が変更された
	NotifyRecipientAdded    = "recipient_added"     // 発出後に担当先が追加された
	NotifyRecipientExcepted = "recipient_exception" // 該当なし・対象外になった
	NotifyProxySubmission   = "proxy_submission"    // 取りまとめ部署が代理記録した
	NotifyCaseCancelled     = "case_cancelled"      // 案件が中止・無効になった
	NotifyCommonNotice      = "common_notice"       // 取りまとめ部署の共通連絡
	NotifyTemplateUpdated   = "template_updated"    // 現行様式の追加・差し替え
)

// NotificationKindLabel returns the Japanese label for a
// notification kind.
func NotificationKindLabel(kind string) string {
	switch kind {
	case NotifyCaseSent:
		return "発出"
	case NotifyAnswerSubmitted:
		return "回答提出"
	case NotifyAnswerReturned:
		return "差し戻し"
	case NotifyRecipientDone:
		return "確認完了"
	case NotifyComment:
		return "コメント"
	case NotifyThreadComment:
		return "質疑"
	case NotifyDeadlineReminder:
		return "期限"
	case NotifyExtensionAsked:
		return "延長依頼"
	case NotifyExtensionDecided:
		return "延長依頼の決定"
	case NotifyAssignmentChanged:
		return "担当者変更"
	case NotifyRecipientAdded:
		return "担当先追加"
	case NotifyRecipientExcepted:
		return "該当なし・対象外"
	case NotifyProxySubmission:
		return "代理記録"
	case NotifyCaseCancelled:
		return "中止・無効"
	case NotifyCommonNotice:
		return "共通連絡"
	case NotifyTemplateUpdated:
		return "様式"
	}
	return kind
}

// Notification is one in-app notification for one user (N-01):
// generated by a case event, read only by its owner's explicit
// action (opening it, or "mark all read").
type Notification struct {
	ID        int64
	UserID    int64
	CaseID    int64 // 0 = not tied to a case
	Kind      string
	Body      string
	IsRead    bool
	CreatedAt time.Time

	CaseTitle string // joined
	CaseUID   string // joined case fields, derived by Case.UID
	CaseKind  string
}

// KindLabel returns the Japanese label for the notification's kind.
func (n Notification) KindLabel() string { return NotificationKindLabel(n.Kind) }

// Watcher is one 関係者 of a case (C-09): a user who follows the
// case and is a target of in-app notifications (N-01). Watchers are
// people, not organizations; a watcher may belong to an organization
// that is neither the sender nor a recipient. Watching grants read
// access only — it never makes the user a recipient.
type Watcher struct {
	CaseID    int64
	UserID    int64
	AddedBy   int64 // 0 = unknown / system
	CreatedAt time.Time

	// Joined fields.
	UserName    string
	OrgName     string
	AddedByName string
}

// WatcherCandidate is a user who may be added as a watcher of a
// case: any non-disabled user who is not a watcher yet. There is
// no organization restriction — watchers exist to follow cases
// across organizational boundaries (C-09).
type WatcherCandidate struct {
	UserID  int64
	Name    string
	Role    string
	OrgName string
}

// Reminder methods （催促の手段， D-03). Every one records a contact
// that actually happened outside Shokai; Shokai sends nothing and
// creates no notification for a reminder. ReminderSystem is legacy
// rows only: the screens no longer offer it, because choosing it
// never notified anyone, and its label says so. Chat is recorded
// as ReminderOther until a migration can widen the stored check.
const (
	ReminderPhone  = "phone"  // 電話
	ReminderMail   = "mail"   // メール
	ReminderSystem = "system" // 旧記録のみ（通知は出ていません）
	ReminderOther  = "other"  // その他
)

// ReminderMethodLabel returns the Japanese label for a reminder
// method.
func ReminderMethodLabel(m string) string {
	switch m {
	case ReminderPhone:
		return "電話"
	case ReminderMail:
		return "メール"
	case ReminderSystem:
		return "記録のみ（旧・通知なし）"
	case ReminderOther:
		return "チャット・その他"
	}
	return m
}

// Reminder is one recorded reminder action （催促記録， D-03)
// against a recipient assignment.
type Reminder struct {
	ID           int64
	AssignmentID int64
	RemindedBy   int64 // 0 = unknown
	RemindedAt   time.Time
	Method       string // one of the Reminder* constants
	Note         string

	RemindedByName string
}

// ReminderTarget is one row of the sending organization's chasing
// worklist （催促対象）: an unanswered recipient of an outgoing case
// whose deadline is overdue or near (D-02, D-03).
type ReminderTarget struct {
	CaseID       int64
	CaseTitle    string
	CaseUID      string // joined case fields, derived by Case.UID
	CaseKind     string
	Deadline     string // "2006-01-02"
	DeadlineTime string
	Recipient    Recipient
}

func (t ReminderTarget) DeadlineText() string { return DeadlineText(t.Deadline, t.DeadlineTime) }

// Case attachment kinds (migration 0019). Only a template has a
// current/old state: an original （依頼文書など) and a reference do
// not go stale in the same way, and inventing states for them would
// be settings sprawl. Attachments that predate 0019 are references —
// the migration does not guess which old file was the form people
// were meant to fill in; the consolidating unit classifies them.
const (
	AttachmentTemplate  = "template"  // 様式（記入して提出するもの）
	AttachmentOriginal  = "original"  // 原本（依頼文書など）
	AttachmentReference = "reference" // 参考資料
	TemplateCurrent     = "current"   // 現行様式
	TemplateOld         = "old"       // 旧様式（使わない）
)

func ValidAttachmentKind(k string) bool {
	return k == AttachmentTemplate || k == AttachmentOriginal || k == AttachmentReference
}

// Attachment is one file attached to a case (C-05: 依頼文書PDF、
// 様式、参考資料等）. The database holds metadata only; the bytes live on
// disk under the data directory at attachments/<case_id>/<StorageName>
// (architecture doc §2.3). Attachments are case-level only — the
// requirements' Attachment entity has no recipient-assignment link.
// Deletion is logical (DeletedAt), per the requirements' general
// rule; the add/delete history lives in the audit log.
//
// Template marking is deliberately not version management: several
// current templates may coexist (a round often has more than one
// form), an old one stays readable and clearly labelled instead of
// disappearing, and the only link kept is which current template a
// replacement superseded, with the reason on the superseded row.
// Case attachments are not accident-hidden (0018 covers submitted
// files and comments); a mistaken case attachment leaves by logical
// deletion, and deleted rows are offered nowhere as templates.
type Attachment struct {
	ID          int64
	CaseID      int64
	FileName    string // original filename (display / download name only)
	ContentType string // sniffed at upload time (http.DetectContentType)
	Size        int64
	StorageName string // UUID; on-disk name inside the case's directory
	// SHA256 is the hash of the bytes as registered (0023): computed
	// while an upload is written, or while a template is copied into
	// a next edition. "" on a row that predates 0023 — deliberately
	// never backfilled, because hashing today's bytes would pass
	// them off as the bytes uploaded then. An empty hash is verified
	// by size only, and reports say so.
	SHA256     string
	UploadedBy int64 // 0 = unknown
	CreatedAt  time.Time
	DeletedAt  time.Time // zero = live

	Kind string // one of the Attachment* kind constants
	// TemplateState is TemplateCurrent / TemplateOld for templates,
	// "" otherwise. SupersededReason is why a template is old
	// (required when it is marked old; "" while current).
	TemplateState    string
	SupersededReason string
	// ReplacesAttachmentID, on a replacement, is the current
	// template it superseded; 0 = it replaced nothing in particular.
	ReplacesAttachmentID int64

	// External reference fields (0024). Route != "" and
	// StorageName == "" means the bytes are not in Shokai; FileName,
	// Size and SHA256 are then declared metadata, not server-verified
	// facts. Uploaded attachments leave all four empty.
	Route          string
	DocumentNumber string
	Location       string
	Note           string
	Label          string

	UploaderName string // joined
	// ReplacesFileName is joined only while the replaced row is
	// live: a deleted attachment's name does not come back through
	// its replacement.
	ReplacesFileName string
}

func (a Attachment) IsCurrentTemplate() bool {
	return a.Kind == AttachmentTemplate && a.TemplateState == TemplateCurrent && a.DeletedAt.IsZero()
}
func (a Attachment) IsOldTemplate() bool {
	return a.Kind == AttachmentTemplate && a.TemplateState == TemplateOld
}
func (a Attachment) IsExternal() bool { return a.Route != "" && a.StorageName == "" }
func (a Attachment) Reference() ExternalFileReference {
	return ExternalFileReference{Route: a.Route, DocumentNumber: a.DocumentNumber,
		Location: a.Location, Label: a.Label, FileName: a.FileName, Size: a.Size, SHA256: a.SHA256, Note: a.Note}
}

// KindLabel is the badge on the case page: current and old templates
// must be tellable apart at a glance, which is the whole feature.
func (a Attachment) KindLabel() string {
	switch {
	case a.Kind == AttachmentTemplate && a.TemplateState == TemplateOld:
		return "旧様式（使わないでください）"
	case a.Kind == AttachmentTemplate:
		return "現行様式"
	case a.Kind == AttachmentOriginal:
		return "原本"
	}
	return "参考資料"
}

// How a proxy-registered submission actually arrived. Shokai
// receives none of these itself — no mail is sent or ingested; the
// registrar records the channel so the ledger says what happened
// instead of pretending the file was uploaded by the submitter.
const (
	ReceivedByMail    = "mail"           // メール
	ReceivedByStorage = "shared_storage" // 共有フォルダ・ストレージ
	ReceivedByPaper   = "paper"          // 紙・対面
	ReceivedByOther   = "other"          // その他
)

func ReceivedMethodLabel(m string) string {
	switch m {
	case ReceivedByMail:
		return "メール"
	case ReceivedByStorage:
		return "共有フォルダ・ストレージ"
	case ReceivedByPaper:
		return "紙・対面"
	case ReceivedByOther:
		return "その他"
	}
	return m
}

func ValidReceivedMethod(m string) bool {
	switch m {
	case ReceivedByMail, ReceivedByStorage, ReceivedByPaper, ReceivedByOther:
		return true
	}
	return false
}

// Submission is one immutable recipient version in a file case,
// always the complete set: a resubmission carries the previous
// version's files and links forward unless the submitter replaced
// or removed them, so the latest version alone is what was
// submitted. Files and links of old versions are never overwritten.
type Submission struct {
	ID              int64
	CaseRecipientID int64
	Version         int
	SubmittedBy     int64
	SubmittedByName string
	Note            string
	Proxy           bool
	// ReceivedAt / ReceivedMethod belong to proxy registrations
	// only: when the material actually arrived and by what channel,
	// as stated by the registrar (SubmittedBy). CreatedAt stays the
	// moment it was entered into Shokai, so a file mailed on Friday
	// and registered on Monday reads as exactly that.
	ReceivedAt     time.Time
	ReceivedMethod string
	CreatedAt      time.Time
	Files          []SubmissionFile
	Links          []SubmissionLink
}

func (v Submission) ReceivedMethodLabel() string { return ReceivedMethodLabel(v.ReceivedMethod) }

type SubmissionFile struct {
	ID           int64
	SubmissionID int64
	FileName     string
	ContentType  string
	Size         int64
	StorageName  string
	SHA256       string
	// Carried marks a file brought forward unchanged from the
	// previous version. It reuses that file's StorageName, so the
	// bytes exist once on disk (versions are immutable and nothing
	// deletes submission files, so sharing them is safe and a
	// backup is still just the data directory); the hash is the
	// original one.
	Carried bool
	// Joined by single-file lookup.
	CaseID          int64
	CaseRecipientID int64
	Version         int
	// Accident hiding (0018): when hidden, the store blanks
	// FileName/ContentType/Size/StorageName/SHA256.
	AccidentHiding
}

// SubmissionLink keeps its pre-0024 table/type name, but is an
// external file reference: route, document number and/or location,
// and declared file metadata. Its bytes are never in Shokai.
type SubmissionLink struct {
	ID           int64
	SubmissionID int64
	ExternalFileReference
	// Carried marks a reference brought forward from the previous
	// version. The metadata carries exactly; no bytes were ever
	// frozen or verified by the server.
	Carried bool
	AccidentHiding
}

// AuditEntry is one row of the audit log （監査証跡）.
type AuditEntry struct {
	ID          int64
	ActorUserID int64 // 0 = system
	Action      string
	EntityType  string
	EntityID    int64
	Detail      string
	CreatedAt   time.Time
	// SourceIP is RemoteAddr at the time of the event (0022);
	// "" for CLI/system events and rows that predate the column.
	// X-Forwarded-For is never consulted.
	SourceIP string

	ActorName string
}

// --- Japanese display labels -------------------------------------------

// DirectionLabel returns the Japanese label for a case direction.
func DirectionLabel(d string) string {
	switch d {
	case DirectionOutgoing:
		return "発照会"
	case DirectionIncoming:
		return "受照会"
	}
	return d
}

// CaseStatusLabel returns the Japanese label for a case status.
func CaseStatusLabel(direction, status string) string {
	if status == CaseCancelled {
		return "中止・無効"
	}
	if direction == DirectionIncoming {
		switch status {
		case CaseNotStarted:
			return "受付"
		case CaseInProgress:
			return "組織内集約・作成中"
		case CaseInReview:
			return "承認手続き中"
		case CaseAnswered:
			return "提出済"
		}
	}
	switch status {
	case CaseDraft:
		return "下書き"
	case CaseSent:
		return "発出済"
	case CaseClosed:
		return "締切・完了"
	}
	return status
}

// RecipientStatusLabel returns the Japanese label for a recipient status.
func RecipientStatusLabel(status string) string {
	switch status {
	case RecipientNotSent:
		return "未送付"
	case RecipientSent:
		return "送付済（未回答）"
	case RecipientDrafting:
		return "作成中"
	case RecipientAnswered:
		return "回答済"
	case RecipientReviewing:
		return "確認中"
	case RecipientReturned:
		return "差し戻し"
	case RecipientDone:
		return "完了"
	case RecipientNotApplicable:
		return "該当なし"
	case RecipientExcluded:
		return "対象外"
	}
	return status
}

// QuestionTypeLabel returns the Japanese label for a question type.
func QuestionTypeLabel(t string) string {
	switch t {
	case QuestionText:
		return "短文"
	case QuestionNumber:
		return "数値"
	case QuestionAmount:
		return "金額"
	case QuestionSelect:
		return "単一選択"
	case QuestionSelectMulti:
		return "複数選択"
	case QuestionDate:
		return "日付"
	case QuestionFree:
		return "自由記述"
	}
	return t
}
