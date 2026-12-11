package store

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"shokai/internal/model"
)

// Bulk recording of existing-route submissions: the consolidating
// unit pastes or uploads what an approval system exported or a mail
// log lists, and Shokai records the references. No proprietary
// integration, no file bytes, no fetching of any location — one
// documented table, previewed first, applied in one transaction.
//
// The decisions that keep the ledger honest:
//
//   - Every row is a proxy registration by the consolidating unit's
//     staff/admin, under exactly the individual screen's rules: the
//     file-case window (model.SubmissionEditable), a stated received
//     date/time and channel, never the unit's own row, never a form
//     case. External recipients are ordinary rows — the counterparty
//     never logs in, the registrar records what came back.
//   - Rows sharing a case, a unit and one receipt (received_at +
//     received_method) are one receipt event and fix one version.
//     That version is the complete set, as always: the latest
//     version's non-hidden files and references carry forward and
//     the rows are the additions. Nothing is silently dropped or
//     replaced; removing or replacing an item stays on the
//     individual screen, where the whole set is in front of the
//     person. A different receipt for the same unit is a further
//     version, in received order.
//   - Idempotency is by content, not by file name: a group whose
//     receipt and newly added references already exist as a proxy
//     version is "already recorded" and writes nothing, so the same
//     export applied again — after the single-use preview token is
//     gone, from a re-upload — duplicates no version. A reference
//     already in the latest set, but not as that whole event, is a
//     row error rather than a quiet second copy. Reference identity
//     is route, document number, location, filename, size and hash;
//     the note is an annotation, not a different file.
//   - A case UID resolves inside the actor's visibility only
//     (in-app or masked export UID, as in search), and invisible
//     and nonexistent produce the same row error. Unit codes are
//     exact, internal or external. Nothing is guessed: an unknown
//     route, a date without a time, a missing document number and
//     location are row errors, and one error stops the whole file.
//   - Received times are Japanese wall time, stated in the UI and
//     stored as UTC like every timestamp. Audit rows and the
//     internal unit's proxy notification are written in the same
//     transaction as the versions, and audit text carries no
//     filename, location or hash.

const (
	BulkReferenceNew     = "new"
	BulkReferenceAlready = "already"
)

// maxBulkReferencesPerVersion matches the individual screen's
// ten new references at a time.
const maxBulkReferencesPerVersion = 10

var bulkReferenceColumns = []string{
	"case_uid", "unit_code", "route", "document_number", "location",
	"file_name", "size", "sha256", "received_at", "received_method", "note",
}

// BulkReferenceColumns is the documented header, for the screen.
func BulkReferenceColumns() string { return strings.Join(bulkReferenceColumns, ",") }

type BulkReferenceRow struct {
	Line           int
	CaseUID        string // as pasted
	UnitCode       string
	Reference      model.ExternalFileReference
	ReceivedAt     string // canonical JST, "" when unparsable
	ReceivedMethod string
	Errors         []string

	CaseID      int64
	RecipientID int64
	ResolvedUID string
	CaseTitle   string
	UnitName    string

	received  time.Time
	caseRow   model.Case
	recipient model.Recipient
	// stateError is the closed-window error, held back until
	// grouping: an exact receipt already on record stays a no-op
	// even after review starts or the case closes, while a new
	// receipt in that state is an error.
	stateError string
}

func (r BulkReferenceRow) ReceivedMethodLabel() string {
	return model.ReceivedMethodLabel(r.ReceivedMethod)
}

type BulkReferenceGroup struct {
	CaseID      int64
	RecipientID int64
	OrgID       int64
	OrgKind     string
	CaseUID     string
	CaseTitle   string
	UnitCode    string
	UnitName    string
	ReceivedAt  string
	// ReceivedMethod is the proxy channel; the references' own
	// routes may differ row by row.
	ReceivedMethod    string
	Lines             []int
	Action            string // BulkReferenceNew or BulkReferenceAlready
	Version           int    // the version fixed, or already on record
	CarriedFiles      int
	CarriedReferences int
	// State fingerprints the case, recipient and submission history
	// this group was planned against, so a database that moved
	// after the preview gets a new preview, not a stale write.
	State string

	received  time.Time
	caseRow   model.Case
	recipient model.Recipient
}

func (g BulkReferenceGroup) ActionLabel() string {
	if g.Action == BulkReferenceAlready {
		return "記録済み（変更なし）"
	}
	return "新規に記録"
}
func (g BulkReferenceGroup) ReceivedMethodLabel() string {
	return model.ReceivedMethodLabel(g.ReceivedMethod)
}

type BulkReferencePlan struct {
	Encoding   string
	Delimiter  string
	ActorID    int64
	ActorOrgID int64
	Rows       []BulkReferenceRow
	Groups     []BulkReferenceGroup
	FileErrors []string
}

func (p BulkReferencePlan) HasErrors() bool {
	if len(p.FileErrors) > 0 {
		return true
	}
	for _, r := range p.Rows {
		if len(r.Errors) > 0 {
			return true
		}
	}
	return false
}

func (p BulkReferencePlan) Count(action string) int {
	n := 0
	for _, g := range p.Groups {
		if g.Action == action {
			n++
		}
	}
	return n
}

// Fingerprint identifies exactly this table planned against exactly
// this database state (each group carries its recipient's state).
func (p BulkReferencePlan) Fingerprint() string { return planFingerprint(p) }

var bulkJST = time.FixedZone("JST", 9*60*60)

func parseBulkReceivedAt(raw string) (time.Time, bool) {
	for _, layout := range []string{
		"2006-01-02 15:04", "2006-01-02 15:04:05",
		"2006-01-02T15:04", "2006-01-02T15:04:05",
		"2006/01/02 15:04", "2006/01/02 15:04:05",
	} {
		if t, err := time.ParseInLocation(layout, strings.TrimSpace(raw), bulkJST); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func bulkReceivedText(t time.Time) string {
	if t.Second() != 0 {
		return t.In(bulkJST).Format("2006-01-02 15:04:05")
	}
	return t.In(bulkJST).Format("2006-01-02 15:04")
}

// The documented codes and their exact Japanese labels; anything
// else is a row error, never a guess at what an export meant.
func parseBulkRoute(s string) string {
	for _, route := range model.ReferenceRoutes {
		if s == route || s == model.ReferenceRouteLabel(route) {
			return route
		}
	}
	return ""
}

func parseBulkReceivedMethod(s string) string {
	for _, m := range []string{model.ReceivedByMail, model.ReceivedByStorage,
		model.ReceivedByPaper, model.ReceivedByOther} {
		if s == m || s == model.ReceivedMethodLabel(m) {
			return m
		}
	}
	return ""
}

// referenceIdentity is what makes two references the same file on
// the same route. Label and note are annotations and stay out.
func referenceIdentity(r model.ExternalFileReference) string {
	return planFingerprint([]any{r.Route, r.DocumentNumber, r.Location,
		r.FileName, r.Size, r.SHA256})
}

func bulkStateFingerprint(c model.Case, rec model.Recipient, subs []model.Submission) string {
	type file struct {
		ID      int64
		Name    string
		Size    int64
		Storage string
		SHA256  string
		Carried bool
		Hidden  bool
	}
	type link struct {
		ID      int64
		Ref     model.ExternalFileReference
		Carried bool
		Hidden  bool
	}
	type version struct {
		ID       int64
		Version  int
		Proxy    bool
		Received string
		Method   string
		Files    []file
		Links    []link
	}
	var versions []version
	for _, v := range subs {
		out := version{ID: v.ID, Version: v.Version, Proxy: v.Proxy,
			Received: v.ReceivedAt.UTC().Format(time.RFC3339), Method: v.ReceivedMethod}
		for _, f := range v.Files {
			out.Files = append(out.Files, file{f.ID, f.FileName, f.Size,
				f.StorageName, f.SHA256, f.Carried, f.IsHidden()})
		}
		for _, l := range v.Links {
			out.Links = append(out.Links, link{l.ID, l.ExternalFileReference, l.Carried, l.IsHidden()})
		}
		versions = append(versions, out)
	}
	return planFingerprint([]any{
		c.ID, c.Title, c.Direction, c.Kind, c.OwnerOrgID, c.SenderOrgID,
		c.Status, c.ResponseMethod, c.FileHandoff,
		rec.ID, rec.OrgID, rec.Status, versions,
	})
}

// PreviewBulkReferences plans a table against the database. It
// writes nothing.
func (s *Store) PreviewBulkReferences(data []byte, actor model.User) (BulkReferencePlan, error) {
	return planBulkReferences(s.db, data, actor)
}

func planBulkReferences(q querier, data []byte, actor model.User) (BulkReferencePlan, error) {
	t := readDelimitedTable(data, bulkReferenceColumns, true)
	plan := BulkReferencePlan{Encoding: t.encoding, Delimiter: t.delimiter,
		ActorID: actor.ID, ActorOrgID: actor.OrgID, FileErrors: t.fileErrors}
	if role := model.EffectiveRole(actor.Role); role != model.RoleAdmin && role != model.RoleStaff {
		plan.FileErrors = append(plan.FileErrors, "一括参照記録は取りまとめ部署の利用者・管理者だけが使えます")
	}
	if len(plan.FileErrors) > 0 {
		return plan, nil
	}
	orgs, err := listOrganizationsRaw(q)
	if err != nil {
		return plan, err
	}
	byCode := map[string]model.Organization{}
	for _, o := range orgs {
		byCode[o.Code] = o
	}
	type caseLookup struct {
		c     model.Case
		found bool
	}
	cases := map[string]caseLookup{}
	recipientsOf := map[int64][]model.Recipient{}

	for _, rec := range t.records {
		row := BulkReferenceRow{
			Line: rec.line, CaseUID: t.get(rec, "case_uid"), UnitCode: t.get(rec, "unit_code"),
		}
		bad := func(msg string) { row.Errors = append(row.Errors, msg) }

		route := parseBulkRoute(t.get(rec, "route"))
		if route == "" {
			bad("route は approval_system／email／shared_folder／national_system／other（またはその日本語表示）のどれかにしてください")
		}
		var size int64
		sizeOK := true
		if raw := t.get(rec, "size"); raw != "" {
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || n < 0 {
				bad("size は0以上の整数（バイト、カンマなし）か空にしてください")
				sizeOK = false
			}
			size = n
		}
		ref := model.ExternalFileReference{
			Route: route, DocumentNumber: t.get(rec, "document_number"),
			Location: t.get(rec, "location"), FileName: t.get(rec, "file_name"),
			Size: size, SHA256: t.get(rec, "sha256"), Note: t.get(rec, "note"),
		}
		if route != "" && sizeOK {
			normalized, err := model.NormalizeExternalFileReference(ref)
			if err != nil {
				bad(err.Error())
			} else {
				ref = normalized
			}
		}
		row.Reference = ref
		if received, ok := parseBulkReceivedAt(t.get(rec, "received_at")); !ok {
			bad("received_at は日本時間の日時（例 2026-12-11 09:30）にしてください。日付だけでは記録しません")
		} else if received.After(time.Now().Add(5 * time.Minute)) {
			bad("received_at が未来になっています")
		} else {
			row.received, row.ReceivedAt = received, bulkReceivedText(received)
		}
		row.ReceivedMethod = parseBulkReceivedMethod(t.get(rec, "received_method"))
		if row.ReceivedMethod == "" {
			bad("received_method は mail／shared_storage／paper／other（またはその日本語表示）のどれかにしてください")
		}

		org, orgOK := byCode[row.UnitCode]
		switch {
		case row.UnitCode == "":
			bad("unit_code が空です")
		case !orgOK:
			bad(fmt.Sprintf("部署・組織コード %q がありません（コードは完全一致です）", row.UnitCode))
		}

		if !model.ValidCaseUID(row.CaseUID) {
			bad("case_uid は案件のUID全体（例 SHK-000123、SHK-P42-000123）にしてください")
			plan.Rows = append(plan.Rows, row)
			continue
		}
		key := strings.ToUpper(row.CaseUID)
		lookup, seen := cases[key]
		if !seen {
			c, err := getCaseVisibleByUIDQ(q, row.CaseUID, actor.OrgID, actor.ID)
			lookup = caseLookup{c: c, found: err == nil}
			cases[key] = lookup
		}
		if !lookup.found {
			// Invisible and nonexistent, one sentence.
			bad("case_uid に該当する案件が見つかりません")
			plan.Rows = append(plan.Rows, row)
			continue
		}
		c := lookup.c
		row.caseRow, row.CaseID, row.ResolvedUID, row.CaseTitle = c, c.ID, c.UID(), c.Title
		if !c.OwnedByOrg(actor.OrgID) {
			bad("取りまとめ部署の案件ではありません。一括記録は取りまとめ部署の代理記録だけです")
		}
		if c.IsForm() {
			bad("画面入力の案件です。ファイル参照は記録できません")
		}
		if orgOK {
			recs, seen := recipientsOf[c.ID]
			if !seen {
				var err error
				if recs, err = listRecipientsQ(q, c.ID); err != nil {
					return plan, err
				}
				recipientsOf[c.ID] = recs
			}
			found := false
			for _, r := range recs {
				if r.OrgID == org.ID {
					row.recipient, row.RecipientID, row.UnitName = r, r.ID, r.OrgName
					found = true
				}
			}
			switch {
			case !found:
				bad(fmt.Sprintf("%s はこの案件の担当先ではありません", org.DisplayName()))
			case org.ID == actor.OrgID:
				bad("自分の部署の提出は代理記録できません。提出画面で記録してください")
			case !c.IsForm() && c.OwnedByOrg(actor.OrgID) && !model.SubmissionEditable(c, row.recipient, true):
				row.stateError = fmt.Sprintf("現在の状態（案件：%s、担当先：%s）では代理記録できません",
					model.CaseStatusLabel(c.Direction, c.Status), model.RecipientStatusLabel(row.recipient.Status))
			}
		}
		plan.Rows = append(plan.Rows, row)
	}

	if err := groupBulkReferences(q, &plan); err != nil {
		return plan, err
	}
	return plan, nil
}

// groupBulkReferences turns the clean rows into receipt events,
// detects duplicates and already-recorded events, and simulates
// each recipient's complete set across the file's versions.
func groupBulkReferences(q querier, plan *BulkReferencePlan) error {
	type key struct {
		recipient int64
		received  int64
		method    string
	}
	byKey := map[key]*BulkReferenceGroup{}
	var groups []*BulkReferenceGroup
	for i := range plan.Rows {
		row := &plan.Rows[i]
		if len(row.Errors) > 0 {
			continue
		}
		k := key{row.RecipientID, row.received.Unix(), row.ReceivedMethod}
		g := byKey[k]
		if g == nil {
			g = &BulkReferenceGroup{
				CaseID: row.CaseID, RecipientID: row.RecipientID,
				OrgID: row.recipient.OrgID, OrgKind: row.recipient.OrgKind,
				CaseUID: row.ResolvedUID, CaseTitle: row.CaseTitle,
				UnitCode: row.UnitCode, UnitName: row.UnitName,
				ReceivedAt: row.ReceivedAt, ReceivedMethod: row.ReceivedMethod,
				Action: BulkReferenceNew, received: row.received,
				caseRow: row.caseRow, recipient: row.recipient,
			}
			byKey[k] = g
			groups = append(groups, g)
		}
		g.Lines = append(g.Lines, row.Line)
	}
	sort.Slice(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		if a.CaseID != b.CaseID {
			return a.CaseID < b.CaseID
		}
		if a.RecipientID != b.RecipientID {
			return a.RecipientID < b.RecipientID
		}
		if !a.received.Equal(b.received) {
			return a.received.Before(b.received)
		}
		return a.Lines[0] < b.Lines[0]
	})
	rowOf := map[int]*BulkReferenceRow{}
	for i := range plan.Rows {
		rowOf[plan.Rows[i].Line] = &plan.Rows[i]
	}

	// One recipient's simulated latest set.
	type simulated struct {
		subs    []model.Submission
		version int
		files   int
		links   map[string]bool
		state   string
	}
	sims := map[int64]*simulated{}
	invalidGroups := map[*BulkReferenceGroup]bool{}
	for _, g := range groups {
		sim := sims[g.RecipientID]
		if sim == nil {
			subs, err := listSubmissionsQ(q, `s.case_recipient_id=?`, g.RecipientID)
			if err != nil {
				return err
			}
			sim = &simulated{subs: subs, links: map[string]bool{},
				state: bulkStateFingerprint(g.caseRow, g.recipient, subs)}
			if len(subs) > 0 {
				latest := subs[len(subs)-1]
				sim.version = latest.Version
				for _, f := range latest.Files {
					if !f.IsHidden() {
						sim.files++
					}
				}
				for _, l := range latest.Links {
					if !l.IsHidden() {
						sim.links[referenceIdentity(l.ExternalFileReference)] = true
					}
				}
			}
			sims[g.RecipientID] = sim
		}
		g.State = sim.state
		g.CarriedFiles, g.CarriedReferences = sim.files, len(sim.links)

		identities := map[string]int{}
		invalid := false
		if len(g.Lines) > maxBulkReferencesPerVersion {
			invalid = true
			for _, line := range g.Lines {
				rowOf[line].Errors = append(rowOf[line].Errors,
					fmt.Sprintf("1つの受領で記録できる参照は%d件までです（この受領は%d件）",
						maxBulkReferencesPerVersion, len(g.Lines)))
			}
		}
		for _, line := range g.Lines {
			id := referenceIdentity(rowOf[line].Reference)
			if first, dup := identities[id]; dup {
				invalid = true
				rowOf[line].Errors = append(rowOf[line].Errors,
					fmt.Sprintf("同じ参照が%d行目と重複しています", first))
			} else {
				identities[id] = line
			}
		}
		if invalid {
			invalidGroups[g] = true
			continue
		}
		if version, already := bulkAlreadyRecorded(sim.subs, g, identities); already {
			g.Action, g.Version = BulkReferenceAlready, version.Version
			g.CarriedFiles, g.CarriedReferences = 0, 0
			for _, f := range version.Files {
				if f.Carried && !f.IsHidden() {
					g.CarriedFiles++
				}
			}
			for _, l := range version.Links {
				if l.Carried && !l.IsHidden() {
					g.CarriedReferences++
				}
			}
			continue
		}
		for _, line := range g.Lines {
			if rowOf[line].stateError != "" {
				invalid = true
				rowOf[line].Errors = append(rowOf[line].Errors, rowOf[line].stateError)
			}
			if sim.links[referenceIdentity(rowOf[line].Reference)] {
				invalid = true
				rowOf[line].Errors = append(rowOf[line].Errors,
					"同じ参照が最新版（またはこの表の先の受領）にすでにあります。置換・削除は提出画面で行ってください")
			}
		}
		if sim.files > 0 && g.caseRow.FileHandoff != model.FileHandoffUpload {
			invalid = true
			for _, line := range g.Lines {
				rowOf[line].Errors = append(rowOf[line].Errors,
					"最新版に保存ファイルがありますが、この案件は参照記録の案件です。提出画面で確認してください")
			}
		}
		if invalid {
			invalidGroups[g] = true
			continue
		}
		sim.version++
		g.Version = sim.version
		for id := range identities {
			sim.links[id] = true
		}
	}
	for _, g := range groups {
		if !invalidGroups[g] {
			plan.Groups = append(plan.Groups, *g)
		}
	}
	return nil
}

// bulkAlreadyRecorded finds the proxy version this exact receipt
// already fixed: same received date/time and channel, the same
// newly added references, and no newly uploaded file. Carried items
// are the set around the event, not the event.
func bulkAlreadyRecorded(subs []model.Submission, g *BulkReferenceGroup, identities map[string]int) (model.Submission, bool) {
	for _, v := range subs {
		if !v.Proxy || !v.ReceivedAt.Equal(g.received) || v.ReceivedMethod != g.ReceivedMethod {
			continue
		}
		added := map[string]bool{}
		ok := true
		for _, f := range v.Files {
			if !f.Carried {
				ok = false
			}
		}
		for _, l := range v.Links {
			if l.Carried {
				continue
			}
			if l.IsHidden() {
				ok = false
				continue
			}
			added[referenceIdentity(l.ExternalFileReference)] = true
		}
		if !ok || len(added) != len(identities) {
			continue
		}
		for id := range identities {
			if !added[id] {
				ok = false
			}
		}
		if ok {
			return v, true
		}
	}
	return model.Submission{}, false
}

// ApplyBulkReferences re-plans the exact bytes inside the
// transaction, refuses a stale or invalid plan, and writes every
// new version with its audit row and proxy notifications in that
// one transaction. Already-recorded groups write nothing.
func (s *Store) ApplyBulkReferences(data []byte, actor model.User, expected string) (BulkReferencePlan, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return BulkReferencePlan{}, err
	}
	defer tx.Rollback()
	plan, err := planBulkReferences(tx, data, actor)
	if err != nil {
		return plan, err
	}
	if plan.HasErrors() {
		return plan, ErrImportInvalid
	}
	if expected != "" && plan.Fingerprint() != expected {
		return plan, ErrImportStale
	}
	rowOf := map[int]BulkReferenceRow{}
	for _, r := range plan.Rows {
		rowOf[r.Line] = r
	}
	written := 0
	for _, g := range plan.Groups {
		if g.Action != BulkReferenceNew {
			continue
		}
		subs, err := listSubmissionsQ(tx, `s.case_recipient_id=?`, g.RecipientID)
		if err != nil {
			return plan, err
		}
		var files []model.SubmissionFile
		var links []model.SubmissionLink
		if len(subs) > 0 {
			latest := subs[len(subs)-1]
			for _, f := range latest.Files {
				if f.IsHidden() {
					continue
				}
				f.ID, f.SubmissionID, f.Carried = 0, 0, true
				files = append(files, f)
			}
			for _, l := range latest.Links {
				if l.IsHidden() {
					continue
				}
				l.ID, l.SubmissionID, l.Carried = 0, 0, true
				links = append(links, l)
			}
		}
		for _, line := range g.Lines {
			links = append(links, model.SubmissionLink{ExternalFileReference: rowOf[line].Reference})
		}
		sub, err := createSubmissionTx(tx, g.RecipientID, actor.ID, "", true,
			g.received, g.ReceivedMethod, files, links)
		if err != nil {
			return plan, err
		}
		if sub.Version != g.Version {
			return plan, ErrImportStale
		}
		// The individual screen's automatic move: a first internal
		// submission starts an incoming case.
		if g.caseRow.Direction == model.DirectionIncoming && g.caseRow.Status == model.CaseNotStarted {
			if _, err := tx.Exec(`UPDATE cases SET status=?, status_reason='', status_set_by=NULL, status_set_at=NULL, updated_at=? WHERE id=? AND status=?`,
				model.CaseInProgress, Now(), g.CaseID, model.CaseNotStarted); err != nil {
				return plan, err
			}
		}
		if err := s.importAudit(tx, actor.ID, "recipient.submission", "case", g.CaseID, fmt.Sprintf(
			"取りまとめ部署の担当者が「%s」から受け取った提出を代理記録（第%d版、一括参照記録）。%sに%sで受領、登録者：%s",
			g.UnitName, sub.Version, g.ReceivedAt, model.ReceivedMethodLabel(g.ReceivedMethod), actor.Name)); err != nil {
			return plan, err
		}
		if g.OrgKind == model.OrgKindInternal {
			workers, err := orgWorkerIDsQ(tx, g.OrgID)
			if err != nil {
				return plan, err
			}
			body := fmt.Sprintf("照会「%s」で%sの提出（第%d版）が代理記録されました（%sに%sで受領）",
				g.CaseTitle, g.UnitName, sub.Version, g.ReceivedAt, model.ReceivedMethodLabel(g.ReceivedMethod))
			for _, id := range workers {
				if id == actor.ID {
					continue
				}
				if _, err := tx.Exec(`INSERT INTO notifications (user_id, case_id, kind, body) SELECT ?, id, ?, ? FROM cases WHERE id=? AND status<>'draft'`,
					id, model.NotifyProxySubmission, body, g.CaseID); err != nil {
					return plan, err
				}
			}
		}
		written++
	}
	if written > 0 {
		if err := s.importAudit(tx, actor.ID, "submission.bulk_reference_import", "case", 0, fmt.Sprintf(
			"既存経路の提出参照を一括記録（新規%d件の受領・記録済み%d件。ファイルの実体は受け取っていない）",
			written, plan.Count(BulkReferenceAlready))); err != nil {
			return plan, err
		}
	}
	if err := tx.Commit(); err != nil {
		return plan, err
	}
	return plan, nil
}
