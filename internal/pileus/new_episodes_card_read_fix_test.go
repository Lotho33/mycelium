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

// GetNewEpisodes is what the Home screen asks on every open, and series_latest
// keeps a card (a marshalled CatalogItem, ~2 KB) per known series. An answer
// carries the card of the few series with a new episode: reading every known
// card and throwing the rest away made the home path cost grow with the whole
// library. These tests count the card bytes a call reads out of the database.

// cardLog counts the bytes of series_latest's card column read from the DB.
type cardLog struct {
	mu    sync.Mutex
	bytes int64
}

func (l *cardLog) add(n int) {
	l.mu.Lock()
	l.bytes += int64(n)
	l.mu.Unlock()
}

// take is what was read since the last call, and resets the count.
func (l *cardLog) take() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.bytes
	l.bytes = 0
	return n
}

// Modernc.org/sqlite has no statement hook, so its connections come from a
// Driver wrapped here: everything is the real database, the rows that come
// back are counted.
type cardConnector struct{ log *cardLog }

func (c cardConnector) Driver() driver.Driver { return &sqlite.Driver{} }

func (c cardConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := (&sqlite.Driver{}).Open(":memory:")
	if err != nil {
		return nil, err
	}
	return &cardConn{conn: conn, log: c.log}, nil
}

type cardConn struct {
	conn driver.Conn
	log  *cardLog
}

func (c *cardConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &cardStmt{stmt: stmt, log: c.log}, nil
}

func (c *cardConn) Close() error { return c.conn.Close() }

//lint:ignore SA1019 the wrapper forwards what database/sql calls
func (c *cardConn) Begin() (driver.Tx, error) { return c.conn.Begin() }

type cardStmt struct {
	stmt driver.Stmt
	log  *cardLog
}

func (s *cardStmt) Close() error  { return s.stmt.Close() }
func (s *cardStmt) NumInput() int { return s.stmt.NumInput() }

func (s *cardStmt) Exec(args []driver.Value) (driver.Result, error) {
	//lint:ignore SA1019 the wrapper forwards what database/sql calls
	return s.stmt.Exec(args)
}

func (s *cardStmt) Query(args []driver.Value) (driver.Rows, error) {
	//lint:ignore SA1019 the wrapper forwards what database/sql calls
	rows, err := s.stmt.Query(args)
	if err != nil {
		return nil, err
	}
	return &cardRows{rows: rows, log: s.log}, nil
}

type cardRows struct {
	rows driver.Rows
	log  *cardLog
	cols []int // the indexes of the columns named "card"
}

func (r *cardRows) Close() error { return r.rows.Close() }

func (r *cardRows) Columns() []string {
	names := r.rows.Columns()
	r.cols = nil
	for i, name := range names {
		if name == "card" {
			r.cols = append(r.cols, i)
		}
	}
	return names
}

func (r *cardRows) Next(dest []driver.Value) error {
	if err := r.rows.Next(dest); err != nil {
		return err
	}
	for _, i := range r.cols {
		if b, ok := dest[i].([]byte); ok {
			r.log.add(len(b))
		}
	}
	return nil
}

// setupCardLogDB: an in-memory database with the tables the new-episode RPCs
// read, every card byte counted, and the pin cache empty.
func setupCardLogDB(t *testing.T) (*sql.DB, *cardLog) {
	t.Helper()
	log := &cardLog{}
	db := sql.OpenDB(cardConnector{log: log})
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

// A library of 400 known series and one new episode: the answer carries one
// card, so the home path must read one card.
func TestFixGetNewEpisodesReadsOnlyTheMatchingCards(t *testing.T) {
	db, log := setupCardLogDB(t)
	const owner = "fix-newep"
	if _, err := db.Exec(`INSERT INTO pileus_profiles(profile_id, device_id, name) VALUES(?, 'tv', 'M')`, owner); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	day := int64(24 * 3600)
	// The one series the profile follows, watched up to E3 five days ago.
	if _, err := db.Exec(`INSERT INTO watch_history(client_id, provider_id, playable_id, parent_id, navigation_context,
		title, poster, progress_time, total_time, is_completed, season_number, episode_number, last_updated)
		VALUES(?, 'p', 'new_ep', 'new', 'Serie new', 'Serie new', 'poster', 90, 100, 1, 1, 3, datetime(?, 'unixepoch'))`,
		owner, now.Unix()-5*day); err != nil {
		t.Fatal(err)
	}
	plot := strings.Repeat("trama ", 200)
	card := func(id, title string) []byte {
		return seriesCard(luaMeta{ID: id, Title: title, Plot: plot}, id)
	}
	// Every row is inside the 14-day window: filtering by window alone is not
	// enough, the cards of series nobody follows must not be read either.
	latest := func(id, title string, foundDaysAgo int64) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO series_latest(plugin_id, series_id, season_number, episode_number,
			air_date, found_at, checked_at, card) VALUES('p', ?, 1, 5, '2026-12-01', ?, ?, ?)`,
			id, now.Unix()-foundDaysAgo*day, now.Unix(), card(id, title)); err != nil {
			t.Fatal(err)
		}
	}
	latest("new", "Serie new", 2)
	cardLen := int64(len(card("new", "Serie new")))
	const others = 400
	for i := 0; i < others; i++ {
		id := fmt.Sprintf("s%03d", i)
		latest(id, fmt.Sprintf("Serie %s", id), 3)
	}

	h := &MediaHandler{}
	ctx := context.WithValue(
		context.WithValue(context.Background(), ctxKeyDeviceID{}, "tv"), ctxKeyProfileID{}, owner)
	// The first call fills the profile cache; the second one is measured.
	if _, err := h.GetNewEpisodes(ctx, &gen.NewEpisodesRequest{}); err != nil {
		t.Fatal(err)
	}
	log.take()
	ne, err := h.GetNewEpisodes(ctx, &gen.NewEpisodesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ne.Items) != 1 || ne.Items[0].SeriesId != "new" {
		t.Fatalf("new episodes = %v; want the one series with a new episode", ne.Items)
	}
	if it := ne.Items[0].Item; it == nil || it.Badge != BadgeNewEpisode || it.Title != "Serie new" {
		t.Errorf("the matching card is missing from the answer: %+v", ne.Items[0])
	}
	if read := log.take(); read > 3*cardLen {
		t.Errorf("%d bytes of card read for an answer that carries one %d-byte card: the %d known series are read too",
			read, cardLen, others)
	}
}

// The cards of the series that match are still the ones stored for them, and a
// series whose card was never fetched keeps no Item.
func TestFixGetNewEpisodesKeepsTheMatchingCards(t *testing.T) {
	db, _ := setupCardLogDB(t)
	const owner = "fix-newep-cards"
	if _, err := db.Exec(`INSERT INTO pileus_profiles(profile_id, device_id, name) VALUES(?, 'tv', 'M')`, owner); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	day := int64(24 * 3600)
	latest := func(id string, foundDaysAgo int64, withCard bool) {
		t.Helper()
		var blob []byte
		if withCard {
			blob = seriesCard(luaMeta{ID: id, Title: "Scheda " + id, FanartURL: "https://img.test/" + id}, id)
		}
		if _, err := db.Exec(`INSERT INTO series_latest(plugin_id, series_id, season_number, episode_number,
			air_date, found_at, checked_at, card) VALUES('p', ?, 2, 1, '2026-12-01', ?, ?, ?)`,
			id, now.Unix()-foundDaysAgo*day, now.Unix(), blob); err != nil {
			t.Fatal(err)
		}
	}
	// Two followed series with a new episode: one checked with details, one not.
	for _, id := range []string{"withcard", "nocard"} {
		if err := managers.DB.AddToMyList(owner, managers.MyListEntry{PluginID: "p", MediaID: id, MediaType: "series", Title: "In lista " + id}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE my_list SET added_at = ?`, now.Unix()-10*day); err != nil {
			t.Fatal(err)
		}
	}
	latest("withcard", 1, true)
	latest("nocard", 1, false)
	latest("unfollowed", 1, true)

	items, err := newEpisodesFor(owner, now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*gen.NewEpisode{}
	for _, it := range items {
		got[it.SeriesId] = it
	}
	if len(got) != 2 {
		t.Fatalf("new episodes = %v; want withcard and nocard", items)
	}
	if it := got["withcard"].Item; it == nil || it.Id != "withcard" || it.Badge != BadgeNewEpisode ||
		it.Title != "Scheda withcard" || it.Extra["fanart_url"] != "https://img.test/withcard" {
		t.Errorf("withcard card = %+v", got["withcard"].Item)
	}
	if got["nocard"].Item != nil {
		t.Errorf("nocard has no card stored: %+v", got["nocard"].Item)
	}
	if got["nocard"].EpisodeNumber != 1 || got["withcard"].EpisodeNumber != 1 {
		t.Errorf("episode numbers = %v/%v, want 1/1", got["withcard"].EpisodeNumber, got["nocard"].EpisodeNumber)
	}
}
