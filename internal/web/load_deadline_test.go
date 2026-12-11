//go:build loadtest

package web

// Deadline-day load test, behind the loadtest build tag: it builds
// a five-year ledger (some two hundred megabytes), serves it over
// real HTTP and drives it the way a deadline afternoon does, so it
// is a measurement to run deliberately, never part of the suite:
//
//	TMPDIR=/somewhere/big go test -tags loadtest -run TestDeadlineDayLoad \
//	    -v -timeout 30m ./internal/web/
//
// The ledger is fictional and deterministic: 200 internal units,
// 600 users, 20 external organizations, 20,000 ordinary cases of
// 20 internal recipient units each (a fifth external in origin,
// 1,200 still open, the rest closed with a submission reference
// per recipient), 12 deadline cases addressed to 180 units each,
// a template reference per case, 400 notifications per user and
// audit rows throughout. Seeding is direct SQL in one transaction
// (through the search-index triggers); everything measured is the
// real handler, session and CSRF path, with sessions minted by the
// store so login hashing is not what is being measured.
//
// Phases: each page alone; 60 users at a human pace (a request,
// then three seconds of reading) for 30 s; all 180 units recording
// a submission reference for one case at once (60 in flight) while
// 20 readers keep working at a human pace (a request, then two
// seconds); a 180-row bulk completion under the same readers;
// backup and check while the server serves them; and 60 users
// with no think time for 20 s, which no office does but which
// shows where saturation sits. Latencies are client-observed,
// redirects followed, so a bulk completion includes the detail
// page it lands on. Client and server share the machine: read the
// numbers as a floor for the server alone, and compare runs on
// the same machine.

import (
	"database/sql"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shokai/internal/store"
)

type loadSample struct {
	name   string
	dur    time.Duration
	status int
	bytes  int
	err    error
}

type loadRecorder struct {
	mu      sync.Mutex
	samples []loadSample
}

func (r *loadRecorder) add(s loadSample) {
	r.mu.Lock()
	r.samples = append(r.samples, s)
	r.mu.Unlock()
}

func (r *loadRecorder) report(t *testing.T, phase string, wall time.Duration) {
	t.Helper()
	byName := map[string][]loadSample{}
	var names []string
	for _, s := range r.samples {
		if _, ok := byName[s.name]; !ok {
			names = append(names, s.name)
		}
		byName[s.name] = append(byName[s.name], s)
	}
	sort.Strings(names)
	t.Logf("== %s: %d requests in %s (%.1f/s)", phase, len(r.samples), wall.Round(time.Millisecond),
		float64(len(r.samples))/wall.Seconds())
	for _, name := range names {
		ss := byName[name]
		durs := make([]time.Duration, len(ss))
		statuses := map[int]int{}
		bytes, errs := 0, 0
		for i, s := range ss {
			durs[i] = s.dur
			statuses[s.status]++
			bytes += s.bytes
			if s.err != nil {
				errs++
			}
		}
		sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
		pct := func(p float64) time.Duration {
			return durs[int(math.Min(float64(len(durs)-1), math.Ceil(p*float64(len(durs)))-1))]
		}
		t.Logf("  %-18s n=%-5d p50=%-10s p95=%-10s p99=%-10s max=%-10s avgKB=%-6d status=%v transportErr=%d",
			name, len(ss), pct(.50).Round(time.Millisecond), pct(.95).Round(time.Millisecond),
			pct(.99).Round(time.Millisecond), durs[len(durs)-1].Round(time.Millisecond),
			bytes/len(ss)/1024, statuses, errs)
	}
}

type loadClient struct {
	base    string
	http    *http.Client
	cookie  string
	csrf    string
	userID  int64
	orgID   int64
	recMu   *sync.Mutex
	current **loadRecorder
}

func (c *loadClient) do(name, method, path string, form url.Values) int {
	var body io.Reader
	if form != nil {
		form.Set("csrf_token", c.csrf)
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		panic(err)
	}
	req.Header.Set("Cookie", sessionCookieName+"="+c.cookie)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	start := time.Now()
	resp, err := c.http.Do(req)
	s := loadSample{name: name, err: err}
	if err == nil {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		s.status, s.bytes = resp.StatusCode, len(b)
	}
	s.dur = time.Since(start)
	c.recMu.Lock()
	rec := *c.current
	c.recMu.Unlock()
	if rec != nil {
		rec.add(s)
	}
	return s.status
}

func seedDeadlineLedger(t *testing.T, dbPath, today string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(30000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	// One setup transaction; synchronous is this connection's
	// alone and the server reopens with its own settings.
	if _, err := db.Exec(`PRAGMA synchronous=OFF`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stmts := []struct {
		q    string
		args []any
	}{
		{`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 200)
		 INSERT INTO organizations (id, name, code, kind, path)
		 SELECT x, '第' || x || '課', 'u' || x, 'internal', '本庁／第' || x || '課' FROM n`, nil},
		{`WITH RECURSIVE n(x) AS (SELECT 201 UNION ALL SELECT x+1 FROM n WHERE x < 220)
		 INSERT INTO organizations (id, name, code, kind, path)
		 SELECT x, '外部機関' || x, 'e' || x, 'external', '' FROM n`, nil},
		{`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 600)
		 INSERT INTO users (id, org_id, name, email, role, password_hash)
		 SELECT x, (x-1)/3 + 1, '職員' || x, 'u' || x || '@example.jp', 'staff', 'x' FROM n`, nil},
		// 20,000 ordinary cases: owners rotate over the units, a
		// fifth is external in origin, the newest 1,200 are open
		// with deadlines from ten days ago to twenty ahead.
		{`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 20000)
		 INSERT INTO cases (id, direction, kind, owner_org_id, title, description,
			sender_org_id, owner_user_id, deadline, status)
		 SELECT x,
			CASE WHEN x % 5 = 0 THEN 'incoming' ELSE 'outgoing' END,
			CASE WHEN x % 5 = 0 THEN 'external_incoming' ELSE 'internal' END,
			(x-1) % 200 + 1,
			'第' || x || '回 業務量調査について',
			'通常の説明。各課の業務量と人員配置の状況を様式により報告すること。',
			CASE WHEN x % 5 = 0 THEN 201 + x % 20 ELSE (x-1) % 200 + 1 END,
			((x-1) % 200) * 3 + 1,
			CASE WHEN x > 18800 THEN date(?, printf('%+d days', x % 31 - 10))
			     ELSE date(?, printf('%+d days', -(x % 1700) - 30)) END,
			CASE WHEN x > 18800 AND x % 5 = 0 THEN 'in_progress'
			     WHEN x > 18800 THEN 'sent'
			     WHEN x % 5 = 0 THEN 'answered' ELSE 'closed' END
		 FROM n`, []any{today, today}},
		{`WITH RECURSIVE k(y) AS (SELECT 1 UNION ALL SELECT y+1 FROM k WHERE y < 20)
		 INSERT INTO case_recipients (case_id, org_id, status, assigned_user_id)
		 SELECT c.id, (c.owner_org_id - 1 + k.y) % 200 + 1,
			CASE WHEN c.id <= 18800 THEN 'done'
			     WHEN (c.id + k.y) % 4 = 1 THEN 'answered'
			     WHEN (c.id + k.y) % 4 = 2 THEN 'reviewing'
			     WHEN (c.id + k.y) % 4 = 3 THEN 'drafting' ELSE 'sent' END,
			((c.owner_org_id - 1 + k.y) % 200) * 3 + 1
		 FROM cases c JOIN k`, nil},
		// 12 deadline cases to units 21..200, due today: 20001 all
		// unsubmitted (the burst), 20002 all answered (the bulk
		// completion), the rest mixed.
		{`WITH RECURSIVE n(x) AS (SELECT 20001 UNION ALL SELECT x+1 FROM n WHERE x < 20012)
		 INSERT INTO cases (id, direction, kind, owner_org_id, title, description,
			sender_org_id, owner_user_id, deadline, status)
		 SELECT x, 'outgoing', 'internal', x - 20000,
			'締切集中オメガ' || (x - 20000) || ' 全課調査',
			'本日締切。様式により報告すること。',
			x - 20000, (x - 20001) * 3 + 1, ?, 'sent' FROM n`, []any{today}},
		{`INSERT INTO case_recipients (case_id, org_id, status, assigned_user_id)
		 SELECT c.id, o.id,
			CASE WHEN c.id = 20001 THEN 'sent'
			     WHEN c.id = 20002 THEN 'answered'
			     WHEN (c.id + o.id) % 3 = 0 THEN 'answered'
			     WHEN (c.id + o.id) % 3 = 1 THEN 'reviewing' ELSE 'sent' END,
			(o.id - 1) * 3 + 1
		 FROM cases c JOIN organizations o ON o.id BETWEEN 21 AND 200
		 WHERE c.id > 20000`, nil},
		{`INSERT INTO attachments (case_id, file_name, storage_name, route, location, kind)
		 SELECT id, '様式' || id || '.xlsx', '', 'shared_folder',
			'https://example.jp/forms/' || id, 'template' FROM cases`, nil},
		{`INSERT INTO submissions (case_recipient_id, version, submitted_by)
		 SELECT id, 1, assigned_user_id FROM case_recipients
		 WHERE status IN ('answered', 'reviewing', 'done')`, nil},
		{`INSERT INTO submission_links (submission_id, location, route, document_number, file_name, size, sha256)
		 SELECT s.id, '', 'approval_system', 'D' || s.id,
			printf('提出参照%05d-%03d.xlsx', r.case_id, r.org_id), 12345, printf('%064d', s.id)
		 FROM submissions s JOIN case_recipients r ON r.id = s.case_recipient_id`, nil},
		{`WITH RECURSIVE k(y) AS (SELECT 1 UNION ALL SELECT y+1 FROM k WHERE y < 400)
		 INSERT INTO notifications (user_id, case_id, kind, body, is_read)
		 SELECT u.id, 18801 + (u.id + k.y) % 1200, 'submission', '提出がありました',
			CASE WHEN k.y <= 50 THEN 0 ELSE 1 END
		 FROM users u JOIN k`, nil},
		{`WITH RECURSIVE k(y) AS (SELECT 1 UNION ALL SELECT y+1 FROM k WHERE y < 5)
		 INSERT INTO audit_log (actor_user_id, action, entity_type, entity_id, detail)
		 SELECT c.owner_user_id, 'update', 'case', c.id, '状況を更新しました'
		 FROM cases c JOIN k WHERE c.id <= 20000`, nil},
		// A deadline case's activity stream is long: issuance, a
		// row per submission and reminder round.
		{`WITH RECURSIVE k(y) AS (SELECT 1 UNION ALL SELECT y+1 FROM k WHERE y < 600)
		 INSERT INTO audit_log (actor_user_id, action, entity_type, entity_id, detail)
		 SELECT c.owner_user_id, 'update', 'case', c.id, '担当先の状況を更新しました'
		 FROM cases c JOIN k WHERE c.id > 20000`, nil},
		{`WITH RECURSIVE k(y) AS (SELECT 1 UNION ALL SELECT y+1 FROM k WHERE y < 30)
		 INSERT INTO comments (case_id, author_user_id, body)
		 SELECT c.id, c.owner_user_id, '共通連絡です。様式の記入要領を確認してください。'
		 FROM cases c JOIN k WHERE c.id > 20000`, nil},
	}
	for i, s := range stmts {
		if _, err := tx.Exec(s.q, s.args...); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`SELECT 'cases', COUNT(*) FROM cases`,
		`SELECT 'open cases', COUNT(*) FROM cases WHERE status IN ('sent','in_progress')`,
		`SELECT 'recipients', COUNT(*) FROM case_recipients`,
		`SELECT 'submission refs', COUNT(*) FROM submission_links`,
		`SELECT 'notifications', COUNT(*) FROM notifications`,
		`SELECT 'audit', COUNT(*) FROM audit_log`,
	} {
		var name string
		var n int64
		if err := db.QueryRow(q).Scan(&name, &n); err == nil {
			t.Logf("seeded %s: %d", name, n)
		}
	}
}

func rssMB() int {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			n, _ := strconv.Atoi(strings.Fields(line)[1])
			return n / 1024
		}
	}
	return 0
}

func TestDeadlineDayLoad(t *testing.T) {
	t.Setenv("SHOKAI_DEV_AUTH", "")
	dir := os.Getenv("SHOKAI_LOAD_DIR") // keep the ledger for EXPLAIN work
	if dir == "" {
		dir = t.TempDir()
	} else if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "data", "shokai.db")
	st, err := store.Open(dbPath) // migrations first, then seed beside it
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	today := time.Now().In(jst).Format("2006-01-02")
	start := time.Now()
	seedDeadlineLedger(t, dbPath, today)
	t.Logf("seed: %s", time.Since(start).Round(time.Second))
	if fi, err := os.Stat(dbPath); err == nil {
		t.Logf("database: %d MB", fi.Size()>>20)
	}
	st, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Recipient rows of the burst and bulk cases, read once.
	rowsOf := func(caseID int64) [][2]int64 {
		db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		rows, err := db.Query(`SELECT id, org_id FROM case_recipients WHERE case_id=? ORDER BY org_id`, caseID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out [][2]int64
		for rows.Next() {
			var r [2]int64
			if err := rows.Scan(&r[0], &r[1]); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}
	burstRows, bulkRows := rowsOf(20001), rowsOf(20002)

	var recMu sync.Mutex
	var current *loadRecorder
	transport := &http.Transport{MaxIdleConns: 256, MaxIdleConnsPerHost: 256}
	clients := map[int64]*loadClient{}
	var clientsMu sync.Mutex
	clientFor := func(orgID int64) *loadClient {
		clientsMu.Lock()
		defer clientsMu.Unlock()
		if c, ok := clients[orgID]; ok {
			return c
		}
		userID := (orgID-1)*3 + 1
		sess, err := st.CreateSession(userID)
		if err != nil {
			t.Fatal(err)
		}
		c := &loadClient{base: ts.URL, http: &http.Client{Transport: transport},
			cookie: sess.ID, csrf: sess.CSRFToken, userID: userID, orgID: orgID,
			recMu: &recMu, current: &current}
		clients[orgID] = c
		return c
	}
	phase := func(name string, fn func()) {
		rec := &loadRecorder{}
		recMu.Lock()
		current = rec
		recMu.Unlock()
		var peak atomic.Int64
		stop := make(chan struct{})
		go func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(200 * time.Millisecond):
					if r := int64(rssMB()); r > peak.Load() {
						peak.Store(r)
					}
				}
			}
		}()
		start := time.Now()
		fn()
		wall := time.Since(start)
		close(stop)
		recMu.Lock()
		current = nil
		recMu.Unlock()
		rec.report(t, name, wall)
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		t.Logf("  RSS peak %d MB, now %d MB, heap in use %d MB", peak.Load(), rssMB(), m.HeapInuse>>20)
	}

	// One user's ordinary round. The detail is a 180-unit deadline
	// case seen by a recipient; managers reload their own below.
	round := func(c *loadClient, i int) {
		switch i % 10 {
		case 0, 1, 2:
			c.do("dashboard", "GET", "/dashboard", nil)
		case 3, 4:
			c.do("list-open", "GET", "/cases?open=1", nil)
		case 5, 6:
			c.do("detail-180", "GET", "/cases/20003", nil)
		case 7:
			c.do("notifications", "GET", "/notifications", nil)
		case 8:
			c.do("search-rare", "GET", "/cases?q="+url.QueryEscape("締切集中オメガ"), nil)
		case 9:
			c.do("board", "GET", "/board", nil)
		}
	}
	users60 := make([]*loadClient, 60)
	for i := range users60 {
		users60[i] = clientFor(int64(21 + i*3)) // units 21,24,...,198
	}
	readers := func(n int, until <-chan struct{}, wg *sync.WaitGroup) {
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				c := users60[i%len(users60)]
				if i%5 == 4 {
					c = clientFor(int64(3 + i/5%9)) // consolidating units reloading their own case
				}
				time.Sleep(time.Duration(i) * 100 * time.Millisecond) // stagger
				for j := 0; ; j++ {
					select {
					case <-until:
						return
					default:
					}
					if i%5 == 4 {
						c.do("detail-manager", "GET", fmt.Sprintf("/cases/%d", 20003+i/5%9), nil)
					} else {
						round(c, j+i)
					}
					select {
					case <-until:
						return
					case <-time.After(2 * time.Second): // reading, not reloading
					}
				}
			}(i)
		}
	}

	phase("solo", func() {
		c, mgr := clientFor(100), clientFor(3)
		for i := 0; i < 5; i++ {
			c.do("dashboard", "GET", "/dashboard", nil)
			c.do("list-open", "GET", "/cases?open=1", nil)
			c.do("list-all", "GET", "/cases", nil)
			c.do("detail-180", "GET", "/cases/20003", nil)
			mgr.do("detail-manager", "GET", "/cases/20003", nil)
			c.do("notifications", "GET", "/notifications", nil)
			c.do("search-rare", "GET", "/cases?q="+url.QueryEscape("締切集中オメガ"), nil)
			c.do("search-unit", "GET", "/cases?q="+url.QueryEscape("第100課"), nil)
			c.do("search-common", "GET", "/cases?q="+url.QueryEscape("業務量調査"), nil)
			c.do("search-refcommon", "GET", "/cases?q="+url.QueryEscape("提出参照"), nil)
			c.do("board", "GET", "/board", nil)
			c.do("reminders", "GET", "/reminders", nil)
		}
	})

	phase("paced 60 users, 3s think, 30s", func() {
		var wg sync.WaitGroup
		deadline := time.Now().Add(30 * time.Second)
		for i, c := range users60 {
			wg.Add(1)
			go func(i int, c *loadClient) {
				defer wg.Done()
				time.Sleep(time.Duration(i%10) * 300 * time.Millisecond) // stagger arrivals
				for j := 0; time.Now().Before(deadline); j++ {
					round(c, j+i)
					time.Sleep(3 * time.Second)
				}
			}(i, c)
		}
		wg.Wait()
	})

	phase("180 submissions, 60 in flight, 20 paced readers", func() {
		done := make(chan struct{})
		var rwg sync.WaitGroup
		readers(20, done, &rwg)
		sem := make(chan struct{}, 60)
		var wg sync.WaitGroup
		for _, r := range burstRows {
			wg.Add(1)
			go func(rid, org int64) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				clientFor(org).do("submit-reference", "POST",
					fmt.Sprintf("/cases/20001/recipients/%d/answer", rid), url.Values{
						"ref_route":           {"approval_system"},
						"ref_document_number": {fmt.Sprintf("決裁-%d", org)},
						"ref_file_name":       {fmt.Sprintf("提出参照20001-%03d.xlsx", org)},
						"ref_size":            {"12345"},
						"ref_sha256":          {fmt.Sprintf("%064d", org)},
					})
			}(r[0], r[1])
		}
		wg.Wait()
		close(done)
		rwg.Wait()
	})

	phase("bulk complete 180, 20 paced readers", func() {
		done := make(chan struct{})
		var rwg sync.WaitGroup
		readers(20, done, &rwg)
		time.Sleep(2 * time.Second) // readers at speed first
		form := url.Values{"status": {"done"}, "confirm": {"1"}}
		for _, r := range bulkRows {
			form.Add("recipient_id", strconv.FormatInt(r[0], 10))
		}
		freshScreenTokens(st, "/cases/20002/recipients/bulk-status", form)
		clientFor(2).do("bulk-complete-180", "POST", "/cases/20002/recipients/bulk-status", form)
		close(done)
		rwg.Wait()
	})

	phase("backup+check while serving 20 paced readers", func() {
		done := make(chan struct{})
		var rwg sync.WaitGroup
		readers(20, done, &rwg)
		start := time.Now()
		res, err := store.Backup(dbPath, filepath.Join(dir, "backups"), store.BackupOptions{})
		t.Logf("  backup: %s err=%v ok=%v", time.Since(start).Round(time.Millisecond), err, res != nil)
		start = time.Now()
		rep, err := store.Check(dbPath, store.CheckOptions{})
		problems := -1
		if rep != nil {
			problems = len(rep.Problems)
		}
		t.Logf("  check (full): %s err=%v problems=%d", time.Since(start).Round(time.Millisecond), err, problems)
		close(done)
		rwg.Wait()
	})

	phase("stress 60 users, no think, 20s", func() {
		var wg sync.WaitGroup
		deadline := time.Now().Add(20 * time.Second)
		for i, c := range users60 {
			wg.Add(1)
			go func(i int, c *loadClient) {
				defer wg.Done()
				for j := 0; time.Now().Before(deadline); j++ {
					round(c, j+i)
				}
			}(i, c)
		}
		wg.Wait()
	})
	if fi, err := os.Stat(dbPath + "-wal"); err == nil {
		t.Logf("WAL at end: %d MB", fi.Size()>>20)
	}
}
