package web

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/transform"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Data export endpoints (requirements E-01/E-02, NF-16: no vendor
// lock-in — everything in the database can be taken out in standard
// formats at any time).
//
//	GET /export/all.json                     full-data JSON export
//	GET /export/cases.csv                    case list CSV (?direction=, ?enc=)
//	GET /cases/{id}/export/answers.csv       per-case answers CSV (?format=matrix|long, ?enc=)
//	GET /cases/{id}/export/package.json      per-case package JSON (E-01)
//
// CSV encoding is UTF-8 by default and Shift_JIS with ?enc=sjis
// (E-02: office Excel environments in Japanese government offices
// still expect Shift_JIS). JSON is always UTF-8.

// exportFormatVersion is the version of the JSON export formats
// produced by this file. Bump it when the shape changes.
const exportFormatVersion = 11

// jst is used for human-facing CSV timestamps. Japan has no DST, so
// a fixed zone is exact and avoids a tzdata dependency.
var jst = time.FixedZone("JST", 9*60*60)

func formatTimeCSV(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(jst).Format("2006-01-02 15:04")
}

func formatTimeJSON(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// --- JSON DTOs ---------------------------------------------------------
// Export-specific shapes with snake_case field names, decoupled from
// the internal model structs so the published format stays stable
// even if the model changes.

type orgJSON struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Code      string `json:"code"`
	Kind      string `json:"kind"`
	ParentID  int64  `json:"parent_id"`
	SortOrder int    `json:"sort_order"`
	Active    bool   `json:"active"`
	Path      string `json:"path"`
	CreatedAt string `json:"created_at"`
	// Restructuring (0020). SuccessorName rides along because the
	// successor unit itself may not be involved in the exported
	// cases; former names are rows, as stored.
	SuccessorOrgID int64            `json:"successor_org_id"`
	SuccessorName  string           `json:"successor_name"`
	ActivatedAt    string           `json:"activated_at"`
	DeactivatedAt  string           `json:"deactivated_at"`
	FormerNames    []formerNameJSON `json:"former_names"`
}

type formerNameJSON struct {
	OldName       string `json:"old_name"`
	OldPath       string `json:"old_path"`
	NewName       string `json:"new_name"`
	ChangedBy     int64  `json:"changed_by_user_id"`
	ChangedByName string `json:"changed_by_name"`
	ChangedAt     string `json:"changed_at"`
}

// userJSON deliberately has no credential field: the export format
// excludes password material by construction, so a credential column
// added to the users table later cannot leak through this export
// unless someone explicitly adds it here.
type userJSON struct {
	ID        int64  `json:"id"`
	OrgID     int64  `json:"org_id"`
	Name      string `json:"name"`
	Email     string `json:"email,omitempty"`
	Role      string `json:"role"`
	CreatedAt string `json:"created_at"`
}

type caseJSON struct {
	ID               int64  `json:"id"`
	UID              string `json:"uid"`
	Direction        string `json:"direction"`
	Kind             string `json:"kind"`
	KindLabel        string `json:"kind_label"`
	OwnerOrgID       int64  `json:"owner_org_id"`
	OwnerOrgName     string `json:"owner_org_name"`
	SenderOrgKind    string `json:"sender_org_kind"`
	InternalDeadline string `json:"internal_deadline"`
	ResponseMethod   string `json:"response_method"`
	ResponseLabel    string `json:"response_method_label"`
	Title            string `json:"title"`
	Description      string `json:"description"`
	SenderOrgID      int64  `json:"sender_org_id"`
	SenderOrgName    string `json:"sender_org_name"`
	OwnerUserID      int64  `json:"owner_user_id"`
	OwnerName        string `json:"owner_name"`
	Deadline         string `json:"deadline"`
	Status           string `json:"status"`
	RecipientTotal   int    `json:"recipient_total"`
	RecipientDone    int    `json:"recipient_done"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
	// C-02 fields (migration 0010).
	Basis          string `json:"basis"`
	DocNumber      string `json:"doc_number"`
	SentDate       string `json:"sent_date"`
	ApproverUserID int64  `json:"approver_user_id"`
	ApproverName   string `json:"approver_name"`
	// Periodic linkage. IDs are zeroed by callers when the linked
	// case is not visible to the exporter.
	PreviousCaseID int64  `json:"previous_case_id"`
	SeriesID       int64  `json:"series_id"`
	IsPeriodic     bool   `json:"is_periodic"`
	Cadence        string `json:"cadence"` // "", monthly, quarterly, annual
	CadenceLabel   string `json:"cadence_label"`
	// Exceptions (migration 0016). recipient_done keeps its old
	// meaning (submitted or completed); the buckets say the rest,
	// so 該当なし・対象外 are never folded into a submission count.
	StatusReason          string `json:"status_reason"`
	StatusSetBy           int64  `json:"status_set_by_user_id"`
	StatusSetByName       string `json:"status_set_by_name"`
	StatusSetAt           string `json:"status_set_at"`
	RecipientApplicable   int    `json:"recipient_applicable"` // total minus 該当なし・対象外
	ProgressUnsubmitted   int    `json:"progress_unsubmitted"`
	ProgressSubmitted     int    `json:"progress_submitted"`
	ProgressReviewing     int    `json:"progress_reviewing"`
	ProgressReturned      int    `json:"progress_returned"`
	ProgressCompleted     int    `json:"progress_completed"`
	ProgressNotApplicable int    `json:"progress_not_applicable"`
	ProgressExcluded      int    `json:"progress_excluded"`
	DeadlineTime          string `json:"deadline_time"`          // 0022; "" = none stated
	InternalDeadlineTime  string `json:"internal_deadline_time"` // 0022
	LinksAllowed          bool   `json:"links_allowed"`          // retired 0022 compatibility; not policy
	FileHandoff           string `json:"file_handoff"`           // reference (standard) / upload (exception)
	FileHandoffLabel      string `json:"file_handoff_label"`
	// Retention / hold / archive (0026). HoldReason is present only
	// for the consolidating unit (caseJSONVisible blanks it for
	// everyone else); the fact and kind of a hold are case facts.
	RetentionReviewDate string `json:"retention_review_date"`
	HoldKind            string `json:"hold_kind"` // "", legal, administrative
	HoldKindLabel       string `json:"hold_kind_label"`
	HoldReason          string `json:"hold_reason,omitempty"`
	HoldPlacedBy        int64  `json:"hold_placed_by_user_id"`
	HoldPlacedByName    string `json:"hold_placed_by_name"`
	HoldPlacedAt        string `json:"hold_placed_at"`
	Archived            bool   `json:"archived"`
	ArchivedAt          string `json:"archived_at"`
	ArchivedBy          int64  `json:"archived_by_user_id"`
	ArchivedByName      string `json:"archived_by_name"`
}

type recipientJSON struct {
	ID                     int64  `json:"id"`
	CaseID                 int64  `json:"case_id"`
	OrgID                  int64  `json:"org_id"`
	OrgName                string `json:"org_name"`
	OrgKind                string `json:"org_kind"`
	OrgActive              bool   `json:"org_active"`
	ProxyEntry             bool   `json:"proxy_entry"`
	AssignedUserID         int64  `json:"assigned_user_id"`
	AssignedUserName       string `json:"assigned_user_name"`
	Status                 string `json:"status"`
	StatusReason           string `json:"status_reason"`
	StatusSetBy            int64  `json:"status_set_by_user_id"`
	StatusSetByName        string `json:"status_set_by_name"`
	StatusSetAt            string `json:"status_set_at"`
	RespondedAt            string `json:"responded_at"`
	CreatedAt              string `json:"created_at"`
	UpdatedAt              string `json:"updated_at"`
	DeadlineOverride       string `json:"deadline_override"` // 0022 exception deadline
	DeadlineOverrideTime   string `json:"deadline_override_time"`
	DeadlineOverrideReason string `json:"deadline_override_reason"`
	DeadlineOverrideSetBy  int64  `json:"deadline_override_set_by_user_id"`
	DeadlineOverrideByName string `json:"deadline_override_set_by_name"`
	DeadlineOverrideSetAt  string `json:"deadline_override_set_at"`
}

type questionJSON struct {
	ID       int64  `json:"id"`
	CaseID   int64  `json:"case_id"`
	Position int    `json:"position"`
	Label    string `json:"label"`
	Type     string `json:"type"`
	Options  string `json:"options"` // newline-separated, for select / select_multi
	Required bool   `json:"required"`
	// Q-02/Q-03 definition settings (migration 0011).
	Section       string `json:"section"`
	HelpText      string `json:"help_text"`
	Example       string `json:"example"`
	Unit          string `json:"unit"`           // number only
	DecimalPlaces int    `json:"decimal_places"` // number only; -1 = unconstrained
	MinValue      string `json:"min_value"`      // number / amount; "" = no bound
	MaxValue      string `json:"max_value"`      // number / amount; "" = no bound
}

type answerJSON struct {
	ID              int64  `json:"id"`
	CaseRecipientID int64  `json:"case_recipient_id"`
	QuestionID      int64  `json:"question_id"`
	Value           string `json:"value"`
	// DraftValue is the answering organization's unsubmitted draft
	// (Q-06, U-03). It is only set when the exporting user belongs
	// to that same organization; for everyone else the field is
	// omitted entirely, so an export made by the sending
	// organization contains submitted values only.
	DraftValue *string `json:"draft_value,omitempty"`
	UpdatedAt  string  `json:"updated_at"`
}

// attachmentJSON is attachment METADATA only (C-05): the export
// formats never embed file bytes. The file itself travels with the
// data directory when uploaded; an external reference has no
// Shokai bytes to travel at all.
// DeletedAt is empty for live attachments; deleted ones are
// included so the deletion state can propagate (requirements §9).
type attachmentJSON struct {
	ID          int64  `json:"id"`
	CaseID      int64  `json:"case_id"`
	FileName    string `json:"file_name"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	StorageName string `json:"storage_name"`
	// SHA256 is the hash recorded at registration (0023), "" for a
	// row that predates it and was deliberately not backfilled.
	// Always present, so "" is a statement, not a missing field.
	SHA256       string `json:"sha256"`
	UploadedBy   int64  `json:"uploaded_by_user_id"`
	UploaderName string `json:"uploader_name"`
	CreatedAt    string `json:"created_at"`
	DeletedAt    string `json:"deleted_at,omitempty"`
	// Template marking (0019). Deleted rows keep their metadata
	// here as they always have, so the deletion propagates; no read
	// path offers a deleted row as a template.
	Kind                 string `json:"kind"`           // template / original / reference
	TemplateState        string `json:"template_state"` // current / old / ""
	SupersededReason     string `json:"superseded_reason"`
	ReplacesAttachmentID int64  `json:"replaces_attachment_id"`
	// External reference (0024). BytesInShokai distinguishes the
	// two rows without inference; an external hash is declared and
	// was not verified by the server against bytes it never received.
	BytesInShokai      bool   `json:"bytes_in_shokai"`
	Route              string `json:"route"`
	RouteLabel         string `json:"route_label"`
	DocumentNumber     string `json:"document_number"`
	Location           string `json:"location"`
	Label              string `json:"label"`
	Note               string `json:"note"`
	ContentStatus      string `json:"content_status,omitempty"`
	HashServerVerified bool   `json:"hash_server_verified"`
}

func toAttachmentJSON(a model.Attachment) attachmentJSON {
	if !a.DeletedAt.IsZero() {
		return attachmentJSON{ID: a.ID, CaseID: a.CaseID, DeletedAt: formatTimeJSON(a.DeletedAt), Kind: a.Kind}
	}
	status := ""
	if a.IsExternal() {
		status = a.Reference().ContentStatus()
	}
	return attachmentJSON{
		ID: a.ID, CaseID: a.CaseID, FileName: a.FileName, ContentType: a.ContentType,
		Size: a.Size, StorageName: a.StorageName, SHA256: a.SHA256, UploadedBy: a.UploadedBy,
		UploaderName: a.UploaderName, CreatedAt: formatTimeJSON(a.CreatedAt),
		DeletedAt: formatTimeJSON(a.DeletedAt),
		Kind:      a.Kind, TemplateState: a.TemplateState, SupersededReason: a.SupersededReason,
		ReplacesAttachmentID: a.ReplacesAttachmentID,
		BytesInShokai:        !a.IsExternal(), Route: a.Route, RouteLabel: model.ReferenceRouteLabel(a.Route),
		DocumentNumber: a.DocumentNumber, Location: a.Location, Label: a.Label, Note: a.Note,
		ContentStatus: status, HashServerVerified: !a.IsExternal() && a.SHA256 != "",
	}
}

// hidingJSON is the accident-hiding tombstone (0018), present only
// on hidden rows. The store has already blanked the content fields
// of such a row, so an export carries category, administrator and
// times — never the filename, hash, storage name or body, and
// never a free-text reason (none exists).
type hidingJSON struct {
	HiddenAt             string `json:"hidden_at,omitempty"`
	HiddenBy             int64  `json:"hidden_by_user_id,omitempty"`
	HiddenByName         string `json:"hidden_by_name,omitempty"`
	HiddenReasonCategory string `json:"hidden_reason_category,omitempty"`
	PurgedAt             string `json:"purged_at,omitempty"`
}

func toHidingJSON(h model.AccidentHiding) hidingJSON {
	if !h.IsHidden() {
		return hidingJSON{}
	}
	return hidingJSON{formatTimeJSON(h.HiddenAt), h.HiddenBy, h.HiddenByName, h.HiddenReasonCategory, formatTimeJSON(h.PurgedAt)}
}

type submissionFileJSON struct {
	ID          int64  `json:"id"`
	FileName    string `json:"file_name"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	StorageName string `json:"storage_name"`
	SHA256      string `json:"sha256"`
	Carried     bool   `json:"carried_from_previous_version"`
	hidingJSON
}
type submissionLinkJSON struct {
	ID                 int64  `json:"id"`
	Route              string `json:"route"`
	RouteLabel         string `json:"route_label"`
	DocumentNumber     string `json:"document_number"`
	Location           string `json:"location"`
	Label              string `json:"label"`
	FileName           string `json:"file_name"`
	Size               int64  `json:"declared_size"`
	SHA256             string `json:"declared_sha256"`
	Note               string `json:"note"`
	ContentStatus      string `json:"content_status,omitempty"`
	ContentsFrozen     bool   `json:"contents_frozen"`
	BytesInShokai      bool   `json:"bytes_in_shokai"`
	HashServerVerified bool   `json:"hash_server_verified"`
	Carried            bool   `json:"carried_from_previous_version"`
	hidingJSON
}

func toReferenceJSON(id int64, ref model.ExternalFileReference, carried bool, h model.AccidentHiding) submissionLinkJSON {
	if h.IsHidden() {
		return submissionLinkJSON{ID: id, Carried: carried, hidingJSON: toHidingJSON(h)}
	}
	return submissionLinkJSON{ID: id, Route: ref.Route, RouteLabel: ref.RouteLabel(),
		DocumentNumber: ref.DocumentNumber, Location: ref.Location, Label: ref.Label,
		FileName: ref.FileName, Size: ref.Size, SHA256: ref.SHA256, Note: ref.Note,
		ContentStatus: ref.ContentStatus(), ContentsFrozen: false, BytesInShokai: false,
		HashServerVerified: false, Carried: carried}
}

type submissionJSON struct {
	ID              int64                `json:"id"`
	CaseRecipientID int64                `json:"case_recipient_id"`
	Version         int                  `json:"version"`
	SubmittedBy     int64                `json:"submitted_by_user_id"`
	SubmittedByName string               `json:"submitted_by_name"`
	Note            string               `json:"note"`
	Proxy           bool                 `json:"proxy"`
	ReceivedAt      string               `json:"received_at"` // proxy only; "" = not recorded
	ReceivedMethod  string               `json:"received_method"`
	CreatedAt       string               `json:"created_at"`
	Files           []submissionFileJSON `json:"files"`
	Links           []submissionLinkJSON `json:"links"`
}

func toSubmissionJSON(v model.Submission) submissionJSON {
	out := submissionJSON{ID: v.ID, CaseRecipientID: v.CaseRecipientID, Version: v.Version, SubmittedBy: v.SubmittedBy, SubmittedByName: v.SubmittedByName, Note: v.Note, Proxy: v.Proxy, ReceivedAt: formatTimeJSON(v.ReceivedAt), ReceivedMethod: v.ReceivedMethod, CreatedAt: formatTimeJSON(v.CreatedAt), Files: []submissionFileJSON{}, Links: []submissionLinkJSON{}}
	for _, f := range v.Files {
		out.Files = append(out.Files, submissionFileJSON{f.ID, f.FileName, f.ContentType, f.Size, f.StorageName, f.SHA256, f.Carried, toHidingJSON(f.AccidentHiding)})
	}
	for _, l := range v.Links {
		out.Links = append(out.Links, toReferenceJSON(l.ID, l.ExternalFileReference, l.Carried, l.AccidentHiding))
	}
	return out
}
func submissionJSONs(c model.Case, recipients []model.Recipient, all []model.Submission, user model.User) []submissionJSON {
	out := []submissionJSON{}
	by := visibleSubmissions(c, recipients, all, user)
	for _, rec := range recipients {
		for _, v := range by[rec.ID] {
			out = append(out, toSubmissionJSON(v))
		}
	}
	return out
}

// Form versions (0022). A legacy baseline has no actor or time:
// exported as such, never dressed up. Source IP is in no export —
// it is the admin audit screen's alone.
type formSubmissionJSON struct {
	ID               int64             `json:"id"`
	CaseRecipientID  int64             `json:"case_recipient_id"`
	Version          int               `json:"version"`
	SubmittedBy      int64             `json:"submitted_by_user_id"`
	SubmittedByName  string            `json:"submitted_by_name"`
	Proxy            bool              `json:"proxy"`
	ReceivedAt       string            `json:"received_at"`
	ReceivedMethod   string            `json:"received_method"`
	CorrectionReason string            `json:"correction_reason"`
	Legacy           bool              `json:"legacy_baseline"`
	CreatedAt        string            `json:"created_at"`
	Values           map[string]string `json:"values_by_question_id"`
}

func toFormSubmissionJSON(v model.FormSubmission) formSubmissionJSON {
	out := formSubmissionJSON{ID: v.ID, CaseRecipientID: v.CaseRecipientID, Version: v.Version,
		SubmittedBy: v.SubmittedBy, SubmittedByName: v.SubmittedByName, Proxy: v.Proxy,
		ReceivedAt: formatTimeJSON(v.ReceivedAt), ReceivedMethod: v.ReceivedMethod,
		CorrectionReason: v.CorrectionReason, Legacy: v.Legacy, CreatedAt: formatTimeJSON(v.CreatedAt),
		Values: map[string]string{}}
	for qid, val := range v.Values {
		out.Values[fmt.Sprint(qid)] = val
	}
	return out
}

func formSubmissionJSONs(c model.Case, recipients []model.Recipient, all []model.FormSubmission, user model.User) []formSubmissionJSON {
	out := []formSubmissionJSON{}
	by := visibleFormSubmissions(c, recipients, all, user)
	for _, rec := range recipients {
		for _, v := range by[rec.ID] {
			out = append(out, toFormSubmissionJSON(v))
		}
	}
	return out
}

// Final external submission (0022): fact for case viewers, contents
// for the consolidating unit alone.
type finalSubmissionJSON struct {
	ID             int64                `json:"id"`
	CaseID         int64                `json:"case_id"`
	Version        int                  `json:"version"`
	SubmittedAt    string               `json:"submitted_at"`
	Method         string               `json:"method"`
	MethodLabel    string               `json:"method_label"`
	DocNumber      string               `json:"doc_number"`
	Note           string               `json:"note,omitempty"`
	RecordedBy     int64                `json:"recorded_by_user_id"`
	RecordedByName string               `json:"recorded_by_name"`
	CreatedAt      string               `json:"created_at"`
	Files          []submissionFileJSON `json:"files"`
	Links          []submissionLinkJSON `json:"links"`
}

func finalSubmissionJSONs(c model.Case, all []model.FinalSubmission, user model.User) []finalSubmissionJSON {
	out := []finalSubmissionJSON{}
	for _, v := range finalViews(c, all, user) {
		j := finalSubmissionJSON{ID: v.ID, CaseID: v.CaseID, Version: v.Version,
			SubmittedAt: formatTimeJSON(v.SubmittedAt), Method: v.Method, MethodLabel: v.MethodLabel(),
			DocNumber: v.DocNumber, Note: v.Note, RecordedBy: v.RecordedBy, RecordedByName: v.RecordedByName,
			CreatedAt: formatTimeJSON(v.CreatedAt), Files: []submissionFileJSON{}, Links: []submissionLinkJSON{}}
		for _, f := range v.Files {
			j.Files = append(j.Files, submissionFileJSON{f.ID, f.FileName, f.ContentType, f.Size, f.StorageName, f.SHA256, false, toHidingJSON(f.AccidentHiding)})
		}
		for _, l := range v.Links {
			j.Links = append(j.Links, toReferenceJSON(l.ID, l.ExternalFileReference, false, l.AccidentHiding))
		}
		out = append(out, j)
	}
	return out
}

type commentJSON struct {
	ID          int64  `json:"id"`
	CaseID      int64  `json:"case_id"`
	AuthorID    int64  `json:"author_user_id"`
	AuthorName  string `json:"author_name"`
	Body        string `json:"body"`
	Kind        string `json:"kind"`                        // comment / notice （共通連絡）
	RecipientID int64  `json:"case_recipient_id,omitempty"` // Q&A thread; case ZIP only
	CreatedAt   string `json:"created_at"`
	hidingJSON
}

type auditJSON struct {
	ID         int64  `json:"id"`
	ActorID    int64  `json:"actor_user_id"`
	ActorName  string `json:"actor_name"`
	Action     string `json:"action"`
	EntityType string `json:"entity_type"`
	EntityID   int64  `json:"entity_id"`
	Detail     string `json:"detail"`
	CreatedAt  string `json:"created_at"`
}

func toOrgJSON(o model.Organization, histories map[int64][]model.OrganizationNameHistory) orgJSON {
	out := orgJSON{ID: o.ID, Name: o.Name, Code: o.Code, Kind: o.Kind, ParentID: o.ParentID, SortOrder: o.SortOrder, Active: o.Active, Path: o.DisplayName(), CreatedAt: formatTimeJSON(o.CreatedAt),
		SuccessorOrgID: o.SuccessorOrgID, SuccessorName: o.SuccessorName,
		ActivatedAt: formatTimeJSON(o.ActivatedAt), DeactivatedAt: formatTimeJSON(o.DeactivatedAt),
		FormerNames: []formerNameJSON{}}
	for _, h := range histories[o.ID] {
		out.FormerNames = append(out.FormerNames, formerNameJSON{OldName: h.OldName, OldPath: h.OldPath,
			NewName: h.NewName, ChangedBy: h.ChangedBy, ChangedByName: h.ChangedByName,
			ChangedAt: formatTimeJSON(h.ChangedAt)})
	}
	return out
}

func toUserJSON(u model.User) userJSON {
	return userJSON{ID: u.ID, OrgID: u.OrgID, Name: u.Name, Role: model.EffectiveRole(u.Role),
		CreatedAt: formatTimeJSON(u.CreatedAt)}
}

func toCaseJSON(c model.Case) caseJSON {
	return caseJSON{
		ID: c.ID, UID: c.UID(), Direction: c.Direction, Kind: c.Kind, KindLabel: c.KindLabel(), OwnerOrgID: c.OwnerOrgID, OwnerOrgName: c.OwnerOrgName, SenderOrgKind: c.SenderOrgKind, InternalDeadline: c.InternalDeadline, ResponseMethod: c.ResponseMethod, ResponseLabel: c.ResponseMethodLabel(), Title: c.Title, Description: c.Description,
		SenderOrgID: c.SenderOrgID, SenderOrgName: c.SenderOrgName,
		OwnerUserID: c.OwnerUserID, OwnerName: c.OwnerName,
		Deadline: c.Deadline, Status: c.Status,
		RecipientTotal: c.RecipientTotal, RecipientDone: c.RecipientDone,
		CreatedAt: formatTimeJSON(c.CreatedAt), UpdatedAt: formatTimeJSON(c.UpdatedAt),
		Basis: c.Basis, DocNumber: c.DocNumber, SentDate: c.SentDate,
		ApproverUserID: c.ApproverUserID, ApproverName: c.ApproverName,
		PreviousCaseID: c.PreviousCaseID, SeriesID: c.SeriesID, IsPeriodic: c.IsPeriodic, Cadence: c.EffectiveCadence(), CadenceLabel: c.CadenceLabel(),
		StatusReason: c.StatusReason, StatusSetBy: c.StatusSetBy, StatusSetByName: c.StatusSetByName, StatusSetAt: formatTimeJSON(c.StatusSetAt),
		RecipientApplicable: c.ApplicableRecipients(), ProgressUnsubmitted: c.ProgressUnsubmitted, ProgressSubmitted: c.ProgressSubmitted,
		ProgressReviewing: c.ProgressReviewing, ProgressReturned: c.ProgressReturned, ProgressCompleted: c.ProgressCompleted,
		ProgressNotApplicable: c.ProgressNotApplicable, ProgressExcluded: c.ProgressExcluded,
		DeadlineTime: c.DeadlineTime, InternalDeadlineTime: c.InternalDeadlineTime, LinksAllowed: c.LinksAllowed, FileHandoff: c.FileHandoff, FileHandoffLabel: c.FileHandoffLabel(),
		RetentionReviewDate: c.RetentionReviewDate, HoldKind: c.HoldKind, HoldKindLabel: c.HoldLabel(),
		HoldReason: c.HoldReason, HoldPlacedBy: c.HoldPlacedBy, HoldPlacedByName: c.HoldPlacedByName,
		HoldPlacedAt: formatTimeJSON(c.HoldPlacedAt), Archived: c.IsArchived(),
		ArchivedAt: formatTimeJSON(c.ArchivedAt), ArchivedBy: c.ArchivedBy, ArchivedByName: c.ArchivedByName,
	}
}

func caseJSONVisible(c model.Case, visible map[int64]bool, viewerOrgID int64) caseJSON {
	out := toCaseJSON(c)
	if !c.OwnedByOrg(viewerOrgID) {
		out.HoldReason = ""
	}
	if !visible[c.PreviousCaseID] {
		out.PreviousCaseID = 0
	}
	if !visible[c.SeriesID] {
		out.SeriesID = 0
	}
	out.UID = exportCaseUID(c, visible)
	return out
}

// exportCaseUID keeps an exported UID consistent with linkage
// masking. If the series-root case is not visible, its ID is not
// disclosed through the UID either; a periodic case falls back to
// its own ID in the P part, so periodicity remains clear without
// revealing an invisible edition. This can differ from the in-app
// UID only in that masked case.
func exportCaseUID(c model.Case, visible map[int64]bool) string {
	if c.SeriesID != 0 && !visible[c.SeriesID] {
		c.IsPeriodic = c.IsPeriodicCase()
		c.SeriesID = 0
		c.PreviousCaseID = 0
	}
	return c.UID()
}
func toRecipientJSON(r model.Recipient) recipientJSON {
	return recipientJSON{
		ID: r.ID, CaseID: r.CaseID, OrgID: r.OrgID, OrgName: r.OrgName, OrgKind: r.OrgKind, OrgActive: r.OrgActive, ProxyEntry: r.OrgKind == model.OrgKindExternal,
		AssignedUserID: r.AssignedUserID, AssignedUserName: r.AssignedUserName,
		Status: r.Status, StatusReason: r.StatusReason, StatusSetBy: r.StatusSetBy, StatusSetByName: r.StatusSetByName, StatusSetAt: formatTimeJSON(r.StatusSetAt), RespondedAt: r.RespondedAt,
		CreatedAt: formatTimeJSON(r.CreatedAt), UpdatedAt: formatTimeJSON(r.UpdatedAt),
		DeadlineOverride: r.DeadlineOverride, DeadlineOverrideTime: r.DeadlineOverrideTime,
		DeadlineOverrideReason: r.DeadlineOverrideReason, DeadlineOverrideSetBy: r.DeadlineOverrideSetBy,
		DeadlineOverrideByName: r.DeadlineOverrideByName, DeadlineOverrideSetAt: formatTimeJSON(r.DeadlineOverrideSetAt),
	}
}

func toQuestionJSON(q model.Question) questionJSON {
	return questionJSON{ID: q.ID, CaseID: q.CaseID, Position: q.Position, Label: q.Label,
		Type: q.Type, Options: q.Options, Required: q.Required,
		Section: q.Section, HelpText: q.HelpText, Example: q.Example, Unit: q.Unit,
		DecimalPlaces: q.DecimalPlaces, MinValue: q.MinValue, MaxValue: q.MaxValue}
}

func toAnswerJSON(a model.Answer) answerJSON {
	return answerJSON{ID: a.ID, CaseRecipientID: a.CaseRecipientID, QuestionID: a.QuestionID,
		Value: a.Value, UpdatedAt: formatTimeJSON(a.UpdatedAt)}
}

// toAnswerJSONForViewer converts an answer for an export made by a
// user of viewerOrgID, attaching the draft value only when the
// answer belongs to the viewer's own organization (Q-06, U-03).
// recipientOrg maps recipient ID -> organization ID.
func toAnswerJSONForViewer(a model.Answer, recipientOrg map[int64]int64, viewerOrgID int64) answerJSON {
	out := toAnswerJSON(a)
	if a.HasDraft && recipientOrg[a.CaseRecipientID] == viewerOrgID {
		dv := a.DraftValue
		out.DraftValue = &dv
	}
	return out
}

func toCommentJSON(c model.Comment) commentJSON {
	return commentJSON{ID: c.ID, CaseID: c.CaseID, AuthorID: c.AuthorID, AuthorName: c.AuthorName,
		Body: c.Body, Kind: c.Kind, RecipientID: c.RecipientID, CreatedAt: formatTimeJSON(c.CreatedAt), hidingJSON: toHidingJSON(c.AccidentHiding)}
}

func toAuditJSON(e model.AuditEntry) auditJSON {
	e = sanitizeAuditEntry(e, nil)
	return auditJSON{ID: e.ID, ActorID: e.ActorUserID, ActorName: e.ActorName, Action: e.Action,
		EntityType: e.EntityType, EntityID: e.EntityID, Detail: e.Detail,
		CreatedAt: formatTimeJSON(e.CreatedAt)}
}

// --- Download helpers ----------------------------------------------------

func writeJSONDownload(w http.ResponseWriter, filename string, v any) {
	body, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fail(w, http.StatusInternalServerError, "JSONの生成に失敗しました")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// csvEncoding returns "sjis" when ?enc=sjis / ?enc=shift_jis is
// requested, and "utf8" otherwise.
func csvEncoding(r *http.Request) string {
	switch strings.ToLower(r.URL.Query().Get("enc")) {
	case "sjis", "shift_jis", "shift-jis":
		return "sjis"
	}
	return "utf8"
}

// writeCSVDownload encodes rows as CSV and sends them as a download
// in the requested character encoding. UTF-8 output carries a BOM so
// that Excel detects the encoding correctly; lines are CRLF.
func writeCSVDownload(w http.ResponseWriter, r *http.Request, filename string, rows [][]string) {
	var buf bytes.Buffer
	cw := csv.NewWriter(&buf)
	cw.UseCRLF = true
	for _, row := range rows {
		if err := cw.Write(safeCSVRow(row)); err != nil {
			fail(w, http.StatusInternalServerError, "CSVの生成に失敗しました")
			return
		}
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		fail(w, http.StatusInternalServerError, "CSVの生成に失敗しました")
		return
	}
	body := buf.Bytes()
	if csvEncoding(r) == "sjis" {
		converted, _, err := transform.String(japanese.ShiftJIS.NewEncoder(), string(body))
		if err != nil {
			fail(w, http.StatusInternalServerError, "Shift_JISへの変換に失敗しました")
			return
		}
		body = []byte(converted)
		w.Header().Set("Content-Type", "text/csv; charset=shift_jis")
	} else {
		body = append([]byte{0xEF, 0xBB, 0xBF}, body...)
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// --- Full-data JSON export -------------------------------------------------

// fullExport is the format's shape in one place; the handler
// streams it (streamFullExport) instead of building it.
type fullExport struct {
	Format           string                `json:"format"`
	Version          int                   `json:"version"`
	ExportedAt       string                `json:"exported_at"`
	Organizations    []orgJSON             `json:"organizations"`
	Users            []userJSON            `json:"users"`
	Cases            []caseJSON            `json:"cases"`
	Recipients       []recipientJSON       `json:"recipients"`
	Questions        []questionJSON        `json:"questions"`
	Answers          []answerJSON          `json:"answers"`
	Comments         []commentJSON         `json:"comments"`
	Attachments      []attachmentJSON      `json:"attachments"`
	Submissions      []submissionJSON      `json:"submissions"`
	FormSubmissions  []formSubmissionJSON  `json:"form_submissions"`
	FinalSubmissions []finalSubmissionJSON `json:"final_submissions"`
	AuditLog         []auditJSON           `json:"audit_log"`
}

// exportSection is one array of the full export. load queries its
// rows and emits DTOs one at a time; it is run twice — once before
// any header is sent, to validate every query and collect the user
// IDs the rows reference (the users array comes second in the
// format), and once to stream. Each run's list is discarded before
// the next section, so peak memory is the largest single section
// plus the case/recipient scope, never the whole export, its JSON
// bytes, or a re-marshal of it. The two runs are not one snapshot
// (the old in-memory export was not either): a write landing
// between them can appear in a later section, or reference a user
// the users array lacks. Backup, not export, is the snapshot tool.
type exportSection struct {
	key    string
	errMsg string
	load   func(emit func(any) error) error
}

// streamFullExport writes the full export to w section by section,
// item by item, byte-for-byte as json.MarshalIndent(fullExport)
// would (a test holds it to that). An error after the first write
// leaves truncated JSON — there is no status left to send — which
// is why the handler validates every section first.
func streamFullExport(w io.Writer, exportedAt string, sections []exportSection) error {
	if _, err := fmt.Fprintf(w, "{\n  \"format\": \"shokai-full-export\",\n  \"version\": %d,\n  \"exported_at\": %q",
		exportFormatVersion, exportedAt); err != nil {
		return err
	}
	for _, sec := range sections {
		if _, err := fmt.Fprintf(w, ",\n  %q: [", sec.key); err != nil {
			return err
		}
		first := true
		err := sec.load(func(item any) error {
			body, err := json.MarshalIndent(item, "    ", "  ")
			if err != nil {
				return err
			}
			sep := "\n    "
			if !first {
				sep = ",\n    "
			}
			first = false
			if _, err := io.WriteString(w, sep); err != nil {
				return err
			}
			_, err = w.Write(body)
			return err
		})
		if err != nil {
			return err
		}
		close := "]"
		if !first {
			close = "\n  ]"
		}
		if _, err := io.WriteString(w, close); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "\n}")
	return err
}

func (srv *Server) exportAllJSON(w http.ResponseWriter, r *http.Request) {
	release, ok := acquireHeavyExport(w)
	if !ok {
		return
	}
	defer release()
	user := currentUser(r)

	// The full export is scoped by the same U-03 visibility rule as
	// every other read path (visibility.go): the export contains
	// only the cases visible to the exporting user's organization,
	// the data hanging off those cases, and the organizations and
	// users involved in them. There is no administrator exception —
	// 管理者 follows the same organization scope (architecture
	// §3.2). Audit entries are limited to events recorded against
	// the visible cases.
	cases, err := srv.store.ListCases("", user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "案件の取得に失敗しました")
		return
	}
	visibleCases := make(map[int64]bool, len(cases))
	involvedOrgs := map[int64]bool{user.OrgID: true}
	for _, c := range cases {
		visibleCases[c.ID] = true
		involvedOrgs[c.SenderOrgID] = true
		involvedOrgs[c.OwnerOrgID] = true
	}
	recipients, err := srv.store.ListAllRecipients(user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "宛先の取得に失敗しました")
		return
	}
	visibleRecipients := make(map[int64]bool, len(recipients))
	recipientOrg := make(map[int64]int64, len(recipients))
	recipientCase := make(map[int64]int64, len(recipients))
	recipientsByCase := map[int64][]model.Recipient{}
	kept := recipients[:0]
	for _, rcp := range recipients {
		if !visibleCases[rcp.CaseID] {
			continue
		}
		visibleRecipients[rcp.ID] = true
		recipientOrg[rcp.ID] = rcp.OrgID
		recipientCase[rcp.ID] = rcp.CaseID
		recipientsByCase[rcp.CaseID] = append(recipientsByCase[rcp.CaseID], rcp)
		involvedOrgs[rcp.OrgID] = true
		kept = append(kept, rcp)
	}
	recipients = kept

	orgs, err := srv.store.ListOrganizations()
	if err != nil {
		fail(w, http.StatusInternalServerError, "組織の取得に失敗しました")
		return
	}
	histories, err := srv.store.OrganizationNameHistories()
	if err != nil {
		fail(w, http.StatusInternalServerError, "組織の取得に失敗しました")
		return
	}
	var orgDTOs []orgJSON
	for _, o := range orgs {
		if involvedOrgs[o.ID] {
			orgDTOs = append(orgDTOs, toOrgJSON(o, histories))
		}
	}
	users, err := srv.store.ListUsers()
	if err != nil {
		fail(w, http.StatusInternalServerError, "利用者の取得に失敗しました")
		return
	}

	// Sections after users, in format order. Each load re-queries
	// and filters exactly as the in-memory export did.
	rest := []exportSection{
		{"cases", "案件の取得に失敗しました", func(emit func(any) error) error {
			for _, c := range cases {
				if err := emit(caseJSONVisible(c, visibleCases, user.OrgID)); err != nil {
					return err
				}
			}
			return nil
		}},
		{"recipients", "宛先の取得に失敗しました", func(emit func(any) error) error {
			for _, rcp := range recipients {
				if err := emit(toRecipientJSON(rcp)); err != nil {
					return err
				}
			}
			return nil
		}},
		{"questions", "調査項目の取得に失敗しました", func(emit func(any) error) error {
			rows, err := srv.store.ListAllQuestions(user.OrgID, user.ID)
			if err != nil {
				return err
			}
			for _, q := range rows {
				if visibleCases[q.CaseID] {
					if err := emit(toQuestionJSON(q)); err != nil {
						return err
					}
				}
			}
			return nil
		}},
		{"answers", "回答の取得に失敗しました", func(emit func(any) error) error {
			rows, err := srv.store.ListAllAnswers(user.OrgID, user.ID)
			if err != nil {
				return err
			}
			for _, a := range rows {
				if visibleRecipients[a.CaseRecipientID] {
					if err := emit(toAnswerJSONForViewer(a, recipientOrg, user.OrgID)); err != nil {
						return err
					}
				}
			}
			return nil
		}},
		// Case-level comments only. Recipient-specific Q&A threads are
		// private to their two organizations and are not exported here.
		{"comments", "コメントの取得に失敗しました", func(emit func(any) error) error {
			rows, err := srv.store.ListAllCaseComments(user.OrgID, user.ID)
			if err != nil {
				return err
			}
			for _, cm := range rows {
				if visibleCases[cm.CaseID] {
					if err := emit(toCommentJSON(cm)); err != nil {
						return err
					}
				}
			}
			return nil
		}},
		{"attachments", "添付ファイルの取得に失敗しました", func(emit func(any) error) error {
			rows, err := srv.store.ListAllAttachments(user.OrgID, user.ID)
			if err != nil {
				return err
			}
			for _, a := range rows {
				if visibleCases[a.CaseID] {
					if err := emit(toAttachmentJSON(a)); err != nil {
						return err
					}
				}
			}
			return nil
		}},
		{"submissions", "提出物の取得に失敗しました", func(emit func(any) error) error {
			all, err := srv.store.ListAllSubmissions(user.OrgID, user.ID)
			if err != nil {
				return err
			}
			byCase := map[int64][]model.Submission{}
			for _, v := range all {
				byCase[recipientCase[v.CaseRecipientID]] = append(byCase[recipientCase[v.CaseRecipientID]], v)
			}
			for _, c := range cases {
				for _, dto := range submissionJSONs(c, recipientsByCase[c.ID], byCase[c.ID], user) {
					if err := emit(dto); err != nil {
						return err
					}
				}
			}
			return nil
		}},
		{"form_submissions", "提出物の取得に失敗しました", func(emit func(any) error) error {
			all, err := srv.store.ListAllFormSubmissions(user.OrgID, user.ID)
			if err != nil {
				return err
			}
			byCase := map[int64][]model.FormSubmission{}
			for _, v := range all {
				byCase[recipientCase[v.CaseRecipientID]] = append(byCase[recipientCase[v.CaseRecipientID]], v)
			}
			for _, c := range cases {
				for _, dto := range formSubmissionJSONs(c, recipientsByCase[c.ID], byCase[c.ID], user) {
					if err := emit(dto); err != nil {
						return err
					}
				}
			}
			return nil
		}},
		{"final_submissions", "提出物の取得に失敗しました", func(emit func(any) error) error {
			all, err := srv.store.ListAllFinalSubmissions(user.OrgID, user.ID)
			if err != nil {
				return err
			}
			byCase := map[int64][]model.FinalSubmission{}
			for _, v := range all {
				byCase[v.CaseID] = append(byCase[v.CaseID], v)
			}
			for _, c := range cases {
				for _, dto := range finalSubmissionJSONs(c, byCase[c.ID], user) {
					if err := emit(dto); err != nil {
						return err
					}
				}
			}
			return nil
		}},
		{"audit_log", "監査ログの取得に失敗しました", func(emit func(any) error) error {
			logs, err := srv.store.ListAllAuditEntries(user.OrgID, user.ID)
			if err != nil {
				return err
			}
			for _, e := range srv.sanitizeAuditEntries(logs) {
				if e.EntityType == "case" && visibleCases[e.EntityID] {
					if err := emit(toAuditJSON(e)); err != nil {
						return err
					}
				}
			}
			return nil
		}},
	}

	// Validation pass, before any header: every query must succeed,
	// and the referenced user IDs are collected per item (only users
	// actually referenced by exported rows, plus the exporter;
	// login/email omitted).
	refs := map[int64]bool{user.ID: true}
	collect := func(item any) error {
		for id := range referencedUserIDs(item) {
			refs[id] = true
		}
		return nil
	}
	for _, dto := range orgDTOs {
		_ = collect(dto)
	}
	for _, sec := range rest {
		if err := sec.load(collect); err != nil {
			fail(w, http.StatusInternalServerError, sec.errMsg)
			return
		}
	}
	var userDTOs []userJSON
	for _, u := range users {
		if refs[u.ID] {
			userDTOs = append(userDTOs, toUserJSON(u))
		}
	}
	// The export itself is audited before anything is sent: if that
	// row cannot be written, no data leaves.
	if err := srv.store.Audit(user.ID, "export.full_json", "export", 0, "全データJSONエクスポートを実行"); err != nil {
		fail(w, http.StatusInternalServerError, "監査ログの記録に失敗したため、エクスポートしていません")
		return
	}
	sections := append([]exportSection{
		{"organizations", "", func(emit func(any) error) error {
			for _, dto := range orgDTOs {
				if err := emit(dto); err != nil {
					return err
				}
			}
			return nil
		}},
		{"users", "", func(emit func(any) error) error {
			for _, dto := range userDTOs {
				if err := emit(dto); err != nil {
					return err
				}
			}
			return nil
		}},
	}, rest...)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="shokai-export.json"`)
	w.WriteHeader(http.StatusOK)
	if err := streamFullExport(w, time.Now().UTC().Format(time.RFC3339), sections); err != nil {
		// Headers are gone; the client holds truncated, invalid JSON
		// rather than a silently short export. Say so in the log.
		log.Printf("ERROR full JSON export truncated mid-stream: %v", err)
	}
}

// --- Case package JSON (E-01) ----------------------------------------------

type casePackage struct {
	Format           string                `json:"format"`
	Version          int                   `json:"version"`
	ExportedAt       string                `json:"exported_at"`
	Case             caseJSON              `json:"case"`
	Questions        []questionJSON        `json:"questions"`
	Recipients       []recipientJSON       `json:"recipients"`
	Answers          []answerJSON          `json:"answers"`
	Comments         []commentJSON         `json:"comments"`
	Attachments      []attachmentJSON      `json:"attachments"`
	Submissions      []submissionJSON      `json:"submissions"`
	FormSubmissions  []formSubmissionJSON  `json:"form_submissions"`
	FinalSubmissions []finalSubmissionJSON `json:"final_submissions"`
	History          []auditJSON           `json:"history"`
	Organizations    []orgJSON             `json:"organizations"`
}

func (srv *Server) exportCasePackageJSON(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	c, err := srv.store.GetCaseVisible(id, currentUser(r).OrgID, currentUser(r).ID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	questions, err := srv.store.ListQuestions(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "調査項目の取得に失敗しました")
		return
	}
	recipients, err := srv.store.ListRecipients(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "宛先の取得に失敗しました")
		return
	}
	answers, err := srv.store.CaseAnswers(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "回答の取得に失敗しました")
		return
	}
	drafts, err := srv.store.CaseDraftAnswers(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "下書きの取得に失敗しました")
		return
	}
	comments, err := srv.store.ListComments(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "コメントの取得に失敗しました")
		return
	}
	attachments, err := srv.store.ListAttachmentsAll(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "添付ファイルの取得に失敗しました")
		return
	}
	logs, err := srv.store.ListAuditForCase(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "履歴の取得に失敗しました")
		return
	}

	visible := map[int64]bool{c.ID: true}
	for _, id := range []int64{c.PreviousCaseID, c.SeriesID} {
		if id > 0 {
			if ok, _ := srv.store.CaseVisibleTo(id, currentUser(r).OrgID, currentUser(r).ID); ok {
				visible[id] = true
			}
		}
	}
	pkg := casePackage{
		Format:      "shokai-case-package",
		Version:     exportFormatVersion,
		ExportedAt:  time.Now().UTC().Format(time.RFC3339),
		Case:        caseJSONVisible(c, visible, currentUser(r).OrgID),
		Questions:   make([]questionJSON, 0, len(questions)),
		Recipients:  make([]recipientJSON, 0, len(recipients)),
		Answers:     make([]answerJSON, 0, len(answers)),
		Comments:    make([]commentJSON, 0, len(comments)),
		Attachments: make([]attachmentJSON, 0, len(attachments)),
		History:     make([]auditJSON, 0, len(logs)),
	}
	recipientOrg := make(map[int64]int64, len(recipients))
	for _, q := range questions {
		pkg.Questions = append(pkg.Questions, toQuestionJSON(q))
	}
	for _, rcp := range recipients {
		recipientOrg[rcp.ID] = rcp.OrgID
		pkg.Recipients = append(pkg.Recipients, toRecipientJSON(rcp))
	}
	viewerOrgID := currentUser(r).OrgID
	for _, a := range answers {
		// Drafts ride along only in the answering organization's own
		// export (Q-06, U-03); everyone else gets submitted values.
		if recipientOrg[a.CaseRecipientID] == viewerOrgID {
			if dv, ok := drafts[a.CaseRecipientID][a.QuestionID]; ok {
				a.DraftValue = dv
				a.HasDraft = true
			}
		}
		pkg.Answers = append(pkg.Answers, toAnswerJSONForViewer(a, recipientOrg, viewerOrgID))
	}
	for _, cm := range comments {
		pkg.Comments = append(pkg.Comments, toCommentJSON(cm))
	}
	for _, a := range attachments {
		pkg.Attachments = append(pkg.Attachments, toAttachmentJSON(a))
	}
	allSubs, _ := srv.store.ListSubmissionsForCase(id)
	pkg.Submissions = submissionJSONs(c, recipients, allSubs, currentUser(r))
	allForms, _ := srv.store.ListFormSubmissionsForCase(id)
	pkg.FormSubmissions = formSubmissionJSONs(c, recipients, allForms, currentUser(r))
	allFinals, _ := srv.store.ListFinalSubmissions(id)
	pkg.FinalSubmissions = finalSubmissionJSONs(c, allFinals, currentUser(r))
	for _, e := range srv.sanitizeAuditEntries(logs) {
		pkg.History = append(pkg.History, toAuditJSON(e))
	}

	orgs, _ := srv.store.ListOrganizations()
	histories, _ := srv.store.OrganizationNameHistories()
	want := map[int64]bool{c.SenderOrgID: true, c.OwnerOrgID: true}
	for _, rcp := range recipients {
		want[rcp.OrgID] = true
	}
	for _, o := range orgs {
		if want[o.ID] {
			pkg.Organizations = append(pkg.Organizations, toOrgJSON(o, histories))
		}
	}
	user := currentUser(r)
	_ = srv.store.Audit(user.ID, "export.case_package", "case", id,
		fmt.Sprintf("案件パッケージJSONをエクスポート（%s）", c.Title))
	writeJSONDownload(w, fmt.Sprintf("shokai-case-%d.json", id), pkg)
}

// --- Case list CSV -----------------------------------------------------------

func (srv *Server) exportCasesCSV(w http.ResponseWriter, r *http.Request) {
	// A whole-ledger list plus a second visible set, built in
	// memory: it belongs behind the same semaphore as the other
	// large exports, not beside them unlimited.
	release, ok := acquireHeavyExport(w)
	if !ok {
		return
	}
	defer release()
	dir := r.URL.Query().Get("direction")
	if dir != model.DirectionOutgoing && dir != model.DirectionIncoming {
		dir = ""
	}
	user := currentUser(r)
	kind := r.URL.Query().Get("kind")
	// The case list's own link carries filtered=1 and every
	// condition on screen, so the CSV is the list the person is
	// looking at. A bare request keeps the old whole-set meaning.
	filter := store.CaseFilter{Direction: dir, Kind: kind, Archived: "all"}
	if r.URL.Query().Get("filtered") == "1" {
		filter = caseFilterFromValues(r.URL.Query())
		if store.ValidateSearchQuery(filter.Query) != nil {
			fail(w, http.StatusBadRequest, "検索語が長すぎます（500文字・8語まで）")
			return
		}
	}
	cases, err := srv.store.SearchCases(filter, user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "案件一覧の取得に失敗しました")
		return
	}
	allVisible, _ := srv.store.ListCases("", user.OrgID, user.ID)
	visible := map[int64]bool{}
	for _, c := range allVisible {
		visible[c.ID] = true
	}
	rows := [][]string{
		{"案件ID", "UID", "種類", "回答方法", "件名", "説明", "発出元", "取りまとめ部署", "担当者", "内部期限", "回答・提出期限", "ステータス",
			"宛先数", "提出済み数（確認中・完了を含む）", "作成日時", "更新日時",
			"文書・依頼番号", "根拠・参考", "発出日", "承認者（記録）", "定期区分", "前回案件ID", "シリーズID", "ステータス理由", "対象担当先数", "該当なし数", "対象外数", "進捗内訳", "ファイルの受け渡し", "ファイル受け渡しコード", "保持見直し日", "ホールド", "アーカイブ日時", "アーカイブした人"},
	}
	for _, c := range cases {
		rows = append(rows, []string{
			fmt.Sprint(c.ID),
			exportCaseUID(c, visible),
			c.KindLabel(), c.ResponseMethodLabel(),
			c.Title,
			c.Description,
			c.SenderOrgName, c.OwnerOrgName, c.OwnerName, c.InternalDeadline, c.Deadline,
			model.CaseStatusLabel(c.Direction, c.Status),
			fmt.Sprint(c.RecipientTotal),
			fmt.Sprint(c.RecipientDone),
			formatTimeCSV(c.CreatedAt),
			formatTimeCSV(c.UpdatedAt),
			c.DocNumber,
			c.Basis,
			c.SentDate,
			c.ApproverName,
			c.CadenceLabel(),
			visibleID(c.PreviousCaseID, visible), visibleID(c.SeriesID, visible),
			c.StatusReason, fmt.Sprint(c.ApplicableRecipients()), fmt.Sprint(c.ProgressNotApplicable),
			fmt.Sprint(c.ProgressExcluded), c.ProgressBreakdown(), c.FileHandoffLabel(), c.FileHandoff,
			c.RetentionReviewDate, c.HoldLabel(), formatTimeCSV(c.ArchivedAt), c.ArchivedByName,
		})
	}
	_ = srv.store.Audit(user.ID, "export.cases_csv", "export", 0,
		fmt.Sprintf("案件一覧CSVをエクスポート（%d件）", len(cases)))
	writeCSVDownload(w, r, "shokai-cases.csv", rows)
}

func visibleID(id int64, visible map[int64]bool) string {
	if visible[id] {
		return fmt.Sprint(id)
	}
	return ""
}

// --- Per-case answers CSV ----------------------------------------------------

// exportCaseAnswersCSV exports one case's answers as CSV.
//
// Matrix format (default): one row per recipient, one column per
// question — the same shape as the aggregation screen.
// Long format (?format=long): one row per (recipient, question)
// pair, with an empty value for pairs not yet answered.
func (srv *Server) exportCaseAnswersCSV(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	c, err := srv.store.GetCaseVisible(id, currentUser(r).OrgID, currentUser(r).ID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	questions, err := srv.store.ListQuestions(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "調査項目の取得に失敗しました")
		return
	}
	recipients, err := srv.store.ListRecipients(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "宛先の取得に失敗しました")
		return
	}
	answers, err := srv.store.CaseAnswers(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "回答の取得に失敗しました")
		return
	}
	if !c.IsForm() {
		user := currentUser(r)
		all, _ := srv.store.ListSubmissionsForCase(id)
		by := visibleSubmissions(c, recipients, all, user)
		rows := [][]string{{"UID", "種類", "回答方法", "担当部署・外部組織", "ステータス", "版", "提出者・登録者", "提出・登録日時", "代理記録", "メモ", "種別", "ファイル名・保存先", "表示名", "サイズ", "SHA-256", "ステータス理由", "受領日時", "受領手段", "前版から引き継ぎ", "経路", "文書・受付番号", "保存先", "参照の備考", "実体"}}
		for _, rec := range recipients {
			subs := by[rec.ID]
			if len(subs) == 0 {
				rows = append(rows, []string{c.UID(), c.KindLabel(), c.ResponseMethodLabel(), rec.OrgName, model.RecipientStatusLabel(rec.Status), "", "", "", "", "", "", "", "", "", "", rec.StatusReason, "", "", "", "", "", "", "", ""})
				continue
			}
			for _, v := range subs {
				base := []string{c.UID(), c.KindLabel(), c.ResponseMethodLabel(), rec.OrgName, model.RecipientStatusLabel(rec.Status), fmt.Sprint(v.Version), v.SubmittedByName, formatTimeCSV(v.CreatedAt), map[bool]string{true: "代理記録", false: ""}[v.Proxy], v.Note}
				for _, f := range v.Files {
					if f.IsHidden() {
						rows = append(rows, append(append([]string{}, base...), "ファイル（"+hiddenText(f.AccidentHiding)+"）", "", "", "", "", rec.StatusReason, formatTimeCSV(v.ReceivedAt), v.ReceivedMethodLabel(), "", "", "", "", "", ""))
						continue
					}
					rows = append(rows, append(append([]string{}, base...), "ファイル", f.FileName, "", fmt.Sprint(f.Size), f.SHA256, rec.StatusReason, formatTimeCSV(v.ReceivedAt), v.ReceivedMethodLabel(), map[bool]string{true: "引き継ぎ", false: ""}[f.Carried], "", "", "", "", "Shokaiに保存された例外アップロード"))
				}
				for _, l := range v.Links {
					if l.IsHidden() {
						rows = append(rows, append(append([]string{}, base...), "外部ファイル参照（"+hiddenText(l.AccidentHiding)+"）", "", "", "", "", rec.StatusReason, formatTimeCSV(v.ReceivedAt), v.ReceivedMethodLabel(), "", "", "", "", "", ""))
						continue
					}
					name := l.FileName
					if name == "" {
						name = l.Location
					}
					rows = append(rows, append(append([]string{}, base...), externalReferenceKind(l.ExternalFileReference), name, l.Label, fmt.Sprint(l.Size), l.SHA256, rec.StatusReason, formatTimeCSV(v.ReceivedAt), v.ReceivedMethodLabel(), map[bool]string{true: "引き継ぎ", false: ""}[l.Carried], l.RouteLabel(), l.DocumentNumber, l.Location, l.Note, "実体はShokaiにありません"))
				}
			}
		}
		_ = srv.store.Audit(user.ID, "export.answers_csv", "case", id, fmt.Sprintf("提出状況CSVをエクスポート（%s）", c.Title))
		writeCSVDownload(w, r, fmt.Sprintf("shokai-case-%d-submissions.csv", id), rows)
		return
	}
	// values[recipientID][questionID] = answer value
	values := map[int64]map[int64]string{}
	for _, a := range answers {
		if values[a.CaseRecipientID] == nil {
			values[a.CaseRecipientID] = map[int64]string{}
		}
		values[a.CaseRecipientID][a.QuestionID] = a.Value
	}

	long := r.URL.Query().Get("format") == "long"
	var rows [][]string
	var filename string
	if long {
		rows = append(rows, []string{"案件ID", "UID", "種類", "件名", "担当部署・外部組織", "区分", "入力方法", "ステータス", "回答日時",
			"項目番号", "項目名", "項目種別", "回答", "ステータス理由"})
		for _, rcp := range recipients {
			for _, q := range questions {
				rows = append(rows, []string{
					fmt.Sprint(c.ID), c.UID(), c.KindLabel(), c.Title, rcp.OrgName, rcp.OrgKind, map[bool]string{true: "担当者による代理入力", false: "組織内入力"}[rcp.OrgKind == model.OrgKindExternal],
					model.RecipientStatusLabel(rcp.Status),
					rcp.RespondedAt,
					fmt.Sprint(q.Position),
					q.Label,
					model.QuestionTypeLabel(q.Type),
					values[rcp.ID][q.ID], rcp.StatusReason,
				})
			}
		}
		filename = fmt.Sprintf("shokai-case-%d-answers-long.csv", id)
	} else {
		header := []string{"UID", "種類", "担当部署・外部組織", "区分", "入力方法", "ステータス", "ステータス理由", "回答日時"}
		for _, q := range questions {
			header = append(header, fmt.Sprintf("%d. %s", q.Position, q.Label))
		}
		rows = append(rows, header)
		for _, rcp := range recipients {
			row := []string{c.UID(), c.KindLabel(), rcp.OrgName, rcp.OrgKind, map[bool]string{true: "担当者による代理入力", false: "組織内入力"}[rcp.OrgKind == model.OrgKindExternal], model.RecipientStatusLabel(rcp.Status), rcp.StatusReason, rcp.RespondedAt}
			for _, q := range questions {
				row = append(row, values[rcp.ID][q.ID])
			}
			rows = append(rows, row)
		}
		filename = fmt.Sprintf("shokai-case-%d-answers.csv", id)
	}

	user := currentUser(r)
	formatLabel := "マトリクス形式"
	if long {
		formatLabel = "ロング形式"
	}
	_ = srv.store.Audit(user.ID, "export.answers_csv", "case", id,
		fmt.Sprintf("回答CSVをエクスポート（%s、%s）", c.Title, formatLabel))
	writeCSVDownload(w, r, filename, rows)
}
