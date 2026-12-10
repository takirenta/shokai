package store

import (
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"shokai/internal/model"
)

var (
	ErrNextEditionExists  = errors.New("next edition already exists")
	ErrInvalidEditionLink = errors.New("invalid edition link")
)

// AdvanceDateOneYear advances YYYY-MM-DD by one year. Feb 29 becomes
// Feb 28 in a non-leap year (not Mar 1). Invalid/empty input is kept.
func AdvanceDateOneYear(s string) string {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return s
	}
	y, m, d := t.Year()+1, t.Month(), t.Day()
	for d > 28 && time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Month() != m {
		d--
	}
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
}

var (
	eraYearRe  = regexp.MustCompile(`(令和|平成|昭和)(元|[0-9]+|[０-９]+)(年度|年)`)
	westYearRe = regexp.MustCompile(`([0-9]{4}|[０-９]{4})(年度|年)`)
)

func bumpDigits(s string) string {
	full := strings.ContainsAny(s, "０１２３４５６７８９")
	ascii := strings.NewReplacer("０", "0", "１", "1", "２", "2", "３", "3", "４", "4", "５", "5", "６", "6", "７", "7", "８", "8", "９", "9").Replace(s)
	n, _ := strconv.Atoi(ascii)
	out := strconv.Itoa(n + 1)
	if full {
		out = strings.NewReplacer("0", "０", "1", "１", "2", "２", "3", "３", "4", "４", "5", "５", "6", "６", "7", "７", "8", "８", "9", "９").Replace(out)
	}
	return out
}

// AdvanceTitleYear advances only clear year markers: 令和8年度,
// 令和元年, 2026年度, 2026年 (and full-width digits). Other numbers,
// such as 第8回 or document numbers, are untouched.
func AdvanceTitleYear(s string) string {
	s = eraYearRe.ReplaceAllStringFunc(s, func(m string) string {
		g := eraYearRe.FindStringSubmatch(m)
		if g[2] == "元" {
			return g[1] + "2" + g[3]
		}
		return g[1] + bumpDigits(g[2]) + g[3]
	})
	return westYearRe.ReplaceAllStringFunc(s, func(m string) string {
		g := westYearRe.FindStringSubmatch(m)
		return bumpDigits(g[1]) + g[2]
	})
}

func (s *Store) nextCaseID(id int64) (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COALESCE((SELECT id FROM cases WHERE previous_case_id=?),0)`, id).Scan(&n)
	return n, err
}

// CreateNextEdition is DuplicateCase plus durable annual linkage:
// title year and deadline advance one year, questions remember their
// source, and both cases are marked periodic. Answers, comments,
// threads, reminders, watchers, attachments and history are not copied.
func (s *Store) CreateNextEdition(srcID, ownerUserID int64) (int64, error) {
	src, err := s.GetCase(srcID)
	if err != nil {
		return 0, err
	}
	if n, err := s.nextCaseID(srcID); err != nil {
		return 0, err
	} else if n != 0 {
		return 0, ErrNextEditionExists
	}
	qs, err := s.ListQuestions(srcID)
	if err != nil {
		return 0, err
	}
	for i := range qs {
		qs[i].PreviousQuestionID = qs[i].ID
		qs[i].ID = 0
	}
	recs, err := s.ListRecipients(srcID)
	if err != nil {
		return 0, err
	}
	orgs := make([]int64, 0, len(recs))
	for _, r := range recs {
		orgs = append(orgs, r.OrgID)
	}
	series := src.SeriesID
	if series == 0 {
		series = src.ID
	}
	if _, err = s.db.Exec(`UPDATE cases SET series_id=?, is_periodic=1, updated_at=? WHERE id=?`, series, Now(), srcID); err != nil {
		return 0, err
	}
	status := model.CaseDraft
	if src.Direction == model.DirectionIncoming {
		status = model.CaseNotStarted
	}
	return s.CreateCase(NewCase{Direction: src.Direction, Kind: src.Kind, OwnerOrgID: src.OwnerOrgID, Title: AdvanceTitleYear(src.Title), Description: src.Description,
		SenderOrgID: src.SenderOrgID, OwnerUserID: ownerUserID, Deadline: AdvanceDateOneYear(src.Deadline), InternalDeadline: AdvanceDateOneYear(src.InternalDeadline), Status: status,
		Questions: qs, RecipientOrg: orgs, ResponseMethod: src.ResponseMethod, Basis: src.Basis, ApproverUserID: src.ApproverUserID,
		PreviousCaseID: srcID, SeriesID: series, IsPeriodic: true})
}

// VisibleEditions returns only editions the user may read. Invisible
// editions are omitted entirely, including their existence in counts.
func (s *Store) VisibleEditions(c model.Case, orgID, userID int64) ([]model.Case, error) {
	if c.SeriesID == 0 {
		return []model.Case{c}, nil
	}
	rows, err := s.db.Query(caseSelect+` WHERE c.series_id=? AND `+visibleCaseCondition, c.SeriesID, orgID, orgID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Case
	for rows.Next() {
		x, err := scanCase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := periodicBasis(out[i])
		b, _ := periodicBasis(out[j])
		if a != b {
			return a < b
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}
func (s *Store) PreviousVisible(c model.Case, orgID, userID int64) (*model.Case, error) {
	if c.PreviousCaseID == 0 {
		return nil, nil
	}
	p, err := s.GetCaseVisible(c.PreviousCaseID, orgID, userID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &p, nil
}
func (s *Store) NextVisible(c model.Case, orgID, userID int64) (*model.Case, error) {
	id, err := s.nextCaseID(c.ID)
	if err != nil || id == 0 {
		return nil, err
	}
	p, err := s.GetCaseVisible(id, orgID, userID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &p, nil
}

// LinkCandidates: same direction and sender, organization involved
// (watcher-only access is not enough), no next edition, not this series.
func (s *Store) LinkCandidates(c model.Case, orgID int64) ([]model.Case, error) {
	rows, err := s.db.Query(caseSelect+` WHERE `+involvedCaseCondition+`
	 AND c.id<>? AND c.direction=? AND c.kind=? AND c.sender_org_id=? AND COALESCE(c.owner_org_id,0)=?
	 AND NOT EXISTS(SELECT 1 FROM cases n WHERE n.previous_case_id=c.id)
	 AND (?=0 OR COALESCE(c.series_id,0)<>?)
	 ORDER BY COALESCE(NULLIF(c.deadline,''),NULLIF(c.sent_date,''),c.created_at) DESC, c.id DESC LIMIT 100`,
		orgID, orgID, c.ID, c.Direction, c.Kind, c.SenderOrgID, c.OwnerOrgID, c.SeriesID, c.SeriesID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Case
	for rows.Next() {
		x, err := scanCase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Store) LinkPreviousEdition(currentID, previousID, orgID int64) error {
	cur, err := s.GetCaseInvolved(currentID, orgID)
	if err != nil {
		return ErrInvalidEditionLink
	}
	prev, err := s.GetCaseInvolved(previousID, orgID)
	if err != nil {
		return ErrInvalidEditionLink
	}
	if cur.ID == prev.ID || cur.PreviousCaseID != 0 || cur.Direction != prev.Direction || cur.Kind != prev.Kind || cur.SenderOrgID != prev.SenderOrgID || cur.OwnerOrgID != prev.OwnerOrgID {
		return ErrInvalidEditionLink
	}
	if cur.SeriesID != 0 && cur.SeriesID == prev.SeriesID {
		return ErrInvalidEditionLink
	}
	if n, err := s.nextCaseID(prev.ID); err != nil {
		return err
	} else if n != 0 {
		return ErrInvalidEditionLink
	}
	// Cycle check even if series IDs were somehow inconsistent.
	for id := prev.ID; id != 0; {
		if id == cur.ID {
			return ErrInvalidEditionLink
		}
		x, err := s.GetCase(id)
		if err != nil {
			return err
		}
		id = x.PreviousCaseID
	}
	series := prev.SeriesID
	if series == 0 {
		series = prev.ID
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE cases SET series_id=?,is_periodic=1 WHERE id=?`, series, prev.ID); err != nil {
		return err
	}
	if cur.SeriesID != 0 {
		if _, err = tx.Exec(`UPDATE cases SET series_id=?,is_periodic=1 WHERE series_id=?`, series, cur.SeriesID); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`UPDATE cases SET previous_case_id=?,series_id=?,is_periodic=1,updated_at=? WHERE id=? AND previous_case_id IS NULL`, prev.ID, series, Now(), cur.ID); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) SetPeriodic(id int64, v bool) error {
	n := 0
	if v {
		n = 1
	}
	_, err := s.db.Exec(`UPDATE cases SET is_periodic=?,updated_at=? WHERE id=?`, n, Now(), id)
	return err
}

// MatchQuestions maps current question ID -> previous question.
// Durable copied-question links first; otherwise exact position,
// label and type. A type change is never treated as the same item.
func MatchQuestions(cur, prev []model.Question) map[int64]model.Question {
	byID := map[int64]model.Question{}
	for _, q := range prev {
		byID[q.ID] = q
	}
	out := map[int64]model.Question{}
	used := map[int64]bool{}
	for _, q := range cur {
		if p, ok := byID[q.PreviousQuestionID]; ok && p.Type == q.Type {
			out[q.ID] = p
			used[p.ID] = true
		}
	}
	for _, q := range cur {
		if _, ok := out[q.ID]; ok {
			continue
		}
		for _, p := range prev {
			if !used[p.ID] && p.Position == q.Position && p.Label == q.Label && p.Type == q.Type {
				out[q.ID] = p
				used[p.ID] = true
				break
			}
		}
	}
	return out
}

// PreviousSubmittedAnswers returns the previous visible case and the
// same organization's submitted (never draft) values by current
// question ID. An invisible previous case yields nothing.
func (s *Store) PreviousSubmittedAnswers(c model.Case, orgID, userID int64) (*model.Case, map[int64]string, error) {
	return s.PreviousSubmittedAnswersFor(c, orgID, orgID, userID)
}
func (s *Store) PreviousSubmittedAnswersFor(c model.Case, viewerOrgID, orgID, userID int64) (*model.Case, map[int64]string, error) {
	prev, err := s.PreviousVisible(c, viewerOrgID, userID)
	if err != nil || prev == nil {
		return prev, nil, err
	}
	curQ, err := s.ListQuestions(c.ID)
	if err != nil {
		return nil, nil, err
	}
	prevQ, err := s.ListQuestions(prev.ID)
	if err != nil {
		return nil, nil, err
	}
	recs, err := s.ListRecipients(prev.ID)
	if err != nil {
		return nil, nil, err
	}
	var rid int64
	for _, r := range recs {
		if r.OrgID == orgID {
			rid = r.ID
		}
	}
	if rid == 0 {
		return prev, map[int64]string{}, nil
	}
	answers, err := s.CaseAnswers(prev.ID)
	if err != nil {
		return nil, nil, err
	} // submitted only
	vals := map[int64]string{}
	for _, a := range answers {
		if a.CaseRecipientID == rid && a.Value != "" {
			vals[a.QuestionID] = a.Value
		}
	}
	out := map[int64]string{}
	for qid, p := range MatchQuestions(curQ, prevQ) {
		if v, ok := vals[p.ID]; ok {
			out[qid] = v
		}
	}
	return prev, out, nil
}

type PeriodicDue struct {
	Case                          model.Case
	Basis, BasisDate, Anniversary string
	Days                          int
}

func periodicBasis(c model.Case) (string, string) {
	if c.Deadline != "" {
		return c.Deadline, "回答期限"
	}
	if c.SentDate != "" {
		return c.SentDate, "発出日"
	}
	return c.CreatedAt.In(time.FixedZone("JST", 9*60*60)).Format("2006-01-02"), "作成日"
}

// PeriodicDueWindow: anniversary of deadline, else sent date, else
// creation date; shown from 45 days before through 30 days after.
// Missed years roll to the next anniversary rather than nagging forever.
func PeriodicDueWindow(c model.Case, today time.Time) (PeriodicDue, bool) {
	base, label := periodicBasis(c)
	b, err := time.Parse("2006-01-02", base)
	if err != nil {
		return PeriodicDue{}, false
	}
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	ann := b
	for !ann.After(b) || ann.Before(today.AddDate(0, 0, -30)) {
		s := AdvanceDateOneYear(ann.Format("2006-01-02"))
		ann, _ = time.Parse("2006-01-02", s)
	}
	days := int(ann.Sub(today).Hours() / 24)
	if days < -30 || days > 45 {
		return PeriodicDue{}, false
	}
	return PeriodicDue{Case: c, Basis: label, BasisDate: base, Anniversary: ann.Format("2006-01-02"), Days: days}, true
}
func (s *Store) ListPeriodicDue(orgID int64, today time.Time) ([]PeriodicDue, error) {
	// Involved organizations only: watcher-only users cannot act.
	rows, err := s.db.Query(caseSelect+` WHERE `+involvedCaseCondition+` AND c.is_periodic=1
	 AND NOT EXISTS(SELECT 1 FROM cases n WHERE n.previous_case_id=c.id)`, orgID, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PeriodicDue
	for rows.Next() {
		c, err := scanCase(rows)
		if err != nil {
			return nil, err
		}
		if d, ok := PeriodicDueWindow(c, today); ok {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Days < out[j].Days })
	return out, rows.Err()
}
