// Package model defines the core data types of Shokai.
//
// Shokai models inquiry work （照会） as "cases". A case is either
// outgoing （発照会： our organization asks other organizations) or
// incoming （受照会： another organization asks us). Every organization
// a case is addressed to gets a case_recipients row that tracks that
// organization's answer status independently.
package model

import "time"

// Direction of a case.
const (
	DirectionOutgoing = "outgoing" // 発照会
	DirectionIncoming = "incoming" // 受照会
)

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
	CaseInReview   = "in_review"   // 決裁中
	CaseAnswered   = "answered"    // 回答済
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
)

// Question types （調査項目）.
const (
	QuestionText   = "text"   // 短文
	QuestionNumber = "number" // 数値
	QuestionSelect = "select" // 選択肢
	QuestionFree   = "free"   // 自由記述
)

// Organization is an agency / municipality / department that can send
// or receive inquiries.
type Organization struct {
	ID        int64
	Name      string
	Code      string
	CreatedAt time.Time
}

// User roles (architecture doc §3.2). Role is stored on the user row
// and enforced on mutating routes; see internal/web/auth.go.
const (
	RoleAdmin     = "admin"     // 管理者
	RoleSender    = "sender"    // 発照会担当
	RoleResponder = "responder" // 回答者
	RoleViewer    = "viewer"    // 閲覧者
)

// RoleLabel returns the Japanese label for a role. The legacy
// scaffold role "member" is displayed (and treated) as 回答者.
func RoleLabel(role string) string {
	switch role {
	case RoleAdmin:
		return "管理者"
	case RoleSender:
		return "発照会担当"
	case RoleResponder, "member":
		return "回答者"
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
	ID          int64
	Direction   string
	Title       string
	Description string
	SenderOrgID int64
	OwnerUserID int64  // 0 = unassigned
	Deadline    string // "2006-01-02" or ""
	Status      string
	CreatedAt   time.Time
	UpdatedAt   time.Time

	// Joined / computed fields, filled by store queries.
	SenderOrgName  string
	OwnerName      string
	RecipientTotal int
	RecipientDone  int // answered + done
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

	OrgName          string
	AssignedUserName string

	// Reminder display fields （催促， D-03), filled by the store's
	// reminder queries: how many reminders this recipient has
	// received and when the most recent one was issued (formatted
	// date, "" when none). Remindable is set by the web layer when
	// the current user may issue a reminder for this row.
	ReminderCount  int
	LastRemindedAt string
	Remindable     bool
}

// Question is one survey item （調査項目） of a case.
type Question struct {
	ID       int64
	CaseID   int64
	Position int
	Label    string
	Type     string
	Options  string // newline-separated choices, for Type == select
	Required bool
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
type Comment struct {
	ID          int64
	CaseID      int64
	RecipientID int64 // 0 = case-level comment
	AuthorID    int64
	Body        string
	CreatedAt   time.Time

	AuthorName       string
	RecipientOrgName string // joined; set for thread posts
}

// Notification kinds (requirement N-01). The event → recipients
// mapping is fixed; there is no per-user configuration.
const (
	NotifyCaseSent         = "case_sent"         // 照会が発出された
	NotifyAnswerSubmitted  = "answer_submitted"  // 回答が提出された
	NotifyAnswerReturned   = "answer_returned"   // 回答が差し戻された
	NotifyRecipientDone    = "recipient_done"    // 確認が完了した
	NotifyComment          = "comment"           // 案件コメントが投稿された
	NotifyThreadComment    = "thread_comment"    // 質疑スレッドに投稿された
	NotifyDeadlineReminder = "deadline_reminder" // 期限リマインド（別機能が生成）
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

// Reminder methods （催促の手段， D-03). "mail" records a reminder
// carried out by mail outside the system; phase 1 never sends mail
// itself (architecture doc).
const (
	ReminderPhone  = "phone"  // 電話
	ReminderMail   = "mail"   // メール
	ReminderSystem = "system" // システム内通知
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
		return "システム内通知"
	case ReminderOther:
		return "その他"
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
	CaseID    int64
	CaseTitle string
	Deadline  string // "2006-01-02"
	Recipient Recipient
}

// Attachment is one file attached to a case (C-05: 依頼文書PDF、
// 参考資料等）. The database holds metadata only; the bytes live on
// disk under the data directory at attachments/<case_id>/<StorageName>
// (architecture doc §2.3). Attachments are case-level only — the
// requirements' Attachment entity has no recipient-assignment link.
// Deletion is logical (DeletedAt), per the requirements' general
// rule; the add/delete history lives in the audit log.
type Attachment struct {
	ID          int64
	CaseID      int64
	FileName    string // original filename (display / download name only)
	ContentType string // sniffed at upload time (http.DetectContentType)
	Size        int64
	StorageName string // UUID; on-disk name inside the case's directory
	UploadedBy  int64  // 0 = unknown
	CreatedAt   time.Time
	DeletedAt   time.Time // zero = live

	UploaderName string // joined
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
	if direction == DirectionIncoming {
		switch status {
		case CaseNotStarted:
			return "未着手"
		case CaseInProgress:
			return "作成中"
		case CaseInReview:
			return "決裁中"
		case CaseAnswered:
			return "回答済"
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
	case QuestionSelect:
		return "選択肢"
	case QuestionFree:
		return "自由記述"
	}
	return t
}
