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

// User belongs to exactly one Organization. Authentication is not
// implemented in the scaffold; see internal/web/auth.go.
type User struct {
	ID        int64
	OrgID     int64
	Name      string
	Email     string
	Role      string // "admin" or "member" (placeholder for real auth)
	CreatedAt time.Time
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
type Answer struct {
	ID              int64
	CaseRecipientID int64
	QuestionID      int64
	Value           string
	UpdatedAt       time.Time
}

// Comment is one user comment on a case. Comments and audit entries
// together form the case's activity stream (issue-page style).
type Comment struct {
	ID        int64
	CaseID    int64
	AuthorID  int64
	Body      string
	CreatedAt time.Time

	AuthorName string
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
