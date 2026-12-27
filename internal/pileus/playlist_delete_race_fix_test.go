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

// DeletePlaylist and DeletePlaylistAdmin are the only writers that never take
// playlistMu, so an edit already in flight — one that read the row and is just
// about to store it — stores it back after the delete: PutPlaylist is an
// upsert, so the row reappears with the songs the user removed, after a delete
// that answered Ok. docs/pileus-contract.md says the playlist can change
// behind the client: the dashboard renames, deletes and imports.
//
// The store is held at the driver level (modernc.org/sqlite has no hook) so the
// window a changePlaylist leaves open is deterministic instead of lucky.

type putGate struct {
	mu      sync.Mutex
	armed   bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	closed  sync.Once
}

func newPutGate() *putGate {
	return &putGate{entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *putGate) arm() {
	g.mu.Lock()
	g.armed = true
	g.mu.Unlock()
}

// hold parks the next store of a playlist until letGo.
func (g *putGate) hold(q string) {
	g.mu.Lock()
	armed := g.armed
	g.mu.Unlock()
	if !armed || !strings.Contains(q, "INSERT INTO playlists") {
		return
	}
	g.once.Do(func() { close(g.entered) })
	<-g.release
}

// letGo releases every held statement, also from the cleanup of a test that
// never got that far.
func (g *putGate) letGo() { g.closed.Do(func() { close(g.release) }) }

// gateConnector hands out real sqlite connections whose stores can be held.
type gateConnector struct {
	dsn  string
	gate *putGate
}

func (c gateConnector) Driver() driver.Driver { return &sqlite.Driver{} }

func (c gateConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := (&sqlite.Driver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &gateConn{conn: conn, gate: c.gate}, nil
}

type gateConn struct {
	conn driver.Conn
	gate *putGate
}

func (c *gateConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &gateStmt{stmt: stmt, query: query, gate: c.gate}, nil
}

func (c *gateConn) Close() error { return c.conn.Close() }

//lint:ignore SA1019 the wrapper forwards what database/sql calls
func (c *gateConn) Begin() (driver.Tx, error) { return c.conn.Begin() }

type gateStmt struct {
	stmt  driver.Stmt
	query string
	gate  *putGate
}

func (s *gateStmt) Close() error  { return s.stmt.Close() }
func (s *gateStmt) NumInput() int { return s.stmt.NumInput() }

func (s *gateStmt) Exec(args []driver.Value) (driver.Result, error) {
	s.gate.hold(s.query)
	//lint:ignore SA1019 the wrapper forwards what database/sql calls
	return s.stmt.Exec(args)
}

//lint:ignore SA1019 the wrapper forwards what database/sql calls
func (s *gateStmt) Query(args []driver.Value) (driver.Rows, error) { return s.stmt.Query(args) }

// setupDeleteRaceDB: a database with one profile and a playlist of three songs,
// and a gate that can hold the next store of a playlist. More than one
// connection, so the delete can run while the edit is held.
func setupDeleteRaceDB(t *testing.T) *putGate {
	t.Helper()
	g := newPutGate()
	db := sql.OpenDB(gateConnector{dsn: "file:" + t.TempDir() + "/t.db", gate: g})
	db.SetMaxOpenConns(4)
	if _, err := db.Exec(testPinSchema + managers.PlaylistsSchema +
		`INSERT INTO pileus_profiles(profile_id,device_id,name) VALUES('anna','tel','Anna');`); err != nil {
		t.Fatal(err)
	}
	prev := managers.DB
	managers.DB = managers.NewDBManager(db)
	t.Cleanup(func() {
		g.letGo()
		db.Close()
		managers.DB = prev
	})
	return g
}

func playlistCtx() context.Context {
	return context.WithValue(context.WithValue(context.Background(), ctxKeyDeviceID{}, "tel"), ctxKeyProfileID{}, "anna")
}

func racePlaylist(t *testing.T, h *MediaHandler) string {
	t.Helper()
	var items []*gen.CatalogItem
	for i := range 3 {
		items = append(items, song(fmt.Sprintf("s%d", i), fmt.Sprintf("Titolo %d", i), "x", "1"))
	}
	p, err := h.SavePlaylist(playlistCtx(), &gen.SavePlaylistRequest{Playlist: &gen.Playlist{PluginId: "yt", Name: "Mia", Items: items}})
	if err != nil {
		t.Fatal(err)
	}
	return p.Id
}

// runDeleteWhile gives delete its window while the edit is held: without the
// lock it runs now, with the lock it waits for the edit to finish.
func runDeleteWhile(t *testing.T, g *putGate, delete func() error) {
	t.Helper()
	del := make(chan error, 1)
	go func() { del <- delete() }()
	done := false
	select {
	case err := <-del:
		done = true
		if err != nil {
			t.Fatalf("delete: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
	}
	g.letGo()
	if !done {
		if err := <-del; err != nil {
			t.Fatalf("delete: %v", err)
		}
	}
}

// The phone deletes the playlist while the dashboard takes a song out of it:
// the delete answered Ok, so the playlist must be gone afterwards.
func TestAuditDeletePlaylistLosesToAConcurrentEdit(t *testing.T) {
	g := setupDeleteRaceDB(t)
	h := &MediaHandler{}
	id := racePlaylist(t, h)

	g.arm()
	edit := make(chan error, 1)
	go func() { edit <- RemoveFromPlaylistAdmin(id, "s0") }()
	<-g.entered // the edit read the row and is held before storing it
	runDeleteWhile(t, g, func() error {
		r, err := h.DeletePlaylist(playlistCtx(), &gen.DeletePlaylistRequest{Id: id})
		if err != nil {
			return err
		}
		if !r.Ok {
			return fmt.Errorf("delete answered ok=false")
		}
		return nil
	})
	if err := <-edit; err != nil {
		t.Fatal(err)
	}
	if got, err := h.GetPlaylist(playlistCtx(), &gen.PlaylistRequest{Id: id}); err == nil {
		t.Fatalf("PROBLEM: la playlist eliminata è ricomparsa: %+v", got)
	}
}

// The same from the dashboard: DeletePlaylistAdmin against a song the client is
// adding right now.
func TestAuditDeletePlaylistAdminLosesToAConcurrentEdit(t *testing.T) {
	g := setupDeleteRaceDB(t)
	h := &MediaHandler{}
	id := racePlaylist(t, h)

	g.arm()
	edit := make(chan error, 1)
	go func() {
		_, err := h.AddToPlaylist(playlistCtx(), &gen.AddToPlaylistRequest{Id: id,
			Items: []*gen.CatalogItem{song("nuova", "Nuova", "x", "1")}})
		edit <- err
	}()
	<-g.entered
	runDeleteWhile(t, g, func() error { return DeletePlaylistAdmin(id) })
	if err := <-edit; err != nil {
		t.Fatal(err)
	}
	if _, err := GetPlaylistAdmin(id); err == nil {
		t.Fatalf("PROBLEM: la playlist eliminata dalla dashboard è ricomparsa: %+v", idsOf(t, id))
	}
}
