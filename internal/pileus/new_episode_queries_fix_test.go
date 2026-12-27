package pileus

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	sqlite "modernc.org/sqlite"

	"mycelium/internal/managers"
)

// The Home screen asks for Continue Watching and My List on every open, and
// the player heartbeats with UpdateProgress. None of those answers needs the
// whole series_latest table (with its card blobs), the owner's list read a
// second time, or the profile row the interceptor already checked through
// pinCache: these tests count the statements the RPCs run.

// queryLog records every statement handed to the database.
type queryLog struct {
	mu   sync.Mutex
	seen []string
}

func (l *queryLog) add(query string) {
	l.mu.Lock()
	l.seen = append(l.seen, query)
	l.mu.Unlock()
}

func (l *queryLog) reset() {
	l.mu.Lock()
	l.seen = nil
	l.mu.Unlock()
}

func (l *queryLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.seen...)
}

// count is how many statements mention table.
func (l *queryLog) count(table string) int {
	n := 0
	for _, q := range l.all() {
		if strings.Contains(q, table) {
			n++
		}
	}
	return n
}

// readsCard reports whether a statement reads series_latest's card column.
func (l *queryLog) readsCard() bool {
	for _, q := range l.all() {
		if strings.Contains(q, "series_latest") && strings.Contains(q, "card") {
			return true
		}
	}
	return false
}

// Modernc.org/sqlite has no statement hook, so its connections come from a
// Driver wrapped here: every statement is logged, everything else is the real
// database.
type logConnector struct{ log *queryLog }

func (c logConnector) Driver() driver.Driver { return &sqlite.Driver{} }

func (c logConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := (&sqlite.Driver{}).Open(":memory:")
	if err != nil {
		return nil, err
	}
	return &logConn{conn: conn, log: c.log}, nil
}

type logConn struct {
	conn driver.Conn
	log  *queryLog
}

func (c *logConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &logStmt{stmt: stmt, query: query, log: c.log}, nil
}

func (c *logConn) Close() error { return c.conn.Close() }

//lint:ignore SA1019 the wrapper forwards what database/sql calls
func (c *logConn) Begin() (driver.Tx, error) { return c.conn.Begin() }

type logStmt struct {
	stmt  driver.Stmt
	query string
	log   *queryLog
}

func (s *logStmt) Close() error  { return s.stmt.Close() }
func (s *logStmt) NumInput() int { return s.stmt.NumInput() }

func (s *logStmt) Exec(args []driver.Value) (driver.Result, error) {
	s.log.add(s.query)
	//lint:ignore SA1019 the wrapper forwards what database/sql calls
	return s.stmt.Exec(args)
}

func (s *logStmt) Query(args []driver.Value) (driver.Rows, error) {
	s.log.add(s.query)
	//lint:ignore SA1019 the wrapper forwards what database/sql calls
	return s.stmt.Query(args)
}

// setupQueryLogDB: an in-memory database with the tables the Home RPCs read,
// every statement recorded, and the pin cache empty (the RPCs' profile check
// goes through it).
func setupQueryLogDB(t *testing.T) (*sql.DB, *queryLog) {
	t.Helper()
	log := &queryLog{}
	db := sql.OpenDB(logConnector{log: log})
	db.SetMaxOpenConns(1) // one connection: one :memory: database
	for _, s := range []string{testProfileSchema, newEpWatchHistory, managers.MyListSchema, managers.SeriesLatestSchema} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("create schema: %v", err)
		}
	}
	prev := managers.DB
	managers.DB = managers.NewDBManager(db)
	clearPinCache()
	t.Cleanup(func() {
		db.Close()
		managers.DB = prev
		clearPinCache()
	})
	return db, log
}

// deviceProfileCtx is what the interceptor leaves behind: the paired device
// and the profile the client asked for.
func deviceProfileCtx(pid string) context.Context {
	return context.WithValue(
		context.WithValue(context.Background(), ctxKeyDeviceID{}, "tv"),
		ctxKeyProfileID{}, pid)
}

// A profile whose Continue Watching is all movies: no row of the answer can
// carry the badge, so the new-episode check — and the queries it runs — is not
// needed at all.
func TestFixContinueWatchingMoviesSkipNewEpisodeQueries(t *testing.T) {
	db, log := setupQueryLogDB(t)
	const owner = "fix-movies"
	if _, err := db.Exec(`INSERT INTO pileus_profiles(profile_id, device_id, name) VALUES(?, 'tv', 'M')`, owner); err != nil {
		t.Fatal(err)
	}
	const rows = 50
	for i := 0; i < rows; i++ {
		m := fmt.Sprintf("m%02d", i)
		if _, err := db.Exec(`INSERT INTO watch_history(client_id, provider_id, playable_id, title, poster,
			progress_time, total_time, is_completed) VALUES(?, 'p', ?, ?, 'poster', 40, 100, 0)`,
			owner, m, "Film "+m); err != nil {
			t.Fatal(err)
		}
		if err := managers.DB.AddToMyList(owner, managers.MyListEntry{
			PluginID: "p", MediaID: m, MediaType: "movie", Title: "Film " + m,
		}); err != nil {
			t.Fatal(err)
		}
		// Series this profile follows nowhere, each with a card of its own.
		if _, err := db.Exec(`INSERT INTO series_latest(plugin_id, series_id, season_number, episode_number,
			air_date, found_at, checked_at, card) VALUES('p', ?, 1, 5, '2026-12-01', ?, ?, ?)`,
			fmt.Sprintf("s%02d", i), time.Now().Add(-48*time.Hour).Unix(), time.Now().Unix(),
			seriesCard(luaMeta{ID: fmt.Sprintf("s%02d", i), Title: "Serie " + m}, fmt.Sprintf("s%02d", i))); err != nil {
			t.Fatal(err)
		}
	}

	h := &MediaHandler{}
	ctx := deviceProfileCtx(owner)
	// The first call fills the profile cache; the second one is measured.
	if _, err := h.GetContinueWatching(ctx, &gen.ContinueWatchingRequest{Limit: rows}); err != nil {
		t.Fatal(err)
	}
	log.reset()
	cw, err := h.GetContinueWatching(ctx, &gen.ContinueWatchingRequest{Limit: rows})
	if err != nil {
		t.Fatal(err)
	}
	if len(cw.Items) != rows {
		t.Fatalf("continue watching = %d items; want %d", len(cw.Items), rows)
	}
	for _, it := range cw.Items {
		if it.Badge != "" {
			t.Errorf("%s: badge %q; a movie never has a new episode", it.MediaId, it.Badge)
		}
	}
	if n := log.count("series_latest"); n != 0 {
		t.Errorf("%d queries on series_latest for a list without series; want none", n)
	}
	if n := log.count("my_list"); n != 0 {
		t.Errorf("%d queries on my_list for a list without series; want none", n)
	}
	if n := log.count("pileus_profiles"); n != 0 {
		t.Errorf("%d uncached pileus_profiles queries; the interceptor already checked the profile", n)
	}
}

// The badge still lands on the series row, without reading any card and
// without reading the owner's list twice.
func TestFixMyListBadgesWithoutReadingCardsOrListTwice(t *testing.T) {
	db, log := setupQueryLogDB(t)
	const owner = "fix-list"
	if _, err := db.Exec(`INSERT INTO pileus_profiles(profile_id, device_id, name) VALUES(?, 'tv', 'M')`, owner); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	day := int64(24 * 3600)
	if _, err := db.Exec(`INSERT INTO watch_history(client_id, provider_id, playable_id, parent_id, navigation_context,
		title, poster, progress_time, total_time, is_completed, season_number, episode_number, last_updated)
		VALUES(?, 'p', 's1_ep', 's1', 'Serie s1', 'Serie s1', 'poster', 90, 100, 1, 1, 3, datetime(?, 'unixepoch'))`,
		owner, now.Unix()-5*day); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO series_latest(plugin_id, series_id, season_number, episode_number,
		air_date, found_at, checked_at, card) VALUES('p', 's1', 1, 5, '2026-12-01', ?, ?, ?)`,
		now.Unix()-2*day, now.Unix(), seriesCard(luaMeta{ID: "s1", Title: "Serie s1"}, "s1")); err != nil {
		t.Fatal(err)
	}
	for _, e := range []managers.MyListEntry{
		{PluginID: "p", MediaID: "s1", MediaType: "series", Title: "Serie s1"},
		{PluginID: "p", MediaID: "movie1", MediaType: "movie", Title: "Film 1"},
	} {
		if err := managers.DB.AddToMyList(owner, e); err != nil {
			t.Fatal(err)
		}
	}

	h := &MediaHandler{}
	ctx := deviceProfileCtx(owner)
	if _, err := h.GetMyList(ctx, &gen.MyListRequest{}); err != nil {
		t.Fatal(err)
	}
	log.reset()
	ml, err := h.GetMyList(ctx, &gen.MyListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ml.Items) != 2 {
		t.Fatalf("my list = %d items; want 2", len(ml.Items))
	}
	for _, it := range ml.Items {
		want := ""
		if it.MediaId == "s1" {
			want = BadgeNewEpisode
		}
		if it.Badge != want {
			t.Errorf("%s: badge %q, want %q", it.MediaId, it.Badge, want)
		}
	}
	if log.readsCard() {
		t.Errorf("the badge check reads series_latest's card column: %v", log.all())
	}
	if n := log.count("my_list"); n != 1 {
		t.Errorf("%d queries on my_list; want 1 (the rows the call just read)", n)
	}
	if n := log.count("pileus_profiles"); n != 0 {
		t.Errorf("%d uncached pileus_profiles queries; the interceptor already checked the profile", n)
	}
}

// Every heartbeat of the player re-checked the profile with its own SELECT.
func TestFixProgressHeartbeatsUseTheProfileCache(t *testing.T) {
	db, log := setupQueryLogDB(t)
	const owner = "fix-heart"
	if _, err := db.Exec(`INSERT INTO pileus_profiles(profile_id, device_id, name) VALUES(?, 'tv', 'M')`, owner); err != nil {
		t.Fatal(err)
	}
	h := &MediaHandler{}
	ctx := deviceProfileCtx(owner)
	req := &gen.ProgressRequest{PluginId: "p", MediaId: "m1", Title: "Film", TotalDuration: 100}
	if _, err := h.UpdateProgress(ctx, req); err != nil {
		t.Fatal(err)
	}
	log.reset()
	for i := 0; i < 20; i++ {
		if _, err := h.UpdateProgress(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	if n := log.count("pileus_profiles"); n != 0 {
		t.Errorf("20 heartbeats ran %d pileus_profiles SELECTs; want none (pinCache)", n)
	}
	if n := log.count("watch_history"); n != 20 {
		t.Errorf("%d queries on watch_history; want the 20 saves", n)
	}
}

// The cached check still rejects a profile that doesn't exist: the cache
// stores existing profiles only.
func TestFixUnknownProfileStillRejected(t *testing.T) {
	setupQueryLogDB(t)
	h := &MediaHandler{}
	ctx := deviceProfileCtx("fix-absent")
	if _, err := h.UpdateProgress(ctx, &gen.ProgressRequest{PluginId: "p", MediaId: "m1"}); err == nil {
		t.Error("UpdateProgress on an unknown profile: want an error")
	}
	if _, err := h.DeleteProgress(ctx, &gen.DeleteProgressRequest{PluginId: "p", MediaId: "m1"}); err == nil {
		t.Error("DeleteProgress on an unknown profile: want an error")
	}
	if _, err := h.GetContinueWatching(ctx, &gen.ContinueWatchingRequest{}); err == nil {
		t.Error("GetContinueWatching on an unknown profile: want an error")
	}
	if _, err := h.GetMyList(ctx, &gen.MyListRequest{}); err == nil {
		t.Error("GetMyList on an unknown profile: want an error")
	}
}
