package store

import (
	"fmt"
	"sync"
	"testing"

	"shokai/internal/model"
)

// The pool holds several connections so WAL readers run beside the
// one writer (store.go). That is only safe because every
// transaction begins IMMEDIATE: a deferred transaction that reads
// first and writes after another writer committed fails with
// SQLITE_BUSY_SNAPSHOT, which busy_timeout cannot retry. This
// drives read-then-write transactions (bulk status, notifications)
// against dashboard and list reads on the production pool and
// requires every one to land — on a deferred pool it fails with
// locked/snapshot errors, on a single connection it merely takes
// turns.
func TestConcurrentWritersAndReaders(t *testing.T) {
	st := newProductionTestStore(t)
	w := newDashboardWorld(t, st)
	// One case per writer, so the writers contend for the write
	// lock and not for the same rows.
	const writers = 8
	cases := make([]int64, writers)
	recs := make([]model.Recipient, writers)
	for i := range cases {
		cases[i] = w.mkCase(t, st, NewCase{
			Title: fmt.Sprintf("同時実行 %d", i), SenderOrgID: w.own,
			OwnerUserID: w.user, Deadline: "2026-12-11",
			RecipientOrg: []int64{w.other, w.third},
		})
		recs[i] = setRecipientStatus(t, st, cases[i], w.other, model.RecipientAnswered)
	}
	errs := make(chan error, writers*4)
	var wg sync.WaitGroup
	for i := range cases {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			states, _ := st.CaseRecipientStates(cases[i])
			row := BulkTransition{Recipient: recs[i], State: states[recs[i].ID],
				Reason: "確認済み", AuditDetail: "一括完了"}
			if err := st.ApplyBulkRecipientStatus(cases[i], model.RecipientDone, w.user, []BulkTransition{row}); err != nil {
				errs <- fmt.Errorf("bulk %d: %w", i, err)
			}
			if err := st.NotifyUsers([]int64{w.otherUser}, cases[i], model.NotifyRecipientDone, "完了"); err != nil {
				errs <- fmt.Errorf("notify %d: %w", i, err)
			}
		}(i)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if _, _, err := st.ListOverdueCases(w.own, w.user, "2026-12-12"); err != nil {
					errs <- fmt.Errorf("dashboard %d: %w", i, err)
					return
				}
				if _, err := st.SearchCasesPage(CaseFilter{OpenOnly: true}, w.own, w.user, 1, 50); err != nil {
					errs <- fmt.Errorf("list %d: %w", i, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for i, id := range cases {
		rec, err := st.GetRecipient(recs[i].ID)
		if err != nil || rec.Status != model.RecipientDone {
			t.Errorf("case %d recipient %q %v, want done", id, rec.Status, err)
		}
	}
	if n, err := st.CountUnreadNotifications(w.otherUser); err != nil || n != writers {
		t.Errorf("unread %d %v, want %d", n, err, writers)
	}
}
