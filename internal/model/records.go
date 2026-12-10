package model

import (
	"strings"
	"time"
)

// Auditable records (migration 0022): direct-form versions and the
// final external submission. Both are immutable version rows, the
// same shape file submissions already had; neither sends anything.

// FormSubmission is one immutable direct-form version of one
// recipient: the complete set of values as submitted, who, when,
// proxy facts where applicable, and — after the first submission —
// the correction reason. Drafts are not versions and never enter
// here (answers.draft_value, private to the answering unit).
//
// A Legacy version is the migration baseline: the values that were
// current when 0022 ran, with no actor, no time and no reason,
// because none of that was recorded. It is labelled as exactly
// that wherever it is shown.
type FormSubmission struct {
	ID               int64
	CaseRecipientID  int64
	Version          int
	SubmittedBy      int64 // 0 = legacy / system
	SubmittedByName  string
	Proxy            bool
	ReceivedAt       time.Time // proxy only
	ReceivedMethod   string    // proxy only
	CorrectionReason string    // required after the first submission
	Legacy           bool
	CreatedAt        time.Time // zero for a legacy baseline
	Values           map[int64]string
}

func (v FormSubmission) ReceivedMethodLabel() string { return ReceivedMethodLabel(v.ReceivedMethod) }

// Final submission methods: how the consolidating unit actually
// sent the answer out. Shokai performs none of these.
const (
	FinalByMail           = "mail"            // メール
	FinalByExternalSystem = "external_system" // 相手先システムへ登録
	FinalByStorage        = "shared_storage"  // 共有フォルダ・ストレージ
	FinalByPaper          = "paper"           // 紙・対面
	FinalByOther          = "other"           // その他
)

func FinalMethodLabel(m string) string {
	switch m {
	case FinalByMail:
		return "メール"
	case FinalByExternalSystem:
		return "相手先システムへ登録"
	case FinalByStorage:
		return "共有フォルダ・ストレージ"
	case FinalByPaper:
		return "紙・対面"
	case FinalByOther:
		return "その他"
	}
	return m
}

func ValidFinalMethod(m string) bool {
	switch m {
	case FinalByMail, FinalByExternalSystem, FinalByStorage, FinalByPaper, FinalByOther:
		return true
	}
	return false
}

// FinalSubmission is one recorded sending of an external incoming
// case's answer: the file(s) or link record, the date/time it was
// actually submitted, the method, and the document/request number.
// Versioned, because a corrected re-send must not overwrite what
// was sent first. SubmittedAt is when it went out (stated by the
// recorder); CreatedAt is when it was entered here.
//
// Visibility: the contents (files, links, note) belong to the
// consolidating unit alone — a consolidated file holds every unit's
// material, so no single recipient unit or watcher may read it.
// Other case viewers see only that it was submitted, when, by what
// method, and under what number.
type FinalSubmission struct {
	ID             int64
	CaseID         int64
	Version        int
	SubmittedAt    time.Time
	Method         string
	DocNumber      string
	Note           string
	RecordedBy     int64
	RecordedByName string
	CreatedAt      time.Time
	Files          []FinalSubmissionFile
	Links          []FinalSubmissionLink
}

func (v FinalSubmission) MethodLabel() string { return FinalMethodLabel(v.Method) }

type FinalSubmissionFile struct {
	ID                int64
	FinalSubmissionID int64
	FileName          string
	ContentType       string
	Size              int64
	StorageName       string
	SHA256            string
	CaseID            int64 // joined by single-file lookup
	Version           int
	AccidentHiding    // 0018 tombstone, same as a submitted file
}

type FinalSubmissionLink struct {
	ID                int64
	FinalSubmissionID int64
	Location          string
	Label             string
}

func (l FinalSubmissionLink) IsWeb() bool {
	return strings.HasPrefix(strings.ToLower(l.Location), "http://") ||
		strings.HasPrefix(strings.ToLower(l.Location), "https://")
}

// ValidClock reports whether s is "" or a 24-hour "15:04" time.
func ValidClock(s string) bool {
	if s == "" {
		return true
	}
	if len(s) != 5 || s[2] != ':' {
		return false
	}
	for _, i := range []int{0, 1, 3, 4} {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	h := int(s[0]-'0')*10 + int(s[1]-'0')
	m := int(s[3]-'0')*10 + int(s[4]-'0')
	return h <= 23 && m <= 59
}

// ValidDate reports whether s is "" or a real YYYY-MM-DD date.
func ValidDate(s string) bool {
	if s == "" {
		return true
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil && len(s) == 10
}
