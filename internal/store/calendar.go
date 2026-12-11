package store

import (
	"sort"
	"strings"

	"shokai/internal/model"
)

// Deadline calendar scope: the open work a unit or a person
// actually owes, for the authenticated ICS download
// (internal/web/calendar.go). There is no public or token URL — a
// calendar of case titles is case data, and it leaves only through
// a logged-in download the person asked for.
//
// Two scopes, both inside the ordinary visibility rule
// (visibility.go), so a transfer or a stale assignment can never
// pull an invisible case into a file:
//
//   - unit: the own unit's waiting recipient rows (sent / drafting
//     / returned, as the dashboard's 自部署の対応待ち） and the cases
//     the unit consolidates;
//   - mine: the recipient rows assigned to the person and the
//     cases the person owns.
//
// Drafts are excluded (an unissued answer deadline is not yet a
// deadline anybody owes), terminal cases are excluded, and a
// recipient row that is submitted, in review, done, 該当なし or
// 対象外 owes nothing and gets no event. A consolidating case stays
// even when every row is resolved: an incoming case still owes its
// final submission by the external deadline. Watchers get nothing
// — watching is not work.
//
// Deadlines: a recipient event is that row's effective deadline
// (its recorded exception deadline, else the internal deadline of
// an incoming case, else the case deadline). A consolidating
// incoming case carries two real dates and gets two labelled
// events, 内部期限 and 外部への提出期限； an outgoing one gets its
// answer deadline (per-recipient exception deadlines are the
// recipients' events, not a second calendar for the consolidator).
// When the own unit both consolidates and answers an incoming case
// and the dates coincide, the recipient event alone is kept and
// says the unit also consolidates, instead of the same title twice
// at the same time.

const (
	CalendarUnit = "unit"
	CalendarMine = "mine"

	CalendarRoleRecipient     = "recipient"
	CalendarRoleConsolidating = "consolidating"
	CalendarRoleInternal      = "internal"
	CalendarRoleExternal      = "external"
)

// CalendarEvent is one deadline. It deliberately carries no case
// description, filename, reference, note or Q&A: a calendar file
// tends to sync onward, so it holds the title, the kind, the sender
// and the role, and points back at Shokai for everything else.
type CalendarEvent struct {
	CaseID     int64
	CaseUID    string
	Title      string
	Kind       string
	SenderName string
	Role       string
	// Label is what the date is: 回答期限, 内部期限 and so on.
	Label string
	Date  string // YYYY-MM-DD, never ""
	Time  string // HH:MM Japanese wall time, or "" for all-day
	// OrgID is the recipient unit of a recipient event, so the ICS
	// UID of one unit's row can never collide with another's.
	OrgID int64
	// AlsoConsolidating marks the deduplicated incoming case the
	// unit both answers and consolidates.
	AlsoConsolidating bool
}

// CalendarEvents returns the scope's deadline events in date order.
// scope is CalendarUnit or CalendarMine; anything else is the unit.
func (s *Store) CalendarEvents(scope string, user model.User) ([]CalendarEvent, error) {
	waiting := `r.status IN ('sent', 'drafting', 'returned')`
	ownerCond, recCond := `c.owner_org_id = ?`, `r.org_id = ?`
	ownerArg, recArg := user.OrgID, user.OrgID
	if scope == CalendarMine {
		ownerCond, recCond = `c.owner_user_id = ?`, `r.assigned_user_id = ?`
		ownerArg, recArg = user.ID, user.ID
	}
	// A light select, not caseSelect: a calendar needs no progress
	// subqueries, only the fields an event and the case UID use.
	rows, err := s.db.Query(`
SELECT c.id, c.kind, c.title, COALESCE(c.owner_org_id,0), COALESCE(c.owner_user_id,0),
       COALESCE(c.deadline,''), c.deadline_time,
       COALESCE(c.internal_deadline,''), c.internal_deadline_time,
       COALESCE(NULLIF(o.path,''), o.name, ''),
       COALESCE(c.previous_case_id,0), COALESCE(c.series_id,0), c.is_periodic, c.cadence
FROM cases c
LEFT JOIN organizations o ON o.id = c.sender_org_id
WHERE c.archived_at IS NULL AND c.status <> 'draft' AND c.status NOT IN `+terminalCaseStatuses+`
  AND `+visibleCaseCondition+`
  AND (`+ownerCond+` OR EXISTS (SELECT 1 FROM case_recipients r
       WHERE r.case_id = c.id AND `+recCond+` AND `+waiting+`))
ORDER BY c.id`,
		user.OrgID, user.OrgID, user.ID, ownerArg, recArg)
	if err != nil {
		return nil, err
	}
	type calCase struct {
		c         model.Case
		owned     bool
		recipient *model.Recipient
	}
	var cases []*calCase
	byID := map[int64]*calCase{}
	for rows.Next() {
		var c model.Case
		var periodic int
		if err := rows.Scan(&c.ID, &c.Kind, &c.Title, &c.OwnerOrgID, &c.OwnerUserID,
			&c.Deadline, &c.DeadlineTime, &c.InternalDeadline, &c.InternalDeadlineTime,
			&c.SenderOrgName, &c.PreviousCaseID, &c.SeriesID, &periodic, &c.Cadence); err != nil {
			rows.Close()
			return nil, err
		}
		c.IsPeriodic = periodic != 0
		item := &calCase{c: c, owned: (scope == CalendarMine && c.OwnerUserID == user.ID) ||
			(scope != CalendarMine && c.OwnerOrgID == user.OrgID)}
		cases = append(cases, item)
		byID[c.ID] = item
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(cases) == 0 {
		return nil, nil
	}

	marks := strings.TrimSuffix(strings.Repeat("?,", len(cases)), ",")
	args := make([]any, 0, len(cases)+1)
	for _, item := range cases {
		args = append(args, item.c.ID)
	}
	args = append(args, recArg)
	recRows, err := s.db.Query(`SELECT r.case_id, r.org_id, r.deadline_override, r.deadline_override_time
		FROM case_recipients r WHERE r.case_id IN (`+marks+`) AND `+recCond+` AND `+waiting, args...)
	if err != nil {
		return nil, err
	}
	defer recRows.Close()
	for recRows.Next() {
		var r model.Recipient
		if err := recRows.Scan(&r.CaseID, &r.OrgID, &r.DeadlineOverride, &r.DeadlineOverrideTime); err != nil {
			return nil, err
		}
		if item := byID[r.CaseID]; item != nil && item.recipient == nil {
			rec := r
			item.recipient = &rec
		}
	}
	if err := recRows.Err(); err != nil {
		return nil, err
	}

	var events []CalendarEvent
	for _, item := range cases {
		c := item.c
		base := CalendarEvent{CaseID: c.ID, CaseUID: c.UID(), Title: c.Title,
			Kind: c.Kind, SenderName: c.SenderOrgName}
		var recipientEvent *CalendarEvent
		if item.recipient != nil {
			date, clock := c.Deadline, c.DeadlineTime
			if c.Kind == model.CaseKindExternalIncoming && c.InternalDeadline != "" {
				date, clock = c.InternalDeadline, c.InternalDeadlineTime
			}
			label := "回答期限"
			if item.recipient.DeadlineOverride != "" {
				date, clock, label = item.recipient.DeadlineOverride,
					item.recipient.DeadlineOverrideTime, "回答期限（例外期限）"
			}
			if date != "" {
				e := base
				e.Role, e.Label, e.Date, e.Time = CalendarRoleRecipient, label, date, clock
				e.OrgID = item.recipient.OrgID
				recipientEvent = &e
			}
		}
		var consolidating []CalendarEvent
		if item.owned {
			if c.Kind == model.CaseKindExternalIncoming {
				if c.InternalDeadline != "" {
					e := base
					e.Role, e.Label = CalendarRoleInternal, "内部期限（取りまとめ）"
					e.Date, e.Time = c.InternalDeadline, c.InternalDeadlineTime
					consolidating = append(consolidating, e)
				}
				if c.Deadline != "" {
					e := base
					e.Role, e.Label = CalendarRoleExternal, "外部への提出期限（取りまとめ）"
					e.Date, e.Time = c.Deadline, c.DeadlineTime
					consolidating = append(consolidating, e)
				}
			} else if c.Deadline != "" {
				e := base
				e.Role, e.Label = CalendarRoleConsolidating, "回答期限（取りまとめ）"
				e.Date, e.Time = c.Deadline, c.DeadlineTime
				consolidating = append(consolidating, e)
			}
		}
		for _, e := range consolidating {
			if recipientEvent != nil && e.Date == recipientEvent.Date && e.Time == recipientEvent.Time {
				recipientEvent.AlsoConsolidating = true
				continue
			}
			events = append(events, e)
		}
		if recipientEvent != nil {
			events = append(events, *recipientEvent)
		}
	}
	sort.Slice(events, func(i, j int) bool {
		if events[i].Date != events[j].Date {
			return events[i].Date < events[j].Date
		}
		if events[i].Time != events[j].Time {
			return events[i].Time < events[j].Time
		}
		if events[i].CaseID != events[j].CaseID {
			return events[i].CaseID < events[j].CaseID
		}
		return events[i].Role < events[j].Role
	})
	return events, nil
}
