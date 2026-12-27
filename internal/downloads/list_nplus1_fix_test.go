package downloads

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"mycelium/internal/managers"

	_ "modernc.org/sqlite"
)

// List and ListAll feed the downloads page, which polls every few seconds
// (docs/pileus-contract.md "ListDownloads") and the dashboard. A season's
// items point at a handful of blobs, so re-reading dl_blobs and re-counting
// dl_items for every item costs 2N statements for data that fits in two
// queries. These tests count the statements at the driver level (modernc.org/
// sqlite exposes no hook) and require the results — Shared included — to stay
// the same.

const (
	listTestBlobs  = 4
	listTestItems  = 100
	listTestExtras = 4 // items on the other owners, spread over the same blobs
)

var listTestOwners = []string{"anna", "bruno", "carla", "dora"}

type queryLog struct {
	mu   sync.Mutex
	seen []string
}

func (l *queryLog) add(q string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, q)
}

func (l *queryLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = nil
}

func (l *queryLog) total() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.seen)
}

// matches counts the logged statements whose query contains every fragment.
func (l *queryLog) matches(fragments ...string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, q := range l.seen {
		ok := true
		for _, f := range fragments {
			if !strings.Contains(q, f) {
				ok = false
				break
			}
		}
		if ok {
			n++
		}
	}
	return n
}

// logDB forwards every statement to a real in-memory DB, logging the query.
type logDB struct {
	inner *sql.DB
	log   *queryLog
}

func (d logDB) Open(string) (driver.Conn, error) { return &logConn{inner: d.inner, log: d.log}, nil }
func (d logDB) Connect(context.Context) (driver.Conn, error) {
	return &logConn{inner: d.inner, log: d.log}, nil
}
func (d logDB) Driver() driver.Driver { return d }

type logConn struct {
	inner *sql.DB
	log   *queryLog
}

func (c *logConn) Prepare(query string) (driver.Stmt, error) {
	return &logStmt{query: query, inner: c.inner, log: c.log}, nil
}
func (c *logConn) Close() error { return nil }
func (c *logConn) Begin() (driver.Tx, error) {
	return nil, errors.New("no transactions in this driver")
}

type logStmt struct {
	query string
	inner *sql.DB
	log   *queryLog
}

func (s *logStmt) Close() error  { return nil }
func (s *logStmt) NumInput() int { return -1 }

func (s *logStmt) Exec(args []driver.Value) (driver.Result, error) {
	s.log.add(s.query)
	res, err := s.inner.ExecContext(context.Background(), s.query, anyValues(args)...)
	if err != nil {
		return nil, err
	}
	return sqlResult{res}, nil
}

func (s *logStmt) Query(args []driver.Value) (driver.Rows, error) {
	s.log.add(s.query)
	rows, err := s.inner.QueryContext(context.Background(), s.query, anyValues(args)...)
	if err != nil {
		return nil, err
	}
	return &sqlRows{rows: rows}, nil
}

// listEnv: a Manager with listTestItems items over listTestBlobs blobs, a few
// more items of a second owner on the same blobs, and a query log reset and
// ready to measure one call.
func listEnv(t *testing.T) (*Manager, *queryLog) {
	t.Helper()
	real, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	real.SetMaxOpenConns(1) // :memory: means one DB per connection
	log := &queryLog{}
	wrap := sql.OpenDB(logDB{inner: real, log: log})
	prev := managers.DB
	managers.DB = managers.NewDBManager(wrap)
	t.Cleanup(func() {
		wrap.Close()
		real.Close()
		managers.DB = prev
	})
	m, err := Init(t.TempDir(), func(context.Context, string, string, string) (Source, error) {
		return Source{}, errors.New("resolver must not run")
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < listTestBlobs; i++ {
		if _, err := managers.DB.Exec(`INSERT INTO dl_blobs(blob_id, dedupe_key, plugin_id, stream_id, owner_id, status, created_at)
			VALUES(?, ?, 'example', 's1', 'anna', 'queued', 0)`, fmt.Sprintf("blob%d", i), fmt.Sprintf("k%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < listTestItems+listTestExtras; i++ {
		if _, err := managers.DB.Exec(`INSERT INTO dl_items(download_id, blob_id, owner_id, media_id, title, created_at)
			VALUES(?, ?, ?, 'm1', 'Ep 1', ?)`,
			fmt.Sprintf("item%d", i), fmt.Sprintf("blob%d", i%listTestBlobs), listTestOwners[i%len(listTestOwners)], i); err != nil {
			t.Fatal(err)
		}
	}
	log.reset()
	return m, log
}

func blobSelects(l *queryLog) int  { return l.matches("FROM dl_blobs") }
func countSelects(l *queryLog) int { return l.matches("COUNT(*)", "dl_items") }

// A List over 100 items on 4 blobs must not read one blob and run one count
// per item: the statement count is a property of the list, not of its length.
func TestAudit_ListAllRequeriesPerItem(t *testing.T) {
	m, log := listEnv(t)
	got := m.ListAll()
	if len(got) != listTestItems+listTestExtras {
		t.Fatalf("ListAll returned %d items, want %d", len(got), listTestItems+listTestExtras)
	}
	if blobSelects(log) > 1 {
		t.Errorf("ListAll: %d SELECTs on dl_blobs for %d items, want at most 1", blobSelects(log), len(got))
	}
	if countSelects(log) > 1 {
		t.Errorf("ListAll: %d COUNT(*) on dl_items, want at most 1", countSelects(log))
	}
	if log.total() > 3 {
		t.Errorf("ListAll: %d SQL statements total, want at most 3", log.total())
	}
}

func TestAudit_ListRequeriesPerItem(t *testing.T) {
	m, log := listEnv(t)
	want := (listTestItems + listTestExtras) / len(listTestOwners)
	got := m.List("anna")
	if len(got) != want {
		t.Fatalf("List(anna) returned %d items, want %d", len(got), want)
	}
	if log.total() > 3 {
		t.Errorf("List: %d SQL statements total, want at most 3", log.total())
	}
}

// The batched reads must return the same view: Shared is true exactly for the
// items whose blob has more than one item.
func TestAudit_ListSharedStillCorrect(t *testing.T) {
	m, _ := listEnv(t)
	blobOf := map[string]string{}
	counts := map[string]int{}
	for i := 0; i < listTestItems+listTestExtras; i++ {
		blob := fmt.Sprintf("blob%d", i%listTestBlobs)
		blobOf[fmt.Sprintf("item%d", i)] = blob
		counts[blob]++
	}
	got := m.ListAll()
	if len(got) != listTestItems+listTestExtras {
		t.Fatalf("ListAll returned %d items, want %d", len(got), listTestItems+listTestExtras)
	}
	for _, in := range got {
		if want := counts[blobOf[in.ID]] > 1; in.Shared != want {
			t.Errorf("%s: Shared=%v, want %v", in.ID, in.Shared, want)
		}
	}
}
