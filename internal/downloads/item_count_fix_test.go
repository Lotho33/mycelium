package downloads

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"mycelium/internal/managers"

	_ "modernc.org/sqlite"
)

// itemCount decides whether a blob is shared with another profile: a
// swallowed DB error reads as 0 = "private", and Cancel/Delete then stop the
// other profile's download and delete its file (store.go's data model: an
// item's file goes only when no other item still uses it). These tests make
// that one query fail — as a transient DB error would — and require
// Cancel/Delete to abort without touching the shared blob.

var errInjectedCount = errors.New("injected: item count failed")

// countFailDB passes every statement to a real in-memory SQLite DB except
// SELECT COUNT(*) FROM dl_items, which fails.
type countFailDB struct{ inner *sql.DB }

func (d countFailDB) Open(string) (driver.Conn, error) { return &countFailConn{inner: d.inner}, nil }
func (d countFailDB) Connect(context.Context) (driver.Conn, error) {
	return &countFailConn{inner: d.inner}, nil
}
func (d countFailDB) Driver() driver.Driver { return d }

type countFailConn struct{ inner *sql.DB }

func (c *countFailConn) Prepare(query string) (driver.Stmt, error) {
	return &countFailStmt{query: query, inner: c.inner}, nil
}
func (c *countFailConn) Close() error { return nil }
func (c *countFailConn) Begin() (driver.Tx, error) {
	return nil, errors.New("no transactions in this driver")
}

type countFailStmt struct {
	query string
	inner *sql.DB
}

func (s *countFailStmt) Close() error  { return nil }
func (s *countFailStmt) NumInput() int { return -1 }

func (s *countFailStmt) Exec(args []driver.Value) (driver.Result, error) {
	if failsItemCount(s.query) {
		return nil, errInjectedCount
	}
	res, err := s.inner.ExecContext(context.Background(), s.query, anyValues(args)...)
	if err != nil {
		return nil, err
	}
	return sqlResult{res}, nil
}

func (s *countFailStmt) Query(args []driver.Value) (driver.Rows, error) {
	if failsItemCount(s.query) {
		return nil, errInjectedCount
	}
	rows, err := s.inner.QueryContext(context.Background(), s.query, anyValues(args)...)
	if err != nil {
		return nil, err
	}
	return &sqlRows{rows: rows}, nil
}

// failsItemCount matches itemCount's query — the only COUNT(*) on dl_items.
func failsItemCount(query string) bool {
	return strings.Contains(query, "COUNT(*)") && strings.Contains(query, "dl_items")
}

func anyValues(args []driver.Value) []any {
	vals := make([]any, len(args))
	for i, a := range args {
		vals[i] = a
	}
	return vals
}

type sqlResult struct{ res sql.Result }

func (r sqlResult) LastInsertId() (int64, error) { return r.res.LastInsertId() }
func (r sqlResult) RowsAffected() (int64, error) { return r.res.RowsAffected() }

type sqlRows struct {
	rows *sql.Rows
	cols []string
}

func (r *sqlRows) Close() error { return r.rows.Close() }

func (r *sqlRows) Columns() []string {
	if r.cols == nil {
		r.cols, _ = r.rows.Columns()
	}
	return r.cols
}

func (r *sqlRows) Next(dest []driver.Value) error {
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

// countFailEnv: a Manager whose DB passes everything through except the
// dl_items count, with one blob shared by two profiles' items and its file
// on disk.
func countFailEnv(t *testing.T) *Manager {
	t.Helper()
	real, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	real.SetMaxOpenConns(1) // :memory: means one DB per connection
	wrap := sql.OpenDB(countFailDB{inner: real})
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
	if _, err := managers.DB.Exec(`INSERT INTO dl_blobs(blob_id, dedupe_key, plugin_id, stream_id, owner_id, status, created_at)
		VALUES('blob1', 'k', 'example', 's1', 'anna', 'running', 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := managers.DB.Exec(`INSERT INTO dl_items(download_id, blob_id, owner_id, media_id, title, created_at)
		VALUES('item-a', 'blob1', 'anna', 'm1', 'Ep 1', 0), ('item-b', 'blob1', 'bruno', 'm1', 'Ep 1', 0)`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.finalPath("blob1"), []byte("mkv"), 0o644); err != nil {
		t.Fatal(err)
	}
	return m
}

// Cancel must abort instead of canceling and deleting a blob another profile
// is still downloading, when the item count fails.
func TestManager_CancelOnCountErrorKeepsSharedBlob(t *testing.T) {
	m := countFailEnv(t)
	if err := m.Cancel("anna", "item-a"); err == nil {
		t.Fatal("cancel succeeded although the item count failed")
	}
	b, err := loadBlob("blob1")
	if err != nil {
		t.Fatal(err)
	}
	if b.Status == StatusCanceled {
		t.Fatal("shared blob canceled although the item count failed")
	}
	if !fileExists(m.finalPath("blob1")) {
		t.Fatal("shared file deleted although the item count failed")
	}
}

// Delete must abort instead of deleting a shared blob — file and the other
// profile's item included — when the item count fails.
func TestManager_DeleteOnCountErrorKeepsSharedBlob(t *testing.T) {
	m := countFailEnv(t)
	if err := m.Delete("anna", "item-a"); err == nil {
		t.Fatal("delete succeeded although the item count failed")
	}
	if _, err := loadBlob("blob1"); err != nil {
		t.Fatal("shared blob deleted although the item count failed")
	}
	if !fileExists(m.finalPath("blob1")) {
		t.Fatal("shared file deleted although the item count failed")
	}
	if _, err := loadItem("bruno", "item-b"); err != nil {
		t.Fatal("the other profile's item was deleted")
	}
}
