package store

import (
	"errors"
	"strings"
	"unicode/utf8"

	"shokai/internal/model"
)

// --- Saved filters (S-01, J-04) --------------------------------------

// SavedFilter is one named set of case-list conditions (S-01 as
// extended by J-04). Params is the serialized query string of the
// case-list parameters (url.Values.Encode() form) — a saved filter
// stores list parameters, never a query language. Shared filters are
// visible to every user of the owner's organization; personal ones
// only to the owner.
type SavedFilter struct {
	ID        int64
	UserID    int64
	OrgID     int64
	Name      string
	Params    string
	Shared    bool
	CreatedAt string

	// Joined fields.
	OwnerName string
}

// CreateSavedFilter inserts a saved filter for the given user.
func (s *Store) CreateSavedFilter(userID, orgID int64, name, params string, shared bool) (int64, error) {
	sharedInt := 0
	if shared {
		sharedInt = 1
	}
	res, err := s.db.Exec(`INSERT INTO saved_filters (user_id, org_id, name, params, shared)
		VALUES (?, ?, ?, ?, ?)`, userID, orgID, name, params, sharedInt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

const savedFilterSelect = `
SELECT f.id, f.user_id, f.org_id, f.name, f.params, f.shared, f.created_at,
       COALESCE(u.name, '')
FROM saved_filters f
LEFT JOIN users u ON u.id = f.user_id`

func scanSavedFilter(row interface{ Scan(...any) error }) (SavedFilter, error) {
	var f SavedFilter
	var shared int
	err := row.Scan(&f.ID, &f.UserID, &f.OrgID, &f.Name, &f.Params, &shared, &f.CreatedAt, &f.OwnerName)
	f.Shared = shared != 0
	return f, err
}

// ListSavedFilters returns the filters the user may use on the case
// list: their own filters plus the filters shared within their
// organization (J-04). Own filters come first, then shared ones,
// each in creation order.
func (s *Store) ListSavedFilters(userID, orgID int64) ([]SavedFilter, error) {
	rows, err := s.db.Query(savedFilterSelect+`
		WHERE f.user_id = ? OR (f.shared = 1 AND f.org_id = ?)
		ORDER BY (f.user_id = ?) DESC, f.id ASC`, userID, orgID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SavedFilter
	for rows.Next() {
		f, err := scanSavedFilter(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// GetSavedFilterForUser returns one saved filter when the user may
// apply it: their own, or one shared within their organization.
// Anything else is ErrNotFound, indistinguishable from a missing
// filter.
func (s *Store) GetSavedFilterForUser(id, userID, orgID int64) (SavedFilter, error) {
	return scanSavedFilter(s.db.QueryRow(savedFilterSelect+`
		WHERE f.id = ? AND (f.user_id = ? OR (f.shared = 1 AND f.org_id = ?))`,
		id, userID, orgID))
}

// DeleteSavedFilter removes a saved filter. Only the owner may
// delete it (a shared filter stays deletable only by its owner, not
// by colleagues who can use it).
func (s *Store) DeleteSavedFilter(id, userID int64) error {
	_, err := s.db.Exec(`DELETE FROM saved_filters WHERE id = ? AND user_id = ?`, id, userID)
	return err
}

// --- Case list filtering (S-01) --------------------------------------

// terminalCaseStatuses are the statuses after which a case no
// longer has work pending: an outgoing case that is closed, an
// incoming case that is answered, and a cancelled case either way.
// Deadline emphasis (overdue / due-soon) does not apply to them
// (D-02: the emphasis targets work still to be done), and none of
// them sits on the dashboard — a 中止・無効 case stays findable in
// the case list, it does not keep asking for work.
const terminalCaseStatuses = `('closed', 'answered', 'cancelled')`

// resolvedRecipientStatuses are the rows that need nothing more
// （完了・該当なし・対象外）; model.RecipientIsResolved in SQL.
const resolvedRecipientStatuses = `('done', 'not_applicable', 'excluded')`

// effectiveDeadlineExpr is model.Case.EffectiveDeadline in SQL:
// an external incoming case is chased by its internal deadline
// when one is set, everything else by its deadline. ” = none.
const effectiveDeadlineExpr = `(CASE WHEN c.kind='external_incoming' AND COALESCE(c.internal_deadline,'')<>'' THEN c.internal_deadline ELSE COALESCE(c.deadline,'') END)`

// recipientDeadlineExpr is one joined row r's chasing date (0022).
const recipientDeadlineExpr = `(CASE WHEN COALESCE(r.deadline_override,'')<>'' THEN r.deadline_override ELSE ` + effectiveDeadlineExpr + ` END)`

// actionWaitingCondition selects cases the viewing user's own unit
// still has to act on as a recipient （自部署の対応待ち）: its row is
// sent / drafting / returned on a case that is neither terminal nor
// still a draft. Not-sent rows are excluded — a draft has not been
// issued to anyone, and incoming recipients start as sent, so
// nothing real is hidden by that. Unassigned rows are included on
// purpose: nobody being named is exactly what the unit must see.
// Argument: orgID.
const actionWaitingCondition = `(c.status NOT IN ` + terminalCaseStatuses + ` AND c.status <> 'draft' AND EXISTS (
	SELECT 1 FROM case_recipients wr
	WHERE wr.case_id = c.id AND wr.org_id = ? AND wr.status IN ('sent', 'drafting', 'returned')
))`

// myOpenCasesCondition is the dashboard's 自分の担当案件: cases the
// user owns or is the named recipient assignee of, still open. A
// resolved row （完了・該当なし・対象外） does not keep a case on the
// assignee's list — the consolidating unit may still have to close
// the case, but that is the owner's work, and the owner leg covers
// it. Arguments: userID, userID.
const myOpenCasesCondition = `(c.status NOT IN ` + terminalCaseStatuses + ` AND (c.owner_user_id = ?
	OR EXISTS (SELECT 1 FROM case_recipients mr
	           WHERE mr.case_id = c.id AND mr.assigned_user_id = ?
	             AND mr.status NOT IN ` + resolvedRecipientStatuses + `)))`

// CaseFilter carries the case-list conditions of S-01: direction,
// keyword, status, owner, and deadline state. Deadline is "",
// "overdue" or "soon"; Review selects cases awaiting the user's
// side's approval （確認待ち・承認手続き中， the same predicate as the dashboard's
// approval part, J-06). Today and SoonLimit are ISO dates
// ("2006-01-02") bounding the deadline conditions; they are part of
// the filter so stored queries stay deterministic for the caller.
//
// Query is whitespace-separated keywords, all of which must match
// (AND; see keywordTermCondition for the fields and the privacy
// rules). There is no query language: no OR, no field syntax, no
// wildcards — % and _ are ordinary characters.
type CaseFilter struct {
	Direction   string
	Kind        string
	Query       string
	Status      string
	OwnerUserID int64
	Deadline    string
	Review      bool
	// OpenOnly drops the terminal statuses （締切・完了 / 提出済 /
	// 中止・無効）. Drafts stay: an unissued draft is open work, and
	// hiding it here would lose exactly the case somebody is
	// looking for. The list labels it that way.
	OpenOnly bool
	// Archived: "" excludes archived cases (daily work, the board),
	// "only" is the explicit archive search, "all" is both (the
	// case-list CSV export, which must not lose archived cases).
	// Keyword search itself is unchanged, so an archived case is
	// findable by title, UID, reference and every other term the
	// moment the filter asks for it.
	Archived string
	// DeadlineFrom / DeadlineTo bound the EFFECTIVE deadline (the
	// internal deadline of an external incoming case when one is
	// set, else the deadline — the same date overdue / due-soon
	// chase), inclusive, ISO dates, either end optional. It is a
	// deadline period, not a creation period, and the list says so.
	// A case with no effective deadline is outside any period
	// unless IncludeUndated asks for it too; IncludeUndated alone,
	// with no period, changes nothing.
	DeadlineFrom   string
	DeadlineTo     string
	IncludeUndated bool
	// OwnerOrgID is the consolidating unit （取りまとめ部署）,
	// RecipientOrgID a unit the case is addressed to （担当先）.
	// Both only ever narrow the visibility scope; naming a unit
	// whose cases the user cannot read returns nothing, never that
	// unit's cases.
	OwnerOrgID     int64
	RecipientOrgID int64
	// Dashboard work-list conditions, so a truncated dashboard
	// section can link to exactly the same set in the case list.
	// All three exclude terminal cases.
	Waiting       bool // 自部署の対応待ち (own-unit recipient row still to act on)
	Mine          bool // 自分の担当案件 (owned or assigned, still open)
	Consolidating bool // 自部署が取りまとめる未完了案件
	Today         string
	SoonLimit     string
	// SoonDays, when > 0, is the due-soon window the caller asked
	// for explicitly (the dashboard's 今後14日） instead of the
	// configured default; the web layer derives SoonLimit from it
	// and carries it in links and saved filters.
	SoonDays int
}

// pendingApprovalCondition selects cases awaiting approval by the
// viewing user's side:
//   - cases consolidated by the user's organization with at least
//     one recipient in 回答済 (answered) or 確認中 (reviewing) — the
//     consolidating unit's confirmation step (an incoming case's
//     department submissions count here too);
//   - incoming cases in 承認手続き中 (in_review) consolidated by the
//     user's organization — the internal approval before answering.
//
// Terminal cases are out: a closed case keeps its answered rows as
// the record, and they must not sit in 確認待ち for the next five
// years. Drafts are out too — nothing has been issued yet.
//
// Arguments: orgID, orgID.
const pendingApprovalCondition = `(c.status NOT IN ` + terminalCaseStatuses + ` AND c.status <> 'draft' AND (
	(c.owner_org_id = ? AND EXISTS (
		SELECT 1 FROM case_recipients pr
		WHERE pr.case_id = c.id AND pr.status IN ('answered', 'reviewing')
	))
	OR (c.direction = 'incoming' AND c.status = 'in_review' AND c.owner_org_id = ?)
))`

// --- Keyword search --------------------------------------------------

// caseUIDExpr is model.Case.UID in SQL, so the keyword can be one
// visibility-scoped query instead of loading every visible case
// into Go. It must stay in step with UID() and IsPeriodicCase():
// periodic is a cadence, the legacy flag, or a series / previous
// link, and a periodic case with no series yet uses its own ID.
const caseUIDExpr = `(CASE WHEN c.cadence <> '' OR c.is_periodic <> 0
		OR COALESCE(c.series_id, 0) <> 0 OR COALESCE(c.previous_case_id, 0) <> 0
	THEN 'SHK-P' || COALESCE(NULLIF(c.series_id, 0), c.id) || '-' || printf('%06d', c.id)
	ELSE 'SHK-' || printf('%06d', c.id) END)`

// maskedCaseUIDCondition also accepts the UID an export prints when
// the series-root case is not visible to this user (export.go
// exportCaseUID: the P part falls back to the case's own ID), so a
// UID copied out of a JSON export still finds its case. Only then:
// while the root is visible the in-app UID is the one UID, and
// P<own id> must not quietly match a case of another series. The
// root check is the read-visibility rule of visibility.go written
// against the root row. Arguments: orgID, orgID, userID, pattern.
const maskedCaseUIDCondition = `(COALESCE(c.series_id, 0) <> 0 AND c.series_id <> c.id
	AND NOT EXISTS (
		SELECT 1 FROM cases rc WHERE rc.id = c.series_id AND (
			? IN (rc.sender_org_id, rc.owner_org_id)
			OR EXISTS (SELECT 1 FROM case_recipients rvr
				WHERE rvr.case_id = rc.id AND rvr.org_id = ? AND rc.status <> 'draft')
			OR EXISTS (SELECT 1 FROM case_watchers rvw
				WHERE rvw.case_id = rc.id AND rvw.user_id = ?)
		)
	)
	AND ('SHK-P' || c.id || '-' || printf('%06d', c.id)) LIKE ? ESCAPE '\')`

// likePattern turns one keyword into a literal partial-match
// pattern: % and _ in a document number or filename are ordinary
// characters, never wildcards. SQLite LIKE is case-insensitive for
// ASCII, which is what UIDs and filenames need; Japanese has no
// case to fold.
func likePattern(term string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(term) + "%"
}

// keywordTermCondition is one keyword against one case. The caller
// ANDs one of these per keyword, always inside the read-visibility
// scope — visibility first, so an invisible case cannot be found,
// counted or probed by any field.
//
// Fields: title, UID (partial, case-insensitive, P series
// included, plus the masked export UID above), document / request
// number, basis, description, the names of the case's own units
// (sender, consolidating unit, recipients; current name and
// hierarchy path, and former names and paths from 0020's
// organization_name_history), and filenames the user may actually
// see.
//
// Filename privacy is the point of the last legs, and each leg
// repeats the rule of the screen it mirrors rather than trusting
// the case scope:
//   - case attachments are readable by every case viewer, so a
//     live attachment's name matches for them; a logically deleted
//     attachment never matches anyone (its name must not come back
//     through search any more than through its replacement);
//   - a submitted file is readable only by the consolidating unit
//     and the submitting unit (web canSeeSubmission, owner falling
//     back to sender exactly as there), so its name matches only
//     for them — never for a watcher or another recipient, who
//     could otherwise confirm a guessed filename one keyword at a
//     time. An accident-hidden file (0018) never matches anyone,
//     consolidating unit included.
//
// External-reference filenames follow exactly the submission
// rule above; final-reference filenames are consolidating-unit
// only. Hidden references never match. Comments and Q&A bodies,
// submission notes, document numbers, locations and hashes are
// deliberately not searched: the private threads stay private, a
// hidden comment has nothing to leak through, and this stays a
// ledger search.
//
// How it runs (0025): the condition is c.id IN (one UNION leg per
// searched source), so a keyword starts from the rows that carry
// the text instead of asking every visible case about every one of
// its recipients — at 20,000 cases and 400,000 references that
// per-case form took about 2.5 seconds for one rare keyword. A
// keyword of three or more characters restricts each leg through
// that source's FTS5 trigram table; a shorter one, which trigram
// cannot answer, scans each source table once with LIKE. Either
// way the leg then re-checks the ledger row with the exact LIKE
// conditions above, so the index only ever offers candidates: its
// wider case folding, a masked-UID candidate whose root is in fact
// visible, a stale or damaged row — none of them can show, count
// or confirm anything the ledger would not, and the outer
// visibility scope is unchanged. Organizations are matched once
// (current and former) and mapped to cases through sender,
// consolidating unit and recipients as they stand, so a recipient
// added or a case reassigned a minute ago is already right; a
// renamed parent changes every descendant's current path, so a
// descendant is findable by the parent's new name through its path
// and by its own former names through the history, while only the
// renamed row carries the old name itself.
//
// The CROSS JOINs fix each leg's join order at its source rows
// first. Left to itself the planner may start a filename leg from
// every case, which is the shape this replaced.
func keywordTermCondition(term string, orgID, userID int64) (string, []any) {
	p := likePattern(term)
	// Trigram answers three or more characters. Invalid UTF-8 or a
	// NUL would not tokenize as the characters LIKE sees, so those
	// take the scanning legs too, which are exact by construction.
	indexed := utf8.ValidString(term) && utf8.RuneCountInString(term) >= 3 &&
		!strings.ContainsRune(term, 0)
	// One quoted FTS5 phrase: the keyword is literal text, never
	// query syntax, so OR, NEAR, *, parentheses and % _ \ are
	// ordinary characters and a double quote is doubled.
	phrase := `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
	// from is one leg's FROM and the head of its WHERE: driven by
	// the source's trigram table when the keyword is long enough,
	// by the source table itself when it is not. The joins after
	// the source row are the same either way.
	from := func(fts, joined, scanned string) (string, []any) {
		if indexed {
			return ` FROM ` + fts + ` CROSS JOIN ` + joined +
				` WHERE ` + fts + ` MATCH ? AND `, []any{phrase}
		}
		return ` FROM ` + scanned + ` WHERE `, nil
	}
	var args []any
	leg := func(head, fts, joined, scanned, tail string, tailArgs ...any) string {
		f, fArgs := from(fts, joined, scanned)
		args = append(args, fArgs...)
		args = append(args, tailArgs...)
		return head + f + tail
	}
	// The matched organizations, once: current name or path, or a
	// former name or path.
	orgs := leg(`SELECT qo.id`, "search_organization_fts",
		`organizations qo ON qo.id = search_organization_fts.rowid`,
		`organizations qo`,
		`(qo.name LIKE ? ESCAPE '\' OR qo.path LIKE ? ESCAPE '\')`, p, p) +
		` UNION ` +
		leg(`SELECT qh.org_id`, "search_organization_history_fts",
			`organization_name_history qh ON qh.id = search_organization_history_fts.rowid`,
			`organization_name_history qh`,
			`(qh.old_name LIKE ? ESCAPE '\' OR qh.old_path LIKE ? ESCAPE '\')`, p, p)
	// The case leg aliases its row c on purpose: caseUIDExpr and
	// maskedCaseUIDCondition are written against c, and inside the
	// subquery that is this row, not the outer case.
	cases := leg(`SELECT c.id`, "search_case_fts",
		`cases c ON c.id = search_case_fts.rowid`, `cases c`,
		`(c.title LIKE ? ESCAPE '\'
			OR `+caseUIDExpr+` LIKE ? ESCAPE '\'
			OR `+maskedCaseUIDCondition+`
			OR c.doc_number LIKE ? ESCAPE '\'
			OR c.basis LIKE ? ESCAPE '\'
			OR c.description LIKE ? ESCAPE '\')`,
		p, p, orgID, orgID, userID, p, p, p, p)
	attachments := leg(`SELECT qa.case_id`, "search_attachment_fts",
		`attachments qa ON qa.id = search_attachment_fts.rowid`, `attachments qa`,
		`qa.deleted_at IS NULL AND qa.file_name LIKE ? ESCAPE '\'`, p)
	// A submitted file or reference: consolidating and submitting
	// units only, hidden for nobody.
	submitted := func(fts, table, alias string) string {
		rest := ` CROSS JOIN submissions qs ON qs.id = ` + alias + `.submission_id
			CROSS JOIN case_recipients qsr ON qsr.id = qs.case_recipient_id
			CROSS JOIN cases qc ON qc.id = qsr.case_id`
		return leg(`SELECT qsr.case_id`, fts,
			table+` `+alias+` ON `+alias+`.id = `+fts+`.rowid`+rest,
			table+` `+alias+rest,
			alias+`.hidden_at IS NULL AND `+alias+`.file_name LIKE ? ESCAPE '\'
			AND (COALESCE(NULLIF(qc.owner_org_id, 0), qc.sender_org_id) = ? OR qsr.org_id = ?)`,
			p, orgID, orgID)
	}
	files := submitted("search_submission_file_fts", "submission_files", "qf")
	links := submitted("search_submission_link_fts", "submission_links", "ql")
	finalRest := ` CROSS JOIN final_submissions qv ON qv.id = qfl.final_submission_id
			CROSS JOIN cases qc ON qc.id = qv.case_id`
	final := leg(`SELECT qv.case_id`, "search_final_link_fts",
		`final_submission_links qfl ON qfl.id = search_final_link_fts.rowid`+finalRest,
		`final_submission_links qfl`+finalRest,
		`qfl.hidden_at IS NULL AND qfl.file_name LIKE ? ESCAPE '\'
			AND COALESCE(NULLIF(qc.owner_org_id, 0), qc.sender_org_id) = ?`,
		p, orgID)
	q := `(c.id IN (WITH matched_orgs (id) AS MATERIALIZED (` + orgs + `)
		` + cases + `
		UNION SELECT id FROM cases
			WHERE sender_org_id IN (SELECT id FROM matched_orgs)
		UNION SELECT id FROM cases
			WHERE owner_org_id IN (SELECT id FROM matched_orgs)
		UNION SELECT case_id FROM case_recipients
			WHERE org_id IN (SELECT id FROM matched_orgs)
		UNION ` + attachments + `
		UNION ` + files + `
		UNION ` + links + `
		UNION ` + final + `))`
	return q, args
}

// caseFilterWhere builds the WHERE body shared by the count, the
// page and the unpaged list, so the three can never disagree about
// the set. It always starts from the read-visibility scope
// (visibility.go); every condition after it only narrows.
func caseFilterWhere(f CaseFilter, orgID, userID int64) (string, []any) {
	var q strings.Builder
	q.WriteString(visibleCaseSetCondition)
	args := []any{orgID, orgID, orgID, userID}
	switch f.Archived {
	case "only":
		q.WriteString(` AND c.archived_at IS NOT NULL`)
	case "all":
	default:
		q.WriteString(` AND c.archived_at IS NULL`)
	}
	if f.Direction != "" {
		q.WriteString(` AND c.direction = ?`)
		args = append(args, f.Direction)
	}
	if f.Kind != "" {
		q.WriteString(` AND c.kind = ?`)
		args = append(args, f.Kind)
	}
	if f.Status != "" {
		q.WriteString(` AND c.status = ?`)
		args = append(args, f.Status)
	}
	if f.OwnerUserID > 0 {
		q.WriteString(` AND c.owner_user_id = ?`)
		args = append(args, f.OwnerUserID)
	}
	if f.OpenOnly {
		q.WriteString(` AND c.status NOT IN ` + terminalCaseStatuses)
	}
	if f.OwnerOrgID > 0 {
		q.WriteString(` AND COALESCE(NULLIF(c.owner_org_id, 0), c.sender_org_id) = ?`)
		args = append(args, f.OwnerOrgID)
	}
	if f.RecipientOrgID > 0 {
		q.WriteString(` AND EXISTS (SELECT 1 FROM case_recipients fr
			WHERE fr.case_id = c.id AND fr.org_id = ?)`)
		args = append(args, f.RecipientOrgID)
	}
	if f.DeadlineFrom != "" || f.DeadlineTo != "" {
		period := effectiveDeadlineExpr + ` <> ''`
		if f.DeadlineFrom != "" {
			period += ` AND ` + effectiveDeadlineExpr + ` >= ?`
			args = append(args, f.DeadlineFrom)
		}
		if f.DeadlineTo != "" {
			period += ` AND ` + effectiveDeadlineExpr + ` <= ?`
			args = append(args, f.DeadlineTo)
		}
		if f.IncludeUndated {
			q.WriteString(` AND (` + effectiveDeadlineExpr + ` = '' OR (` + period + `))`)
		} else {
			q.WriteString(` AND (` + period + `)`)
		}
	}
	switch f.Deadline {
	case "overdue":
		q.WriteString(` AND ` + effectiveDeadlineExpr + ` <> '' AND ` + effectiveDeadlineExpr + ` < ?
			AND c.status NOT IN ` + terminalCaseStatuses)
		args = append(args, f.Today)
	case "soon":
		q.WriteString(` AND ` + effectiveDeadlineExpr + ` <> '' AND ` + effectiveDeadlineExpr + ` >= ? AND ` + effectiveDeadlineExpr + ` <= ?
			AND c.status NOT IN ` + terminalCaseStatuses)
		args = append(args, f.Today, f.SoonLimit)
	}
	if f.Review {
		q.WriteString(` AND ` + pendingApprovalCondition)
		args = append(args, orgID, orgID)
	}
	if f.Waiting {
		q.WriteString(` AND ` + actionWaitingCondition)
		args = append(args, orgID)
	}
	if f.Mine {
		q.WriteString(` AND ` + myOpenCasesCondition)
		args = append(args, userID, userID)
	}
	if f.Consolidating {
		q.WriteString(` AND c.owner_org_id = ? AND c.status NOT IN ` + terminalCaseStatuses)
		args = append(args, orgID)
	}
	// Keywords AND: strings.Fields also splits on the full-width
	// space a Japanese IME produces, so 「環境　調査」 is two
	// keywords, not one unmatchable phrase.
	for _, term := range strings.Fields(f.Query) {
		cond, termArgs := keywordTermCondition(term, orgID, userID)
		q.WriteString(` AND ` + cond)
		args = append(args, termArgs...)
	}
	return q.String(), args
}

// SearchCases returns every case visible to the user (the U-03 /
// C-09 visibility scope of ListCases) that also matches the filter,
// newest first. The exports want the whole set; the case list and
// each board column go through SearchCasesPage.
var ErrSearchTooLong = errors.New("search query too long")

// ValidateSearchQuery bounds keyword work: total, terms, term length.
func ValidateSearchQuery(q string) error {
	if utf8.RuneCountInString(q) > 500 {
		return ErrSearchTooLong
	}
	terms := strings.Fields(q)
	if len(terms) > 8 {
		return ErrSearchTooLong
	}
	for _, t := range terms {
		if utf8.RuneCountInString(t) > 100 {
			return ErrSearchTooLong
		}
	}
	return nil
}
func (s *Store) SearchCases(f CaseFilter, orgID, userID int64) ([]model.Case, error) {
	if err := ValidateSearchQuery(f.Query); err != nil {
		return nil, err
	}
	where, args := caseFilterWhere(f, orgID, userID)
	return s.queryCases(caseSelect+` WHERE `+where+` ORDER BY c.id DESC`, args...)
}

// CaseListPerPage is the case list's page size. Fixed on purpose:
// five years of cases is a few thousand rows, and a page-size
// setting is one more thing to explain, not a need.
const CaseListPerPage = 50

// BoardPerColumn is how many cards one board column renders: the
// newest 50 of that status, bounded in SQL per column, with the
// column's total stated and the rest one filtered case-list link
// away. Five years of closed cases must not be loaded, let alone
// rendered, to show this month's board — and a board is for work in
// hand, so the newest of each column is the honest slice, in the
// same newest-first order the list uses.
const BoardPerColumn = 50

// CasePage is one page of the case list with the counts the screen
// states. Page is the page actually returned: a request past the
// end (a stale link, a filter that shrank) lands on the last page
// instead of an empty table that looks like no results.
type CasePage struct {
	Cases   []model.Case
	Total   int
	Page    int // 1-based, clamped
	PerPage int
	Pages   int // at least 1, so an empty list is page 1 of 1
}

// First and Last are the 1-based positions of the rows shown, 0
// when nothing matched.
func (p CasePage) First() int {
	if len(p.Cases) == 0 {
		return 0
	}
	return (p.Page-1)*p.PerPage + 1
}

func (p CasePage) Last() int {
	if len(p.Cases) == 0 {
		return 0
	}
	return p.First() + len(p.Cases) - 1
}

// SearchCasesPage is SearchCases counted and paged without running
// an expensive keyword condition twice: one bare-ID query gives the
// total and order (20,000 IDs are trivial), then caseSelect and its
// progress subqueries run only for the page actually shown.
func (s *Store) SearchCasesPage(f CaseFilter, orgID, userID int64, page, perPage int) (CasePage, error) {
	if err := ValidateSearchQuery(f.Query); err != nil {
		return CasePage{}, err
	}
	if perPage <= 0 {
		perPage = CaseListPerPage
	}
	where, args := caseFilterWhere(f, orgID, userID)
	rows, err := s.db.Query(`SELECT c.id FROM cases c WHERE `+where+` ORDER BY c.id DESC`, args...)
	if err != nil {
		return CasePage{}, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return CasePage{}, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return CasePage{}, err
	}
	rows.Close()
	total := len(ids)
	pages := (total + perPage - 1) / perPage
	if pages < 1 {
		pages = 1
	}
	if page < 1 {
		page = 1
	}
	if page > pages {
		page = pages
	}
	out := CasePage{Total: total, Page: page, PerPage: perPage, Pages: pages}
	if total == 0 {
		return out, nil
	}
	start := (page - 1) * perPage
	end := min(start+perPage, total)
	pageIDs := ids[start:end]
	marks := strings.TrimSuffix(strings.Repeat("?,", len(pageIDs)), ",")
	pageArgs := make([]any, len(pageIDs))
	for i, id := range pageIDs {
		pageArgs[i] = id
	}
	cases, err := s.queryCases(caseSelect+` WHERE c.id IN (`+marks+`) ORDER BY c.id DESC`, pageArgs...)
	if err != nil {
		return CasePage{}, err
	}
	out.Cases = cases
	return out, nil
}
