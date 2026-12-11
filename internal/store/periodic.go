package store

import (
	"database/sql"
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
	ErrInvalidCadence     = errors.New("invalid cadence")
	ErrCadenceLocked      = errors.New("a linked series cannot become one-off")
	ErrCadenceOtherOwner  = errors.New("series has editions owned by another unit")
)

// cadenceMonths is the step of one edition. Unknown/one-off is 0.
func cadenceMonths(cadence string) int {
	switch cadence {
	case model.CadenceMonthly:
		return 1
	case model.CadenceQuarterly:
		return 3
	case model.CadenceAnnual:
		return 12
	}
	return 0
}

// normalizeCadence resolves a caller that only set the legacy
// periodic flag (annual, the old model) and rejects unknown values.
func normalizeCadence(cadence string, periodic bool) (string, error) {
	if !model.ValidCadence(cadence) {
		return "", ErrInvalidCadence
	}
	if cadence == "" && periodic {
		return model.CadenceAnnual, nil
	}
	return cadence, nil
}

// dateAnchorDay is the day-of-month of a YYYY-MM-DD date, 0 if none.
func dateAnchorDay(s string) int {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return 0
	}
	return t.Day()
}

// advanceDateMonths moves YYYY-MM-DD by whole months, clamping to
// the target month's last day. anchor is the day the deadline was
// originally set for (0 = the date's own day): Jan 31 monthly
// becomes Feb 28, and with the anchor kept, Mar 31 — a month-end
// report stays month-end instead of drifting to the 28th.
// Invalid/empty input is kept as is.
func advanceDateMonths(s string, months, anchor int) string {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return s
	}
	if anchor < 1 || anchor > 31 {
		anchor = t.Day()
	}
	first := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, months, 0)
	last := first.AddDate(0, 1, -1).Day()
	day := anchor
	if day > last {
		day = last
	}
	return time.Date(first.Year(), first.Month(), day, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
}

// AdvanceDateByCadence advances a date one edition of the cadence.
func AdvanceDateByCadence(s, cadence string, anchor int) string {
	if n := cadenceMonths(cadence); n > 0 {
		return advanceDateMonths(s, n, anchor)
	}
	return s
}

// AdvanceDateOneYear advances YYYY-MM-DD by one year. Feb 29 becomes
// Feb 28 in a non-leap year (not Mar 1). Invalid/empty input is kept.
func AdvanceDateOneYear(s string) string { return advanceDateMonths(s, 12, 0) }

var (
	eraYearRe  = regexp.MustCompile(`(令和|平成|昭和)(元|[0-9]+|[０-９]+)(年度|年)`)
	westYearRe = regexp.MustCompile(`([0-9]{4}|[０-９]{4})(年度|年)`)

	// Clear month markers need a year: a bare 12月分 does not say
	// which year follows, and 2026年度12月 is a fiscal-year month
	// whose successor depends on the fiscal calendar, so neither
	// is touched.
	eraMonthRe  = regexp.MustCompile(`(令和|平成|昭和)(元|[0-9０-９]+)年([0-9０-９]{1,2})月`)
	westMonthRe = regexp.MustCompile(`([0-9０-９]{4})年([0-9０-９]{1,2})月`)

	// Clear quarter markers likewise need a year.
	eraQuarterRe  = regexp.MustCompile(`(令和|平成|昭和)(元|[0-9０-９]+)(年度|年)(第([1-4１-４])四半期| ?[Qq]([1-4１-４]))`)
	westQuarterRe = regexp.MustCompile(`([0-9０-９]{4})(年度|年)(第([1-4１-４])四半期| ?[Qq]([1-4１-４]))`)
	westQRe       = regexp.MustCompile(`([0-9０-９]{4})( ?[Qq])([1-4１-４])`)
)

var toASCII = strings.NewReplacer("０", "0", "１", "1", "２", "2", "３", "3", "４", "4", "５", "5", "６", "6", "７", "7", "８", "8", "９", "9")
var toFull = strings.NewReplacer("0", "０", "1", "１", "2", "２", "3", "３", "4", "４", "5", "５", "6", "６", "7", "７", "8", "８", "9", "９")

func parseDigits(s string) int {
	n, _ := strconv.Atoi(toASCII.Replace(s))
	return n
}

// formatLike renders n in the digit style (and zero padding) of the
// marker it replaces: 09 stays two digits, ９ stays full-width.
func formatLike(n int, template string) string {
	out := strconv.Itoa(n)
	if strings.HasPrefix(toASCII.Replace(template), "0") {
		for len(out) < len([]rune(template)) {
			out = "0" + out
		}
	}
	if strings.ContainsAny(template, "０１２３４５６７８９") {
		out = toFull.Replace(out)
	}
	return out
}

func bumpDigits(s string) string { return formatLike(parseDigits(s)+1, s) }

// bumpEraYear advances an era year token; 元 becomes 2.
func bumpEraYear(s string) string {
	if s == "元" {
		return "2"
	}
	return bumpDigits(s)
}

// AdvanceTitleYear advances only clear year markers: 令和8年度,
// 令和元年, 2026年度, 2026年, 2026Q3 (and full-width digits). Other
// numbers, such as 第8回 or document numbers, are untouched.
func AdvanceTitleYear(s string) string {
	s = eraYearRe.ReplaceAllStringFunc(s, func(m string) string {
		g := eraYearRe.FindStringSubmatch(m)
		return g[1] + bumpEraYear(g[2]) + g[3]
	})
	s = westYearRe.ReplaceAllStringFunc(s, func(m string) string {
		g := westYearRe.FindStringSubmatch(m)
		return bumpDigits(g[1]) + g[2]
	})
	return westQRe.ReplaceAllStringFunc(s, func(m string) string {
		g := westQRe.FindStringSubmatch(m)
		return bumpDigits(g[1]) + g[2] + g[3]
	})
}

// advanceTitleMonths advances clear year+month markers by months:
// 2026年12月分 -> 2027年1月分, 令和8年12月 -> 令和9年1月. It reports
// whether any valid marker was found.
func advanceTitleMonths(s string, months int) (string, bool) {
	found := false
	shift := func(year, month string, era bool) (string, string, bool) {
		m := parseDigits(month)
		if m < 1 || m > 12 {
			return year, month, false
		}
		total := m - 1 + months
		years, m := total/12, total%12+1
		for ; years > 0; years-- {
			if era {
				year = bumpEraYear(year)
			} else {
				year = bumpDigits(year)
			}
		}
		return year, formatLike(m, month), true
	}
	s = eraMonthRe.ReplaceAllStringFunc(s, func(m string) string {
		g := eraMonthRe.FindStringSubmatch(m)
		y, mo, ok := shift(g[2], g[3], true)
		if !ok {
			return m
		}
		found = true
		return g[1] + y + "年" + mo + "月"
	})
	s = westMonthRe.ReplaceAllStringFunc(s, func(m string) string {
		g := westMonthRe.FindStringSubmatch(m)
		y, mo, ok := shift(g[1], g[2], false)
		if !ok {
			return m
		}
		found = true
		return y + "年" + mo + "月"
	})
	return s, found
}

// advanceTitleQuarter advances clear quarter markers one quarter:
// 2026年度第3四半期 -> 第4四半期, 第4四半期 -> 翌年度第1四半期,
// 2026年Q3 / 2026Q3 likewise.
func advanceTitleQuarter(s string) (string, bool) {
	found := false
	// next returns the year token and quarter digit after one step.
	next := func(year, q string, era bool) (string, string) {
		n := parseDigits(q) + 1
		if n > 4 {
			n = 1
			if era {
				year = bumpEraYear(year)
			} else {
				year = bumpDigits(year)
			}
		}
		return year, formatLike(n, q)
	}
	rebuild := func(g []string, year string, era bool) string {
		// g[3] is 年度/年, g[4] the whole quarter part, g[5]/g[6]
		// the digit of 第N四半期 / QN.
		if g[5] != "" {
			y, q := next(year, g[5], era)
			return y + g[3] + "第" + q + "四半期"
		}
		y, q := next(year, g[6], era)
		return y + g[3] + strings.TrimSuffix(g[4], g[6]) + q
	}
	s = eraQuarterRe.ReplaceAllStringFunc(s, func(m string) string {
		g := eraQuarterRe.FindStringSubmatch(m)
		found = true
		return g[1] + rebuild(g, g[2], true)
	})
	s = westQuarterRe.ReplaceAllStringFunc(s, func(m string) string {
		g := westQuarterRe.FindStringSubmatch(m)
		// Shift groups to the era shape rebuild expects.
		found = true
		return rebuild([]string{g[0], "", g[1], g[2], g[3], g[4], g[5]}, g[1], false)
	})
	if found {
		return s, true
	}
	s = westQRe.ReplaceAllStringFunc(s, func(m string) string {
		g := westQRe.FindStringSubmatch(m)
		found = true
		y, q := next(g[1], g[3], false)
		return y + g[2] + q
	})
	return s, found
}

// AdvanceTitle advances a case title one edition of the cadence,
// touching only clear markers for that rhythm. A monthly title with
// no year+month, or a quarterly one with neither a quarter nor a
// year+month, is left alone for a person to retitle.
func AdvanceTitle(s, cadence string) string {
	switch cadence {
	case model.CadenceMonthly:
		out, _ := advanceTitleMonths(s, 1)
		return out
	case model.CadenceQuarterly:
		if out, ok := advanceTitleQuarter(s); ok {
			return out
		}
		out, _ := advanceTitleMonths(s, 3)
		return out
	case model.CadenceAnnual:
		return AdvanceTitleYear(s)
	}
	return s
}

func (s *Store) nextCaseID(id int64) (int64, error) { return nextCaseIDQ(s.db, id) }
func nextCaseIDQ(q querier, id int64) (int64, error) {
	var n int64
	err := q.QueryRow(`SELECT COALESCE((SELECT id FROM cases WHERE previous_case_id=?),0)`, id).Scan(&n)
	return n, err
}

// CreateNextEdition is the programmatic next edition: the
// preview's defaults (next_edition.go). The web flow always goes
// through PlanNextEdition and a person's choices; this path exists
// for seed data and tests, and keeps an abolished recipient with no
// usable successor rather than dropping what nobody decided to
// drop. Clear title markers and both deadlines advance one edition
// of the cadence (a one-off case becomes annual), questions
// remember their source, and current templates, valid people and
// watchers cross over. Answers, submissions, comments, threads,
// reminders and history never do. Nothing is scheduled or sent.
func (s *Store) CreateNextEdition(srcID, ownerUserID int64) (int64, error) {
	if n, err := s.nextCaseID(srcID); err != nil {
		return 0, err
	} else if n != 0 {
		return 0, ErrNextEditionExists
	}
	plan, err := s.PlanNextEdition(srcID, ownerUserID)
	if err != nil {
		return 0, err
	}
	return s.CreateNextEditionWithChoices(srcID, ownerUserID, plan.DefaultChoices())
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

// EditionHistoryDefault is how many editions the case page's
// periodic table shows before it is expanded: a year of a monthly
// report. After five years that table is sixty rows under every
// monthly case, which is the ledger burying the case it is about.
const EditionHistoryDefault = 12

// LatestVisibleEditions is the newest limit visible editions, still
// in edition order, with the total number of VISIBLE editions —
// the count the screen offers to expand to. Invisible editions are
// in neither: the total must not tell a watcher of one edition how
// many editions they cannot read. limit <= 0 means all of them.
//
// The whole visible series is read and then cut, on purpose: a
// series is tens of rows, the edition order is the basis date
// (deadline, else sent date, else creation), and one ordering rule
// in one place is worth more than a second one in SQL.
func (s *Store) LatestVisibleEditions(c model.Case, orgID, userID int64, limit int) ([]model.Case, int, error) {
	all, err := s.VisibleEditions(c, orgID, userID)
	if err != nil {
		return nil, 0, err
	}
	if limit > 0 && len(all) > limit {
		return all[len(all)-limit:], len(all), nil
	}
	return all, len(all), nil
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
// (watcher-only access is not enough), no next edition, not this series,
// and a compatible cadence.
func (s *Store) LinkCandidates(c model.Case, orgID int64) ([]model.Case, error) {
	rows, err := s.db.Query(caseSelect+` WHERE `+involvedCaseCondition+`
	 AND c.id<>? AND c.direction=? AND c.kind=? AND c.sender_org_id=? AND COALESCE(c.owner_org_id,0)=?
	 AND c.archived_at IS NULL
	 AND NOT EXISTS(SELECT 1 FROM cases n WHERE n.previous_case_id=c.id)
	 AND (?=0 OR COALESCE(c.series_id,0)<>?) AND (?='' OR c.cadence='' OR c.cadence=?)
	 ORDER BY COALESCE(NULLIF(c.deadline,''),NULLIF(c.sent_date,''),c.created_at) DESC, c.id DESC LIMIT 100`,
		orgID, orgID, c.ID, c.Direction, c.Kind, c.SenderOrgID, c.OwnerOrgID, c.SeriesID, c.SeriesID, c.Cadence, c.Cadence)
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
		if cadencesCompatible(c.Cadence, x.Cadence) {
			out = append(out, x)
		}
	}
	return out, rows.Err()
}

// cadencesCompatible: a one-off case can join any series (it adopts
// the series cadence), but a monthly series never silently absorbs
// a quarterly case.
func cadencesCompatible(a, b string) bool { return a == "" || b == "" || a == b }

func (s *Store) LinkPreviousEdition(currentID, previousID, orgID int64) error {
	cur, err := s.GetCaseInvolved(currentID, orgID)
	if err != nil {
		return ErrInvalidEditionLink
	}
	prev, err := s.GetCaseInvolved(previousID, orgID)
	if err != nil {
		return ErrInvalidEditionLink
	}
	if err := s.ensureSeriesWritable(cur); err != nil {
		return err
	}
	if err := s.ensureSeriesWritable(prev); err != nil {
		return err
	}
	if cur.ID == prev.ID || cur.PreviousCaseID != 0 || cur.Direction != prev.Direction || cur.Kind != prev.Kind || cur.SenderOrgID != prev.SenderOrgID || cur.OwnerOrgID != prev.OwnerOrgID || !cadencesCompatible(cur.Cadence, prev.Cadence) {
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
	cadence := prev.Cadence
	if cadence == "" {
		cadence = cur.Cadence
	}
	if cadence == "" {
		cadence = model.CadenceAnnual // linking two one-offs: the old default
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := ensureSeriesWritableQ(tx, cur); err != nil {
		return err
	}
	if err := ensureSeriesWritableQ(tx, prev); err != nil {
		return err
	}
	if n, err := nextCaseIDQ(tx, prev.ID); err != nil || n != 0 {
		if err != nil {
			return err
		}
		return ErrInvalidEditionLink
	}
	if _, err = tx.Exec(`UPDATE cases SET series_id=?,is_periodic=1,cadence=? WHERE series_id=? OR id=?`, series, cadence, series, prev.ID); err != nil {
		return err
	}
	if cur.SeriesID != 0 {
		if _, err = tx.Exec(`UPDATE cases SET series_id=?,is_periodic=1,cadence=? WHERE series_id=?`, series, cadence, cur.SeriesID); err != nil {
			return err
		}
	}
	res, err := tx.Exec(`UPDATE cases SET previous_case_id=?,series_id=?,is_periodic=1,cadence=?,updated_at=? WHERE id=? AND previous_case_id IS NULL`, prev.ID, series, cadence, Now(), cur.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrInvalidEditionLink
	}
	return tx.Commit()
}

// CheckCadenceChange validates a cadence edit before anything is
// saved: unknown values are rejected, and a case already linked
// into a series cannot become one-off (the chain would lie).
// Changing the rhythm of a linked case is allowed and applies to
// the whole series.
func (s *Store) CheckCadenceChange(c model.Case, cadence string) error {
	return checkCadenceChangeQ(s.db, c, cadence)
}
func checkCadenceChangeQ(q querier, c model.Case, cadence string) error {
	if !model.ValidCadence(cadence) {
		return ErrInvalidCadence
	}
	if c.SeriesID != 0 && cadence != c.EffectiveCadence() {
		var n int
		if err := q.QueryRow(`SELECT COUNT(*) FROM cases WHERE series_id=? AND owner_org_id<>?`, c.SeriesID, c.OwnerOrgID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrCadenceOtherOwner
		}
	}
	if cadence != "" {
		return nil
	}
	next, err := nextCaseIDQ(q, c.ID)
	if err != nil {
		return err
	}
	if c.SeriesID != 0 || c.PreviousCaseID != 0 || next != 0 {
		return ErrCadenceLocked
	}
	return nil
}

// applyCadence writes cadence (and the legacy flag) to the case, or
// to its whole series when it has one.
func applyCadence(db interface {
	Exec(string, ...any) (sql.Result, error)
}, c model.Case, cadence string) error {
	if cadence == c.EffectiveCadence() {
		// No change: do not touch the rest of the series (an
		// archived edition's updated_at is not this edit's to move).
		return nil
	}
	periodic := 0
	if cadence != "" {
		periodic = 1
	}
	if c.SeriesID != 0 {
		_, err := db.Exec(`UPDATE cases SET cadence=?,is_periodic=?,updated_at=? WHERE series_id=? AND owner_org_id=?`, cadence, periodic, Now(), c.SeriesID, c.OwnerOrgID)
		return err
	}
	_, err := db.Exec(`UPDATE cases SET cadence=?,is_periodic=?,updated_at=? WHERE id=?`, cadence, periodic, Now(), c.ID)
	return err
}

func (s *Store) SetCadence(id int64, cadence string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	c, err := scanCase(tx.QueryRow(caseSelect+` WHERE c.id = ?`, id))
	if err != nil {
		return err
	}
	if err := ensureSeriesWritableQ(tx, c); err != nil {
		return err
	}
	if err := checkCadenceChangeQ(tx, c, cadence); err != nil {
		return err
	}
	if err := applyCadence(tx, c, cadence); err != nil {
		return err
	}
	return tx.Commit()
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
	// The latest submitted VERSION (0022), never a draft and never
	// an overwritten cache. Rows written before versions existed
	// and never resubmitted fall back to their submitted cache.
	vals, err := s.LatestFormValues(rid)
	if err != nil {
		return nil, nil, err
	}
	if vals == nil {
		answers, err := s.CaseAnswers(prev.ID)
		if err != nil {
			return nil, nil, err
		}
		vals = map[int64]string{}
		for _, a := range answers {
			if a.CaseRecipientID == rid && a.Value != "" {
				vals[a.QuestionID] = a.Value
			}
		}
	}
	for qid, v := range vals {
		if v == "" {
			delete(vals, qid)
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

// periodicWindow is how far around the next edition's date the
// dashboard prompt shows: a monthly report must not nag 45 days
// ahead (that is before the previous one is even due).
func periodicWindow(cadence string) (before, after int) {
	switch cadence {
	case model.CadenceMonthly:
		return 10, 10
	case model.CadenceQuarterly:
		return 21, 21
	}
	return 45, 30
}

// PeriodicDueWindow: the next edition's date from the deadline,
// else sent date, else creation date, stepped by the cadence and
// shown only inside that cadence's window (monthly 10 days either
// side, quarterly 21, annual 45 before to 30 after). Missed
// editions roll to the next date rather than nagging forever.
// Anniversary keeps its old field name for the dashboard template.
func PeriodicDueWindow(c model.Case, today time.Time) (PeriodicDue, bool) {
	cadence := c.EffectiveCadence()
	if cadence == "" {
		cadence = model.CadenceAnnual
	}
	before, after := periodicWindow(cadence)
	base, label := periodicBasis(c)
	b, err := time.Parse("2006-01-02", base)
	if err != nil {
		return PeriodicDue{}, false
	}
	anchor := b.Day()
	if label == "回答期限" && c.DeadlineAnchorDay != 0 {
		anchor = c.DeadlineAnchorDay
	}
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	ann := b
	for !ann.After(b) || ann.Before(today.AddDate(0, 0, -after)) {
		ann, _ = time.Parse("2006-01-02", AdvanceDateByCadence(ann.Format("2006-01-02"), cadence, anchor))
	}
	days := int(ann.Sub(today).Hours() / 24)
	if days < -after || days > before {
		return PeriodicDue{}, false
	}
	return PeriodicDue{Case: c, Basis: label, BasisDate: base, Anniversary: ann.Format("2006-01-02"), Days: days}, true
}
func (s *Store) ListPeriodicDue(orgID int64, today time.Time) ([]PeriodicDue, error) {
	// Involved organizations only: watcher-only users cannot act.
	rows, err := s.db.Query(caseSelect+` WHERE `+involvedCaseSetCondition+` AND c.archived_at IS NULL AND c.is_periodic=1
	 AND NOT EXISTS(SELECT 1 FROM cases n WHERE n.previous_case_id=c.id)`, orgID, orgID, orgID)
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
