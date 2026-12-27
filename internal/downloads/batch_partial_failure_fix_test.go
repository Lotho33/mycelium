package downloads

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"mycelium/internal/engine"
	"mycelium/internal/managers"

	_ "modernc.org/sqlite"
)

// CreateBatch checks the free space once for the whole season and then inserts
// the items one by one, so a failure in the middle leaves the earlier episodes
// queued and the rest never queued. The gRPC handler (internal/pileus's
// CreateDownloads) answers with an error only while nothing was created, so a
// partial result would reach the client as a success: the season looks
// downloaded while episodes past the gap are never retried. These tests make
// one dl_items insert fail — as a transient DB error would — and require
// CreateBatch to report the failure instead of a partial season.

var errInjectedItemInsert = errors.New("injected: dl_items insert failed")

// itemFailDB passes every statement to a real in-memory SQLite DB except the
// failAt-th INSERT INTO dl_items, which fails.
type itemFailDB struct {
	inner       *sql.DB
	failAt      int
	mu          sync.Mutex
	itemInserts int
}

// failNow counts a dl_items insert and says whether this one must fail.
func (d *itemFailDB) failNow(query string) bool {
	if !strings.Contains(query, "INSERT INTO dl_items") {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.itemInserts++
	return d.itemInserts == d.failAt
}

func (d *itemFailDB) Open(string) (driver.Conn, error) { return &itemFailConn{d}, nil }
func (d *itemFailDB) Connect(context.Context) (driver.Conn, error) {
	return &itemFailConn{d}, nil
}
func (d *itemFailDB) Driver() driver.Driver { return d }

type itemFailConn struct{ d *itemFailDB }

func (c *itemFailConn) Prepare(query string) (driver.Stmt, error) {
	return &itemFailStmt{query: query, d: c.d}, nil
}
func (c *itemFailConn) Close() error { return nil }
func (c *itemFailConn) Begin() (driver.Tx, error) {
	return nil, errors.New("no transactions in this driver")
}

type itemFailStmt struct {
	query string
	d     *itemFailDB
}

func (s *itemFailStmt) Close() error  { return nil }
func (s *itemFailStmt) NumInput() int { return -1 }

func (s *itemFailStmt) Exec(args []driver.Value) (driver.Result, error) {
	if s.d.failNow(s.query) {
		return nil, errInjectedItemInsert
	}
	res, err := s.d.inner.ExecContext(context.Background(), s.query, driverArgs(args)...)
	if err != nil {
		return nil, err
	}
	return itemExecResult{res}, nil
}

func (s *itemFailStmt) Query(args []driver.Value) (driver.Rows, error) {
	rows, err := s.d.inner.QueryContext(context.Background(), s.query, driverArgs(args)...)
	if err != nil {
		return nil, err
	}
	return &itemQueryRows{rows: rows}, nil
}

func driverArgs(args []driver.Value) []any {
	vals := make([]any, len(args))
	for i, a := range args {
		vals[i] = a
	}
	return vals
}

type itemExecResult struct{ res sql.Result }

func (r itemExecResult) LastInsertId() (int64, error) { return r.res.LastInsertId() }
func (r itemExecResult) RowsAffected() (int64, error) { return r.res.RowsAffected() }

type itemQueryRows struct {
	rows *sql.Rows
	cols []string
}

func (r *itemQueryRows) Close() error { return r.rows.Close() }

func (r *itemQueryRows) Columns() []string {
	if r.cols == nil {
		r.cols, _ = r.rows.Columns()
	}
	return r.cols
}

func (r *itemQueryRows) Next(dest []driver.Value) error {
	if !r.rows.Next() {
		return io.EOF
	}
	vals := make([]driver.Value, len(dest))
	ptrs := make([]any, len(dest))
	for i := range ptrs {
		ptrs[i] = &vals[i]
	}
	if err := r.rows.Scan(ptrs...); err != nil {
		return err
	}
	copy(dest, vals)
	return nil
}

// itemFailEnv: a Manager over an in-memory DB whose dl_items inserts fail at
// failAt, with a resolver answering from a local server (no network, no ffmpeg).
func itemFailEnv(t *testing.T, failAt int) *Manager {
	t.Helper()
	real, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	real.SetMaxOpenConns(1) // :memory: means one DB per connection
	wrap := sql.OpenDB(&itemFailDB{inner: real, failAt: failAt})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "master.m3u8") {
			io.WriteString(w, testMaster)
			return
		}
		io.WriteString(w, testMedia)
	}))
	prevDB, prevSetting, prevCfg := managers.DB, setting, pluginDownloadConfig
	managers.DB = managers.NewDBManager(wrap)
	setting = func(_, def string) string { return def }
	pluginDownloadConfig = func(id string) engine.LuaManifestDownload {
		return engine.LuaManifestDownload{Enabled: id == "example"}
	}
	t.Cleanup(func() {
		up.Close()
		wrap.Close()
		real.Close()
		managers.DB, setting, pluginDownloadConfig = prevDB, prevSetting, prevCfg
	})
	m, err := Init(t.TempDir(), func(context.Context, string, string, string) (Source, error) {
		return Source{URL: up.URL + "/master.m3u8", IsHLS: true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m.ffmpeg = "/fake/ffmpeg"
	return m
}

// A season whose insert fails halfway must be reported as a failure, not as a
// partial success: the handler only turns err into an answer while nothing was
// created, so returning the items queued so far hides the gap.
func TestManager_BatchPartialFailureIsReportedAsFailure(t *testing.T) {
	m := itemFailEnv(t, 3)
	var items []ItemMeta
	for i := 1; i <= 5; i++ {
		items = append(items, ItemMeta{
			StreamID: "e" + string(rune('0'+i)), MediaID: "m" + string(rune('0'+i)),
			Title: "Ep " + string(rune('0'+i)), SeriesTitle: "Serie",
			SeasonNumber: 1, EpisodeNumber: int32(i), EpisodeNumbering: numberingAbsolute,
		})
	}
	ins, _, err := m.CreateBatch(context.Background(), BatchRequest{Owner: "p", PluginID: "example", Items: items})
	if err == nil {
		t.Fatal("batch reported as a success although the third episode's insert failed")
	}
	if len(ins) != 0 {
		n := m.queuedItems(t)
		t.Fatalf("partial batch (%d/5 created, err=%v) is returned with err: the client is told a success and episodes 3..5 are never queued (%d rows in dl_items)", len(ins), err, n)
	}
	// The failure is a real one: the episodes before the gap are in the DB.
	if n := m.queuedItems(t); n != 2 {
		t.Fatalf("injected failure did not stop the batch halfway: %d rows in dl_items", n)
	}
}

func (m *Manager) queuedItems(t *testing.T) int {
	t.Helper()
	var n int
	if err := managers.DB.QueryRow(`SELECT COUNT(*) FROM dl_items`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
