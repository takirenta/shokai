package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"shokai/internal/model"
)

// Next-edition carry-over (migration 0020 round; no schema of its
// own).
//
// A person creates the next edition, and now a person decides what
// crosses over, on a preview that names what changed since the
// previous edition: abolished recipients with their successor
// suggestion, renamed units, units created or reactivated since,
// and people who are disabled, moved, or in an abolished unit.
// Valid people are offered checked; invalid people are never
// silently carried — they are shown, with the reason, and cannot
// be chosen.
//
// What crosses: the survey definition (as before; the 依頼文・説明
// is shown in full in the preview and may be edited there, never
// carried unseen), current templates only (ListCurrentTemplates
// — old templates, originals
// and references belong to the previous round's record), the case
// owner, recipient assignees who are still valid for the chosen
// unit, and chosen watchers. What never crosses: submissions,
// answers, comments, Q&A, reminders, notifications and history.
//
// Template bytes are copied under the new case with a fresh storage
// name, never shared. Sharing a storage name across cases would
// make one file answer to two rows in different directories'
// accounting: backup and check inventory by case directory,
// accident purge unlinks by case and name, and logical deletion or
// a later replacement in one edition must not be able to reach the
// other edition's form. A copy costs one form's worth of disk per
// edition and keeps one row owning one file everywhere.

var (
	ErrNextEditionChoice = errors.New("next-edition choice missing or invalid")
	ErrNextEditionStale  = errors.New("next-edition preview is stale")
)

// Recipient actions in a next-edition preview.
const (
	NextKeep      = "keep"
	NextSuccessor = "successor"
	NextDrop      = "drop"
)

type NextEditionRecipient struct {
	Recipient     model.Recipient
	Org           model.Organization
	Successor     *model.Organization
	SuccessorNote string // why the suggestion cannot be used, "" = usable
	DefaultAction string // "" = a person must choose (abolished, no usable successor)
	Warnings      []string
	AssigneeName  string
	AssigneeNote  string
	// Whether the previous assignee may hold the row for the
	// original unit / for the successor (they often moved with
	// the work in a restructuring).
	AssigneeValidKeep, AssigneeValidSuccessor bool
}

type NextEditionWatcher struct {
	Watcher model.Watcher
	Valid   bool
	Problem string
}

type NextEditionTemplate struct {
	Attachment model.Attachment
	Missing    bool // bytes absent or size differs; cannot be chosen
}

type NextEditionPlan struct {
	Source           model.Case
	Title            string
	Deadline         string
	InternalDeadline string
	Cadence          string
	OwnerOrg         model.Organization
	OwnerCandidates  []model.User
	DefaultOwnerID   int64
	Warnings         []string
	Recipients       []NextEditionRecipient
	// NewUnits are active units of the recipient kind created or
	// reactivated since the previous edition was created, not
	// already on it and not a successor suggestion. Since, not
	// "everyone not asked last time": a unit that existed and was
	// not asked was a decision, not an oversight to nag about.
	NewUnits   []model.Organization
	Watchers   []NextEditionWatcher
	Templates  []NextEditionTemplate
	ApproverID int64 // carried only when still a valid worker of the owner unit
	CreatorID  int64

	questions []model.Question
}

func (p NextEditionPlan) DeadlineText() string {
	return model.DeadlineText(p.Deadline, p.Source.DeadlineTime)
}
func (p NextEditionPlan) InternalDeadlineText() string {
	return model.DeadlineText(p.InternalDeadline, p.Source.InternalDeadlineTime)
}

func (p NextEditionPlan) Fingerprint() string {
	return planFingerprint(struct {
		Plan      NextEditionPlan
		Questions []model.Question
	}{p, p.questions})
}

// NextEditionChoices is the preview as decided.
type NextEditionChoices struct {
	// Description is the 依頼文・説明 as left in the preview, where
	// the previous edition's text is shown in full and editable —
	// last round's dates and names are exactly what silently
	// carrying it would reissue. nil (the programmatic default)
	// carries the source text unchanged; a pointer to "" is a
	// person deliberately clearing it, not an absent field.
	Description      *string
	OwnerUserID      int64 // 0 = unassigned
	RecipientActions map[int64]string
	AddOrgIDs        []int64
	WatcherUserIDs   []int64
	TemplateIDs      []int64
	ExpectedPrint    string
}

func validWorkerOf(people map[int64]model.User, uid, orgID int64) bool {
	u, ok := people[uid]
	return ok && uid != 0 && !u.Disabled && u.OrgID == orgID &&
		model.EffectiveRole(u.Role) != model.RoleViewer
}

func (s *Store) PlanNextEdition(srcID, creatorID int64) (NextEditionPlan, error) {
	return s.planNextEditionQ(s.db, srcID, creatorID)
}

func (s *Store) planNextEditionQ(q querier, srcID, creatorID int64) (NextEditionPlan, error) {
	var p NextEditionPlan
	src, err := scanCase(q.QueryRow(caseSelect+` WHERE c.id = ?`, srcID))
	if err != nil {
		return p, err
	}
	// Explicit, and in the plan so the preview, the programmatic
	// CreateNextEdition and CreateNextEditionWithChoices (which
	// re-plans) all refuse alike: a legacy external-outgoing record
	// can be finished, never continued into a new edition.
	if src.Kind == model.CaseKindExternalOutgoing {
		return p, ErrLegacyExternalOutgoing
	}
	var next int64
	if err := q.QueryRow(`SELECT COALESCE((SELECT id FROM cases WHERE previous_case_id=?),0)`, srcID).Scan(&next); err != nil {
		return p, err
	}
	if next != 0 {
		return p, ErrNextEditionExists
	}
	p.Source, p.CreatorID = src, creatorID
	p.Cadence = src.EffectiveCadence()
	if p.Cadence == "" {
		p.Cadence = model.CadenceAnnual
	}
	p.Title = AdvanceTitle(src.Title, p.Cadence)
	p.Deadline = AdvanceDateByCadence(src.Deadline, p.Cadence, src.DeadlineAnchorDay)
	p.InternalDeadline = AdvanceDateByCadence(src.InternalDeadline, p.Cadence, src.InternalDeadlineAnchorDay)
	if p.questions, err = listQuestionsQ(q, srcID); err != nil {
		return p, err
	}
	all, err := listOrganizationsRaw(q)
	if err != nil {
		return p, err
	}
	orgs := map[int64]model.Organization{}
	for _, o := range all {
		orgs[o.ID] = o
	}
	people, err := usersByIDQ(q)
	if err != nil {
		return p, err
	}
	histories, err := listNameHistoryQ(q, 0)
	if err != nil {
		return p, err
	}
	renamedSince := map[int64][]string{}
	for _, h := range histories {
		if h.ChangedAt.After(src.CreatedAt) {
			renamedSince[h.OrgID] = append(renamedSince[h.OrgID],
				fmt.Sprintf("前回分以降に名称が変わっています：「%s」→「%s」", h.OldPath, h.NewName))
		}
	}
	ownerID := src.OwnerOrgID
	if ownerID == 0 {
		ownerID = src.SenderOrgID
	}
	p.OwnerOrg = orgs[ownerID]
	if !p.OwnerOrg.Active {
		note := fmt.Sprintf("取りまとめ部署「%s」は廃止されています", p.OwnerOrg.DisplayName())
		if p.OwnerOrg.SuccessorName != "" {
			note += fmt.Sprintf("（後継部署「%s」）", p.OwnerOrg.SuccessorName)
		}
		p.Warnings = append(p.Warnings, note+"。このまま作ると廃止部署の案件になるため、先に組織改編・移管を確認してください")
	}
	p.Warnings = append(p.Warnings, renamedSince[ownerID]...)
	if sender := orgs[src.SenderOrgID]; src.SenderOrgID != ownerID {
		if !sender.Active {
			p.Warnings = append(p.Warnings, fmt.Sprintf("発出元「%s」は無効になっています（発出元はそのまま引き継ぎます）", sender.DisplayName()))
		}
		p.Warnings = append(p.Warnings, renamedSince[src.SenderOrgID]...)
	}
	for _, u := range people {
		if validWorkerOf(people, u.ID, ownerID) {
			p.OwnerCandidates = append(p.OwnerCandidates, u)
		}
	}
	sort.Slice(p.OwnerCandidates, func(i, j int) bool { return p.OwnerCandidates[i].ID < p.OwnerCandidates[j].ID })
	switch {
	case validWorkerOf(people, src.OwnerUserID, ownerID):
		p.DefaultOwnerID = src.OwnerUserID
	default:
		if src.OwnerUserID != 0 {
			p.Warnings = append(p.Warnings, fmt.Sprintf("前回の案件担当者「%s」は引き継げません（%s）",
				people[src.OwnerUserID].Name, personProblem(people, src.OwnerUserID, ownerID)))
		}
		if validWorkerOf(people, creatorID, ownerID) {
			p.DefaultOwnerID = creatorID
		}
	}
	if validWorkerOf(people, src.ApproverUserID, ownerID) {
		p.ApproverID = src.ApproverUserID
	} else if src.ApproverUserID != 0 {
		p.Warnings = append(p.Warnings, fmt.Sprintf("前回の承認者（記録のみ）「%s」は引き継ぎません（%s）",
			people[src.ApproverUserID].Name, personProblem(people, src.ApproverUserID, ownerID)))
	}

	recs, err := listRecipientsQ(q, srcID)
	if err != nil {
		return p, err
	}
	onCase := map[int64]bool{}
	for _, r := range recs {
		onCase[r.OrgID] = true
	}
	suggested := map[int64]bool{}
	for _, r := range recs {
		org := orgs[r.OrgID]
		nr := NextEditionRecipient{Recipient: r, Org: org, DefaultAction: NextKeep}
		nr.Warnings = append(nr.Warnings, renamedSince[r.OrgID]...)
		if !org.Active {
			nr.DefaultAction = ""
			nr.Warnings = append(nr.Warnings, "廃止・無効になっています")
			if org.SuccessorOrgID > 0 {
				if su, ok := orgs[org.SuccessorOrgID]; ok && su.Active && su.Kind == model.OrgKindInternal {
					su := su
					nr.Successor = &su
					suggested[su.ID] = true
					switch {
					case src.Kind != model.CaseKindExternalIncoming && (su.ID == ownerID || su.ID == src.SenderOrgID):
						nr.SuccessorNote = "後継部署がこの案件の取りまとめ部署のため、担当先にはできません"
					default:
						nr.DefaultAction = NextSuccessor
						if onCase[su.ID] {
							nr.Warnings = append(nr.Warnings, "後継部署は前回分の担当先でもあります。両方を残すことはできません（どちらかを外してください）")
						}
					}
				} else {
					nr.Warnings = append(nr.Warnings, "記録された後継部署は現在は有効な部署ではありません")
				}
			}
		}
		if r.AssignedUserID != 0 {
			nr.AssigneeName = people[r.AssignedUserID].Name
			nr.AssigneeValidKeep = validWorkerOf(people, r.AssignedUserID, r.OrgID)
			if nr.Successor != nil {
				nr.AssigneeValidSuccessor = validWorkerOf(people, r.AssignedUserID, nr.Successor.ID)
			}
			switch {
			case nr.AssigneeValidKeep:
				nr.AssigneeNote = "担当者「" + nr.AssigneeName + "」を引き継ぎます"
			case nr.AssigneeValidSuccessor:
				nr.AssigneeNote = "担当者「" + nr.AssigneeName + "」は後継部署にいるため、後継部署へ替えると引き継ぎます"
			default:
				nr.AssigneeNote = fmt.Sprintf("前回の担当者「%s」は引き継げません（%s）。未指定で作ります",
					nr.AssigneeName, personProblem(people, r.AssignedUserID, r.OrgID))
			}
		}
		p.Recipients = append(p.Recipients, nr)
	}

	// Assignees are always internal units (legacy sources were
	// refused above), so new-unit suggestions are internal only.
	for _, o := range all {
		if o.Kind != model.OrgKindInternal || !o.Active || onCase[o.ID] || suggested[o.ID] {
			continue
		}
		if src.Kind != model.CaseKindExternalIncoming && (o.ID == ownerID || o.ID == src.SenderOrgID) {
			continue
		}
		if o.CreatedAt.After(src.CreatedAt) || o.ActivatedAt.After(src.CreatedAt) {
			p.NewUnits = append(p.NewUnits, o)
		}
	}

	watchers, err := listWatchersQ(q, srcID)
	if err != nil {
		return p, err
	}
	for _, w := range watchers {
		nw := NextEditionWatcher{Watcher: w, Valid: true}
		u, ok := people[w.UserID]
		switch {
		case !ok:
			nw.Valid, nw.Problem = false, "利用者が見つかりません"
		case u.Disabled:
			nw.Valid, nw.Problem = false, "無効化された利用者"
		case orgs[u.OrgID].Kind != model.OrgKindInternal:
			nw.Valid, nw.Problem = false, "自組織の利用者ではありません"
		case !orgs[u.OrgID].Active:
			nw.Valid, nw.Problem = false, "廃止部署の利用者"
		}
		// A watcher who merely moved is still valid — watching
		// crosses units by design, and no former unit was ever
		// recorded. The preview shows the current unit next to
		// every name, which is what makes a move visible to the
		// person deciding.
		p.Watchers = append(p.Watchers, nw)
	}

	templates, err := listCurrentTemplatesQ(q, srcID)
	if err != nil {
		return p, err
	}
	for _, a := range templates {
		nt := NextEditionTemplate{Attachment: a}
		if !a.IsExternal() {
			if fi, err := os.Stat(s.AttachmentFilePath(srcID, a.StorageName)); err != nil || !fi.Mode().IsRegular() || fi.Size() != a.Size {
				nt.Missing = true
			}
		}
		p.Templates = append(p.Templates, nt)
	}
	return p, nil
}

// DefaultNextEditionChoices is the preview's own defaults, with an
// abolished recipient that has no usable successor kept — the
// programmatic path (seed, tests) must not drop a recipient nobody
// decided to drop. The web flow never uses this: there, that row
// has no preselected action and a person chooses.
func (p NextEditionPlan) DefaultChoices() NextEditionChoices {
	c := NextEditionChoices{OwnerUserID: p.DefaultOwnerID, RecipientActions: map[int64]string{}}
	used := map[int64]bool{}
	for _, r := range p.Recipients {
		action := r.DefaultAction
		if action == "" {
			action = NextKeep
		}
		orgID := r.Org.ID
		if action == NextSuccessor && r.Successor != nil {
			orgID = r.Successor.ID
		}
		if used[orgID] { // suggestion collides; keep the record instead
			action, orgID = NextKeep, r.Org.ID
		}
		used[orgID] = true
		c.RecipientActions[r.Recipient.ID] = action
	}
	for _, w := range p.Watchers {
		if w.Valid {
			c.WatcherUserIDs = append(c.WatcherUserIDs, w.Watcher.UserID)
		}
	}
	for _, t := range p.Templates {
		if !t.Missing {
			c.TemplateIDs = append(c.TemplateIDs, t.Attachment.ID)
		}
	}
	return c
}

func uniqueIDs(ids []int64) bool {
	seen := map[int64]bool{}
	for _, id := range ids {
		if seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

// CreateNextEditionWithChoices re-plans inside the transaction,
// refuses a stale preview, and creates the edition with exactly
// the chosen carry-over. Template bytes are copied and hashed into
// a staging directory before the transaction opens — copying and
// fsyncing forms under the write lock would queue every submission
// in the office behind them — and only renamed into place inside
// it. Any failure removes the copies and rolls the case back, so a
// half-made edition never blocks the series.
func (s *Store) CreateNextEditionWithChoices(srcID, creatorID int64, c NextEditionChoices) (int64, error) {
	pre, err := s.planNextEditionQ(s.db, srcID, creatorID)
	if err != nil {
		return 0, err
	}
	if c.ExpectedPrint != "" && pre.Fingerprint() != c.ExpectedPrint {
		return 0, ErrNextEditionStale
	}
	type staged struct{ storage, sum, path string }
	stagedByID := map[int64]staged{}
	stageName, err := NewStorageName()
	if err != nil {
		return 0, err
	}
	stageDir := filepath.Join(s.dir, "attachments", ".next-edition-"+stageName)
	defer os.RemoveAll(stageDir)
	preTemplates := map[int64]NextEditionTemplate{}
	for _, t := range pre.Templates {
		preTemplates[t.Attachment.ID] = t
	}
	for _, id := range c.TemplateIDs {
		t, ok := preTemplates[id]
		if !ok || t.Missing || t.Attachment.IsExternal() {
			continue // the transaction's validation names a bad choice
		}
		a := t.Attachment
		storage, err := NewStorageName()
		if err != nil {
			return 0, err
		}
		dst := filepath.Join(stageDir, storage)
		sum, err := copyFileExclusive(s.AttachmentFilePath(srcID, a.StorageName), dst, a.Size, a.SHA256)
		if err != nil {
			return 0, fmt.Errorf("copy current template %q: %w", a.FileName, err)
		}
		stagedByID[id] = staged{storage, sum, dst}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := ensureCaseWritable(tx, srcID); err != nil {
		return 0, err
	}
	var next int64
	if err := tx.QueryRow(`SELECT COALESCE((SELECT id FROM cases WHERE previous_case_id=?),0)`, srcID).Scan(&next); err != nil {
		return 0, err
	}
	if next != 0 {
		return 0, ErrNextEditionExists
	}
	p, err := s.planNextEditionQ(tx, srcID, creatorID)
	if err != nil {
		return 0, err
	}
	if p.Fingerprint() != pre.Fingerprint() ||
		(c.ExpectedPrint != "" && p.Fingerprint() != c.ExpectedPrint) {
		return 0, ErrNextEditionStale
	}
	src := p.Source
	if c.OwnerUserID != 0 {
		ok := false
		for _, u := range p.OwnerCandidates {
			ok = ok || u.ID == c.OwnerUserID
		}
		if !ok {
			return 0, ErrNextEditionChoice
		}
	}
	if len(c.RecipientActions) != len(p.Recipients) ||
		!uniqueIDs(c.AddOrgIDs) || !uniqueIDs(c.WatcherUserIDs) || !uniqueIDs(c.TemplateIDs) {
		return 0, ErrNextEditionChoice
	}
	type chosen struct {
		orgID, assignee int64
		note            string
	}
	var rows []chosen
	used := map[int64]bool{}
	for _, r := range p.Recipients {
		action, ok := c.RecipientActions[r.Recipient.ID]
		if !ok {
			return 0, ErrNextEditionChoice
		}
		var ch chosen
		switch action {
		case NextDrop:
			continue
		case NextKeep:
			ch.orgID = r.Org.ID
			if r.AssigneeValidKeep {
				ch.assignee = r.Recipient.AssignedUserID
			}
		case NextSuccessor:
			if r.Successor == nil || r.SuccessorNote != "" {
				return 0, ErrNextEditionChoice
			}
			ch.orgID = r.Successor.ID
			ch.note = fmt.Sprintf("担当先「%s」は廃止のため後継部署「%s」へ", r.Org.DisplayName(), r.Successor.DisplayName())
			if r.AssigneeValidSuccessor {
				ch.assignee = r.Recipient.AssignedUserID
			}
		default:
			return 0, ErrNextEditionChoice
		}
		if used[ch.orgID] {
			return 0, ErrNextEditionChoice
		}
		used[ch.orgID] = true
		rows = append(rows, ch)
	}
	newByID := map[int64]bool{}
	for _, o := range p.NewUnits {
		newByID[o.ID] = true
	}
	for _, id := range c.AddOrgIDs {
		if !newByID[id] || used[id] {
			return 0, ErrNextEditionChoice
		}
		used[id] = true
		rows = append(rows, chosen{orgID: id})
	}
	if len(rows) == 0 {
		return 0, ErrNextEditionChoice
	}
	validWatcher := map[int64]bool{}
	for _, w := range p.Watchers {
		validWatcher[w.Watcher.UserID] = w.Valid
	}
	for _, id := range c.WatcherUserIDs {
		if !validWatcher[id] {
			return 0, ErrNextEditionChoice
		}
	}
	templateByID := map[int64]NextEditionTemplate{}
	for _, t := range p.Templates {
		templateByID[t.Attachment.ID] = t
	}
	for _, id := range c.TemplateIDs {
		if t, ok := templateByID[id]; !ok || t.Missing {
			return 0, ErrNextEditionChoice
		}
	}

	qs := make([]model.Question, len(p.questions))
	copy(qs, p.questions)
	for i := range qs {
		qs[i].PreviousQuestionID = qs[i].ID
		qs[i].ID = 0
	}
	series := src.SeriesID
	if series == 0 {
		series = src.ID
	}
	if _, err := tx.Exec(`UPDATE cases SET series_id=?, is_periodic=1, cadence=?, updated_at=? WHERE id=?`,
		series, p.Cadence, Now(), srcID); err != nil {
		return 0, err
	}
	status := model.CaseDraft
	if src.Direction == model.DirectionIncoming {
		status = model.CaseNotStarted
	}
	orgIDs := make([]int64, len(rows))
	for i, r := range rows {
		orgIDs[i] = r.orgID
	}
	description := src.Description
	if c.Description != nil {
		description = strings.TrimSpace(*c.Description)
	}
	nc, err := normalizeNewCase(NewCase{Direction: src.Direction, Kind: src.Kind, OwnerOrgID: p.OwnerOrg.ID,
		Title: p.Title, Description: description, SenderOrgID: src.SenderOrgID,
		OwnerUserID: c.OwnerUserID, Deadline: p.Deadline, InternalDeadline: p.InternalDeadline, Status: status,
		Questions: qs, RecipientOrg: orgIDs, ResponseMethod: src.ResponseMethod, Basis: src.Basis,
		ApproverUserID: p.ApproverID, PreviousCaseID: srcID, SeriesID: series, Cadence: p.Cadence,
		DeadlineAnchorDay: src.DeadlineAnchorDay, InternalDeadlineAnchorDay: src.InternalDeadlineAnchorDay,
		// Times and the link choice carry; the dates advanced, the
		// hour the office works to did not. Exception deadlines do
		// not carry — they were one row's one round.
		DeadlineTime: src.DeadlineTime, InternalDeadlineTime: src.InternalDeadlineTime,
		LinksAllowed: &src.LinksAllowed, FileHandoff: src.FileHandoff})
	if err != nil {
		return 0, err
	}
	newID, err := insertCaseQ(tx, nc)
	if err != nil {
		return 0, err
	}
	var copied []string
	fail := func(err error) (int64, error) {
		for _, path := range copied {
			_ = os.Remove(path)
		}
		return 0, err
	}
	for _, r := range rows {
		if r.assignee > 0 {
			if _, err := tx.Exec(`UPDATE case_recipients SET assigned_user_id = ? WHERE case_id = ? AND org_id = ?`,
				r.assignee, newID, r.orgID); err != nil {
				return fail(err)
			}
		}
	}
	for _, uid := range c.WatcherUserIDs {
		var by any
		if creatorID > 0 {
			by = creatorID
		}
		if _, err := tx.Exec(`INSERT INTO case_watchers (case_id, user_id, added_by) VALUES (?, ?, ?)`,
			newID, uid, by); err != nil {
			return fail(err)
		}
	}
	for _, id := range c.TemplateIDs {
		a := templateByID[id].Attachment
		if a.IsExternal() {
			// Current template reference carries as metadata. The
			// server still has not seen or verified its bytes.
			if _, err := insertAttachment(tx, model.Attachment{CaseID: newID, FileName: a.FileName,
				Size: a.Size, SHA256: a.SHA256, UploadedBy: creatorID, Kind: model.AttachmentTemplate,
				TemplateState: model.TemplateCurrent, Route: a.Route, DocumentNumber: a.DocumentNumber,
				Location: a.Location, Note: a.Note, Label: a.Label}); err != nil {
				return fail(err)
			}
			continue
		}
		// The bytes were copied, hashed and verified against the
		// recorded hash before the transaction (above); the plan
		// fingerprint just proved the source row is still the one
		// that was copied. Only the rename is left under the lock.
		st, ok := stagedByID[id]
		if !ok {
			return fail(ErrNextEditionStale)
		}
		storage, sum := st.storage, st.sum
		dst := s.AttachmentFilePath(newID, storage)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return fail(err)
		}
		if err := os.Rename(st.path, dst); err != nil {
			return fail(fmt.Errorf("copy current template %q: %w", a.FileName, err))
		}
		copied = append(copied, dst)
		if _, err := insertAttachment(tx, model.Attachment{CaseID: newID, FileName: a.FileName,
			ContentType: a.ContentType, Size: a.Size, StorageName: storage, SHA256: sum, UploadedBy: creatorID,
			Kind: model.AttachmentTemplate, TemplateState: model.TemplateCurrent}); err != nil {
			return fail(err)
		}
	}
	parts := []string{fmt.Sprintf("現行様式%d件・関係者%d件を引き継いだ（旧様式・原本・参考資料・提出物・回答・コメント・質疑・催促・履歴は引き継いでいない）",
		len(c.TemplateIDs), len(c.WatcherUserIDs))}
	for _, r := range rows {
		if r.note != "" {
			parts = append(parts, r.note)
		}
	}
	if len(c.AddOrgIDs) > 0 {
		parts = append(parts, fmt.Sprintf("前回分以降の部署%d件を担当先に追加", len(c.AddOrgIDs)))
	}
	if description != src.Description {
		parts = append(parts, "依頼文・説明は次回分の作成時に編集された（前回分の文面のままではない）")
	}
	if err := s.auditTx(tx, creatorID, "case.next_edition_carry", "case", newID, strings.Join(parts, "／")); err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return newID, nil
}

// copyFileExclusive copies src to a fresh dst, hashing the bytes
// as they pass, and returns that hash. The copy is removed and an
// error returned when the size is not the recorded one, or when a
// recorded hash ("" = the source row has none) no longer matches
// the bytes.
func copyFileExclusive(src, dst string, size int64, recordedSHA string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err == nil {
		err = out.Sync()
	}
	closeErr := out.Close()
	if err == nil && closeErr == nil {
		err = syncDirPath(filepath.Dir(dst))
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if err != nil || closeErr != nil || n != size || (recordedSHA != "" && sum != strings.ToLower(recordedSHA)) {
		_ = os.Remove(dst)
		switch {
		case err != nil:
			return "", err
		case closeErr != nil:
			return "", closeErr
		case n != size:
			return "", fmt.Errorf("size changed while copying (%d, recorded %d)", n, size)
		default:
			return "", fmt.Errorf("SHA-256 が記録と違います。壊れた様式は次回分へ引き継ぎません")
		}
	}
	return sum, nil
}
