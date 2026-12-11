package store

import (
	"database/sql"
	"errors"

	"shokai/internal/model"
)

// A remembered route, and nothing else.
//
// The route a unit ordinarily submits through changes rarely, so
// making the submitter re-choose it on every case is pure burden.
// The document number, location, filename and hash of a past
// submission are the opposite: each belongs to that submission
// alone, and prefilling any of them would invite recording last
// month's document as this month's. So this query reads only
// submission_links.route, there is no preference table to drift
// from the ledger, and the screen says where the default came from
// and lets the person change it.
//
// Precedence, most specific first: this row's own earlier version,
// the same unit in the previous edition, the same unit elsewhere in
// the series, this person's recent submission for this unit, then
// the unit's recent submission by anyone. A tier whose latest
// submission mixed routes says nothing and the next tier is tried —
// picking one of two routes arbitrarily would be a guess dressed as
// a memory. Accident-hidden references never contribute.
//
// Attribution is the privacy rule, not a detail:
//
//   - Direct defaults come only from direct submissions of the
//     submitting unit itself, and only for a person in that unit.
//     A version the consolidating unit proxy-registered from a mail
//     does not make "mail" the unit's own habit.
//   - Proxy defaults come only from earlier proxy registrations for
//     that same unit, in cases the registrar's unit consolidates
//     (so the registrar could already read them). The registrar's
//     own submissions for their own unit never default another
//     unit's route, and a unit's submissions to some other
//     consolidating unit are not read here at all.
type RememberedRoute struct {
	Route string
	// Source names the tier, for the screen's explanation:
	// "current_row", "previous_edition", "series", "person_recent"
	// or "unit_recent". "" with Route "" means no safe default.
	Source string
}

func (s *Store) RememberedSubmissionRoute(c model.Case, rec model.Recipient, user model.User, proxy bool) (RememberedRoute, error) {
	if proxy {
		if !c.OwnedByOrg(user.OrgID) {
			return RememberedRoute{}, nil
		}
	} else if user.OrgID != rec.OrgID {
		return RememberedRoute{}, nil
	}
	proxyFlag := 0
	if proxy {
		proxyFlag = 1
	}
	// scope confines every tier past the current row to submissions
	// this viewer may already read: their own unit's, or — for a
	// proxy registrar — this unit's in cases their unit owns.
	scope := ` AND r.org_id=? AND c.status<>'draft'`
	scopeArgs := []any{rec.OrgID}
	if proxy {
		scope += ` AND (CASE WHEN COALESCE(c.owner_org_id,0)>0 THEN c.owner_org_id ELSE c.sender_org_id END)=?`
		scopeArgs = append(scopeArgs, user.OrgID)
	}
	type tier struct {
		source string
		where  string
		args   []any
	}
	tiers := []tier{
		{"current_row", `r.id=?`, []any{rec.ID}},
	}
	if c.PreviousCaseID != 0 {
		tiers = append(tiers, tier{"previous_edition", `c.id=?` + scope, append([]any{c.PreviousCaseID}, scopeArgs...)})
	}
	if c.SeriesID != 0 {
		tiers = append(tiers, tier{"series", `c.series_id=? AND c.id<>?` + scope, append([]any{c.SeriesID, c.ID}, scopeArgs...)})
	}
	tiers = append(tiers,
		tier{"person_recent", `r.id<>? AND s.submitted_by=?` + scope, append([]any{rec.ID, user.ID}, scopeArgs...)},
		tier{"unit_recent", `r.id<>?` + scope, append([]any{rec.ID}, scopeArgs...)},
	)
	for _, t := range tiers {
		route, err := s.latestSubmissionRoute(proxyFlag, t.where, t.args)
		if err != nil {
			return RememberedRoute{}, err
		}
		if route != "" {
			return RememberedRoute{Route: route, Source: t.source}, nil
		}
	}
	return RememberedRoute{}, nil
}

// latestSubmissionRoute is the single route of the newest matching
// submission that has a live reference, or "" when there is none or
// that submission mixed routes.
func (s *Store) latestSubmissionRoute(proxyFlag int, where string, args []any) (string, error) {
	var id int64
	err := s.db.QueryRow(`SELECT s.id FROM submissions s
		JOIN case_recipients r ON r.id=s.case_recipient_id
		JOIN cases c ON c.id=r.case_id
		WHERE s.proxy=? AND `+where+`
		AND EXISTS (SELECT 1 FROM submission_links l WHERE l.submission_id=s.id AND l.hidden_at IS NULL)
		ORDER BY s.created_at DESC, s.id DESC LIMIT 1`,
		append([]any{proxyFlag}, args...)...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	rows, err := s.db.Query(`SELECT DISTINCT route FROM submission_links WHERE submission_id=? AND hidden_at IS NULL`, id)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var routes []string
	for rows.Next() {
		var route string
		if err := rows.Scan(&route); err != nil {
			return "", err
		}
		routes = append(routes, route)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(routes) != 1 || !model.ValidReferenceRoute(routes[0]) {
		return "", nil
	}
	return routes[0], nil
}
