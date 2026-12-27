package downloads

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"mycelium/internal/engine"
	"mycelium/internal/managers"

	_ "modernc.org/sqlite"
)

// A season batch inserts its episodes one by one, and every createItem asks
// for the plugin's preferred window: with the client's "download in the
// preferred hours" switch that reaches preferredWindow → learnedWindow →
// hourlyQuality, a SELECT on dl_quality_hourly per episode over rows that do
// not change while the loop runs. The window is a property of the plugin, not
// of the episode, so the reads must stay constant while the batch grows.

type learnedLog struct {
	mu     sync.Mutex
	tables map[string]int
}

func (l *learnedLog) note(query string, read bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !strings.Contains(query, "dl_quality_hourly") {
		return
	}
	kind := "write"
	if read {
		kind = "read"
	}
	l.tables[kind+":"+strings.TrimSpace(query)]++
}

func (l *learnedLog) count(kind string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	var n int
	for k, c := range l.tables {
		if strings.HasPrefix(k, kind+":") {
			n += c
		}
	}
	return n
}

func (l *learnedLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tables = map[string]int{}
}

// learnedDB passes every statement to a real in-memory SQLite DB and counts
// the ones that touch the learned-quality table.
type learnedDB struct {
	real *sql.DB
	log  *learnedLog
}

func (d *learnedDB) Open(string) (driver.Conn, error) { return &learnedConn{d}, nil }
func (d *learnedDB) Connect(context.Context) (driver.Conn, error) {
	return &learnedConn{d}, nil
}
func (d *learnedDB) Driver() driver.Driver { return d }

type learnedConn struct{ d *learnedDB }

func (c *learnedConn) Prepare(query string) (driver.Stmt, error) {
	return &learnedStmt{query: query, d: c.d}, nil
}
func (c *learnedConn) Close() error { return nil }
func (c *learnedConn) Begin() (driver.Tx, error) {
	return nil, errors.New("no transactions in this driver")
}

type learnedStmt struct {
	query string
	d     *learnedDB
}

func (s *learnedStmt) Close() error  { return nil }
func (s *learnedStmt) NumInput() int { return -1 }

func (s *learnedStmt) Exec(args []driver.Value) (driver.Result, error) {
	s.d.log.note(s.query, false)
	res, err := s.d.real.ExecContext(context.Background(), s.query, lwArgs(args)...)
	if err != nil {
		return nil, err
	}
	return lwExecResult{res}, nil
}

func (s *learnedStmt) Query(args []driver.Value) (driver.Rows, error) {
	s.d.log.note(s.query, true)
	rows, err := s.d.real.QueryContext(context.Background(), s.query, lwArgs(args)...)
	if err != nil {
		return nil, err
	}
	return &lwQueryRows{rows: rows}, nil
}

func lwArgs(args []driver.Value) []any {
	vals := make([]any, len(args))
	for i, a := range args {
		vals[i] = a
	}
	return vals
}

type lwExecResult struct{ res sql.Result }

func (r lwExecResult) LastInsertId() (int64, error) { return r.res.LastInsertId() }
func (r lwExecResult) RowsAffected() (int64, error) { return r.res.RowsAffected() }

type lwQueryRows struct {
	rows *sql.Rows
	cols []string
}

func (r *lwQueryRows) Close() error { return r.rows.Close() }

func (r *lwQueryRows) Columns() []string {
	if r.cols == nil {
		r.cols, _ = r.rows.Columns()
	}
	return r.cols
}

func (r *lwQueryRows) Next(dest []driver.Value) error {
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

// learnedEnv: a Manager over a counting in-memory DB whose plugin declares no
// preferred_hours, so its window can only come from the learned data.
func learnedEnv(t *testing.T) (*Manager, *learnedLog) {
	t.Helper()
	real, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	real.SetMaxOpenConns(1) // :memory: means one DB per connection
	log := &learnedLog{tables: map[string]int{}}
	wrap := sql.OpenDB(&learnedDB{real: real, log: log})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "master.m3u8") {
			io.WriteString(w, testMaster)
			return
		}
		io.WriteString(w, testMedia)
	}))
	now := time.Date(2026, 9, 29, 12, 0, 0, 0, time.Local)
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
		return Source{URL: up.URL + "/hls/master.m3u8", IsHLS: true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m.ffmpeg = "/fake/ffmpeg"
	m.now = func() time.Time { return now }
	// 1080p from 01:00 to 07:00, 720p the rest: learnedWindow says "01:00-07:00".
	for h := 0; h < 24; h++ {
		height := 720
		if h >= 1 && h < 7 {
			height = 1080
		}
		if _, err := managers.DB.Exec(`INSERT INTO dl_quality_hourly(plugin_id, hour, max_height, updated_at) VALUES('example',?,?,?)`,
			h, height, now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	log.reset() // seeding is not part of the batch
	return m, log
}

// seasonBatch queues n episodes of one season in the preferred window and
// checks they all land in it.
func seasonBatch(t *testing.T, m *Manager, n int) {
	t.Helper()
	items := make([]ItemMeta, 0, n)
	for i := 1; i <= n; i++ {
		items = append(items, ItemMeta{
			StreamID: fmt.Sprintf("e%d", i), MediaID: fmt.Sprintf("m%d", i), ParentID: "season1",
			Title: fmt.Sprintf("Ep %d", i), SeriesTitle: "Serie",
			SeasonNumber: 1, EpisodeNumber: int32(i), EpisodeNumbering: numberingAbsolute,
		})
	}
	ins, _, err := m.CreateBatch(context.Background(), BatchRequest{
		Owner: "p", PluginID: "example", Items: items, UsePreferredHours: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ins) != n {
		t.Fatalf("batch returned %d of %d episodes", len(ins), n)
	}
	want := time.Date(2026, 9, 30, 1, 0, 0, 0, time.Local).Unix()
	for _, in := range ins {
		if in.Status != StatusScheduled || in.ScheduledFor != want {
			t.Fatalf("episode %s: status %q at %d, want %q at %d", in.ID, in.Status, in.ScheduledFor, "01:00-07:00", want)
		}
	}
}

// The learned window is read once per batch, not once per episode: re-reading
// it inside the loop makes a 50-episode season cost 50 identical SELECTs.
func TestManager_CreateBatchLearnedWindowReadsAreNotPerItem(t *testing.T) {
	var small, large int
	t.Run("5 episodes", func(t *testing.T) {
		m, log := learnedEnv(t)
		seasonBatch(t, m, 5)
		small = log.count("read")
	})
	t.Run("50 episodes", func(t *testing.T) {
		m, log := learnedEnv(t)
		seasonBatch(t, m, 50)
		large = log.count("read")
	})
	if large > small {
		t.Fatalf("a 50-episode batch read dl_quality_hourly %d times while a 5-episode one read it %d: the learned window is looked up per item instead of once per batch", large, small)
	}
}
