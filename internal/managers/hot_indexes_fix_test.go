package managers

import (
	"fmt"
	"strings"
	"testing"

	"mycelium/internal/core"
)

// initDBInTempDir runs the real InitDB against a throwaway base directory, so
// the test sees exactly the schema the server creates at startup (tables,
// migrations and indexes), not a hand-written copy.
func initDBInTempDir(t *testing.T) *DBManager {
	t.Helper()
	oldBase, oldDB := core.BasePath, DB
	core.BasePath = t.TempDir()
	t.Cleanup(func() {
		core.BasePath, DB = oldBase, oldDB
	})
	if err := InitDB(); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	return DB
}

// queryPlan returns the EXPLAIN QUERY PLAN of q, one detail line per row.
func queryPlan(t *testing.T, m *DBManager, q string, args ...any) string {
	t.Helper()
	rows, err := m.Query("EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, notUsed any
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	return strings.Join(out, "\n")
}

// seedWatchHistory inserts n rows for one client, the last inProgress of them
// still unwatched-to-the-end, each one second apart (newest first).
func seedWatchHistory(t *testing.T, m *DBManager, n, inProgress int) {
	t.Helper()
	const cols = `INSERT INTO watch_history
		(client_id, provider_id, playable_id, parent_id, title, progress_time, total_time, is_completed, last_updated)
		VALUES `
	// Batched: one statement per 500 rows, to stay well under SQLite's
	// bound-parameter limit.
	const batch = 500
	for start := 0; start < n; start += batch {
		var vals []string
		var args []any
		for i := start; i < min(start+batch, n); i++ {
			completed := 1
			if i >= n-inProgress {
				completed = 0
			}
			vals = append(vals, "(?,?,?,?,?,?,?,?,datetime('now',?))")
			args = append(args, "client1", "prov1", fmt.Sprintf("id%d", i), fmt.Sprintf("series%d", i%10),
				"title", float64(i), 1000.0, completed, fmt.Sprintf("-%d seconds", i))
		}
		if _, err := m.Exec(cols+strings.Join(vals, ","), args...); err != nil {
			t.Fatalf("seed watch_history: %v", err)
		}
	}
}

// GetContinueWatchingFor is the Continue Watching RPC: it runs on every home
// screen and reads watch_history, a table that only grows (completed titles
// are never dropped). Without an index on (client_id, is_completed) it walks
// every row the client ever watched and sorts them in a TEMP B-TREE.
func TestContinueWatchingForUsesIndexNotTempBTree(t *testing.T) {
	m := initDBInTempDir(t)
	seedWatchHistory(t, m, 2000, 20)

	const q = `SELECT provider_id, playable_id FROM watch_history
		WHERE client_id = ? AND is_completed = 0
		ORDER BY last_updated DESC
		LIMIT ?`
	plan := queryPlan(t, m, q, "client1", 20)
	if strings.Contains(plan, "TEMP B-TREE") {
		t.Errorf("GetContinueWatchingFor sorts in a TEMP B-TREE, want an index-ordered scan:\n%s", plan)
	}
	if !strings.Contains(plan, "SEARCH watch_history USING INDEX") {
		t.Errorf("GetContinueWatchingFor does not search an index:\n%s", plan)
	}

	// The index must not change the answer: the newest uncompleted rows, first.
	rows, err := m.Query(q, "client1", 20)
	if err != nil {
		t.Fatalf("GetContinueWatchingFor query: %v", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var provider, playable string
		if err := rows.Scan(&provider, &playable); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, playable)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(got) != 20 {
		t.Fatalf("want the 20 uncompleted rows, got %d: %v", len(got), got)
	}
	for i, id := range got {
		if want := fmt.Sprintf("id%d", 1980+i); id != want {
			t.Fatalf("row %d = %q, want %q (newest first); order=%v", i, id, want, got)
		}
	}
}

// UpsertProgress runs on every player heartbeat (~15 s) for a series: it
// deletes the previous episode's row. Its predicates need parent_id, which the
// (client_id, provider_id, playable_id) primary key does not index, so the
// DELETE walks every row of the client on that plugin.
func TestUpsertProgressSiblingDeleteUsesSeriesIndex(t *testing.T) {
	m := initDBInTempDir(t)
	seedWatchHistory(t, m, 2000, 20)

	// Same statement UpsertProgress issues inside its transaction
	// (internal/managers/database.go).
	const q = `DELETE FROM watch_history WHERE client_id=? AND provider_id=? AND parent_id=? AND playable_id!=?`
	plan := queryPlan(t, m, q, "client1", "prov1", "series3", "id0")
	if !strings.Contains(plan, "parent_id=?") {
		t.Errorf("the series DELETE does not use an index on parent_id, it scans the client's rows:\n%s", plan)
	}
	// And it must still delete exactly the sibling rows of that series:
	// id1993 belongs to series3 (1993%10), the other 199 of its 200 rows go.
	res, err := m.Exec(q, "client1", "prov1", "series3", "id1993")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 199 {
		t.Errorf("want the 199 sibling rows of series3, deleted %d", n)
	}
}

// listTrustedDevices (internal/pileus/profile_pin.go) filters pileus_profile_trust
// by profile_id, which is not the leading column of its
// (device_id, profile_id) primary key: every call scans the whole table and
// sorts it. profiles_admin.go calls it once per profile.
func TestListTrustedDevicesUsesIndexNotScan(t *testing.T) {
	m := initDBInTempDir(t)
	for p := 0; p < 20; p++ {
		for d := 0; d < 3; d++ {
			if _, err := m.Exec(`INSERT INTO pileus_devices(device_id) VALUES(?)`, fmt.Sprintf("dev%d", (p*3+d)%60)); err != nil {
				t.Fatalf("seed device: %v", err)
			}
			if _, err := m.Exec(`INSERT INTO pileus_profile_trust(device_id, profile_id, created_at) VALUES(?,?,datetime('now',?))`,
				fmt.Sprintf("dev%d", (p*3+d)%60), fmt.Sprintf("prof%d", p), fmt.Sprintf("-%d seconds", d)); err != nil {
				t.Fatalf("seed trust: %v", err)
			}
		}
	}

	// Same statement listTrustedDevices runs.
	const q = `SELECT t.device_id FROM pileus_profile_trust t LEFT JOIN pileus_devices d ON d.device_id=t.device_id
		WHERE t.profile_id=? ORDER BY t.created_at`
	plan := queryPlan(t, m, q, "prof3")
	if strings.Contains(plan, "SCAN") {
		t.Errorf("listTrustedDevices scans pileus_profile_trust:\n%s", plan)
	}
	if strings.Contains(plan, "TEMP B-TREE") {
		t.Errorf("listTrustedDevices sorts in a TEMP B-TREE:\n%s", plan)
	}
	// The trusted devices of prof3, oldest first.
	rows, err := m.Query(q, "prof3")
	if err != nil {
		t.Fatalf("listTrustedDevices query: %v", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var dev string
		if err := rows.Scan(&dev); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, dev)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("want the 3 devices trusted for prof3, got %v", got)
	}
}
