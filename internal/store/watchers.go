package store

import (
	"shokai/internal/model"
)

// Watchers （関係者， C-09; design J-05): per-case users who follow
// the case and are notification targets (N-01). Storage is the
// case_watchers table (migration 0004). Read visibility for
// watchers lives in visibility.go; this file is the CRUD.

const watcherSelect = `
SELECT w.case_id, w.user_id, COALESCE(w.added_by, 0), w.created_at,
       COALESCE(u.name, ''), COALESCE(NULLIF(o.path,''), o.name, ''), COALESCE(a.name, '')
FROM case_watchers w
JOIN users u ON u.id = w.user_id
LEFT JOIN organizations o ON o.id = u.org_id
LEFT JOIN users a ON a.id = w.added_by`

// ListWatchers returns a case's watchers, in the order they were
// added.
func (s *Store) ListWatchers(caseID int64) ([]model.Watcher, error) {
	return listWatchersQ(s.db, caseID)
}

func listWatchersQ(q querier, caseID int64) ([]model.Watcher, error) {
	rows, err := q.Query(watcherSelect+` WHERE w.case_id = ? ORDER BY w.created_at, w.user_id`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Watcher
	for rows.Next() {
		var w model.Watcher
		var created string
		if err := rows.Scan(&w.CaseID, &w.UserID, &w.AddedBy, &created,
			&w.UserName, &w.OrgName, &w.AddedByName); err != nil {
			return nil, err
		}
		w.CreatedAt = ParseTime(created)
		out = append(out, w)
	}
	return out, rows.Err()
}

// AddWatcher registers userID as a watcher of the case. It is a
// no-op (added == false) when the user already watches the case.
func (s *Store) AddWatcher(caseID, userID, addedBy int64) (bool, error) {
	if err := s.ensureCaseWritable(caseID); err != nil {
		return false, err
	}
	var by any
	if addedBy > 0 {
		by = addedBy
	}
	res, err := s.db.Exec(`INSERT INTO case_watchers (case_id, user_id, added_by) VALUES (?, ?, ?)
		ON CONFLICT (case_id, user_id) DO NOTHING`, caseID, userID, by)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// RemoveWatcher unregisters a watcher. removed == false means the
// user was not a watcher.
func (s *Store) RemoveWatcher(caseID, userID int64) (bool, error) {
	if err := s.ensureCaseWritable(caseID); err != nil {
		return false, err
	}
	res, err := s.db.Exec(`DELETE FROM case_watchers WHERE case_id = ? AND user_id = ?`, caseID, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ListWatcherCandidates returns the users who may be added as
// watchers of the case: every non-disabled user who is not a
// watcher yet. Candidates are deliberately NOT limited to the
// organizations involved in the case — the point of a watcher is
// to follow a case across organizational boundaries (a supervisor,
// a related-department contact), and C-09 places no organization
// restriction on who may watch. The control sits on the other
// side: only the sender organization and the case owner may add
// or remove watchers (see internal/web/watchers.go).
func (s *Store) ListWatcherCandidates(caseID int64) ([]model.WatcherCandidate, error) {
	rows, err := s.db.Query(`
		SELECT u.id, u.name, u.role, COALESCE(NULLIF(o.path,''), o.name, '')
		FROM users u
		LEFT JOIN organizations o ON o.id = u.org_id
		WHERE u.disabled = 0 AND o.kind='internal'
		  AND NOT EXISTS (
			SELECT 1 FROM case_watchers w WHERE w.case_id = ? AND w.user_id = u.id
		  )
		ORDER BY u.org_id, u.id`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.WatcherCandidate
	for rows.Next() {
		var c model.WatcherCandidate
		if err := rows.Scan(&c.UserID, &c.Name, &c.Role, &c.OrgName); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
