package store

import "shokai/internal/model"

// Case duplication （案件の複写， requirements C-01/C-04 as reinforced
// by amendment J-07): the copy inherits the survey definition —
// questions （調査項目） and recipients （宛先） — so a periodic survey
// can be re-run without re-typing it. It inherits nothing else:
// answers, comments, Q&A threads, reminders, watchers and history
// all start empty, and attachments are not copied either (they are
// documents of the original round; J-07 names questions and
// recipients only). That stays true after template marking (0019)
// and next-edition carry-over (0020): an ordinary copy is a new,
// unlinked case that may be about something else entirely, and
// quietly attaching another case's current form to it is how a
// wrong form gets issued. The next edition, which is the same
// inquiry again, is the path that carries templates and people,
// on a preview.
//
// The copy starts in the direction's initial state — 下書き (draft)
// for outgoing cases, 未着手 (not_started) for incoming ones — and
// is owned by the duplicating user. The sender organization is
// carried over unchanged: for an outgoing case the duplicating user
// is required to belong to it (enforced by the handler), for an
// incoming case the external sender stays the sender and the
// receiving organization stays a recipient.
func (s *Store) DuplicateCase(srcID, ownerUserID int64) (int64, error) {
	src, err := s.GetCase(srcID)
	if err != nil {
		return 0, err
	}
	// Explicit, not merely incidental to CreateCase's gate: a legacy
	// external-outgoing record can be finished, never copied into a
	// new case.
	if src.Kind == model.CaseKindExternalOutgoing {
		return 0, ErrLegacyExternalOutgoing
	}
	questions, err := s.ListQuestions(srcID)
	if err != nil {
		return 0, err
	}
	for i := range questions {
		questions[i].PreviousQuestionID = 0
	} // ordinary copy is unlinked
	recipients, err := s.ListRecipients(srcID)
	if err != nil {
		return 0, err
	}
	orgIDs := make([]int64, 0, len(recipients))
	for _, r := range recipients {
		orgIDs = append(orgIDs, r.OrgID)
	}
	status := model.CaseDraft
	if src.Direction == model.DirectionIncoming {
		status = model.CaseNotStarted
	}
	return s.CreateCase(NewCase{
		Direction: src.Direction, Kind: src.Kind, OwnerOrgID: src.OwnerOrgID,
		Title:       src.Title,
		Description: src.Description,
		SenderOrgID: src.SenderOrgID,
		OwnerUserID: ownerUserID,
		Deadline:    src.Deadline, InternalDeadline: src.InternalDeadline,
		DeadlineTime: src.DeadlineTime, InternalDeadlineTime: src.InternalDeadlineTime,
		LinksAllowed: &src.LinksAllowed, FileHandoff: src.FileHandoff,
		Status:       status,
		Questions:    questions,
		RecipientOrg: orgIDs,
		// C-02 fields: the 根拠 (legal/documentary basis) is part of
		// the survey definition and carries over, as do the approver
		// designation. The 文書番号 and 発出日 belong to the original
		// issuance — the copy gets its own when it is issued — so
		// they start empty.
		ResponseMethod: src.ResponseMethod, Basis: src.Basis,
		ApproverUserID: src.ApproverUserID,
	})
}

// RecipientCaseIDs returns the set of case IDs in which the given
// organization is a recipient. The list/board handlers use it to
// decide which cases the current user may duplicate (C-01).
func (s *Store) RecipientCaseIDs(orgID int64) (map[int64]bool, error) {
	rows, err := s.db.Query(`SELECT DISTINCT case_id FROM case_recipients WHERE org_id = ?`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
