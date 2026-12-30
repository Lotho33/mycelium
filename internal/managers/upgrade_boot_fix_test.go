package managers

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"mycelium/internal/core"
)

// oldSchema è data/mycelium.db come lo lascia una versione vecchia (2.x,
// prima delle ultime migrazioni): le tabelle di base e le colonne fino a
// logo_url, senza pileus_profile_trust, senza extra_json in my_list, senza
// card in series_latest e senza share_id in pileus_invites. È la forma più
// difficile per InitDB: deve creare le tabelle che non esistono e aggiungere
// ogni colonna mancante.
const oldSchema = `
CREATE TABLE watch_history (
	client_id TEXT,
	provider_id TEXT,
	playable_id TEXT,
	title TEXT,
	poster TEXT,
	progress_time REAL,
	total_time REAL,
	is_completed BOOLEAN,
	last_updated TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY (client_id, provider_id, playable_id)
);
CREATE TABLE pileus_devices (
	device_id   TEXT PRIMARY KEY,
	created_at  TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
	last_seen_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE pileus_profiles (
	profile_id  TEXT PRIMARY KEY,
	device_id   TEXT NOT NULL REFERENCES pileus_devices(device_id) ON DELETE CASCADE,
	name        TEXT NOT NULL,
	avatar_url  TEXT NOT NULL DEFAULT '',
	is_child    BOOLEAN NOT NULL DEFAULT 0,
	pin_hash    TEXT,
	created_at  TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE plugin_secrets (
	plugin_id  TEXT NOT NULL,
	profile_id TEXT NOT NULL,
	key        TEXT NOT NULL,
	value      TEXT NOT NULL,
	PRIMARY KEY (plugin_id, profile_id, key)
);
CREATE TABLE my_list (
	owner_id   TEXT NOT NULL,
	plugin_id  TEXT NOT NULL,
	media_id   TEXT NOT NULL,
	title      TEXT NOT NULL DEFAULT '',
	poster_url TEXT NOT NULL DEFAULT '',
	media_type TEXT NOT NULL DEFAULT '',
	year       INTEGER NOT NULL DEFAULT 0,
	rating     REAL NOT NULL DEFAULT 0,
	fanart_url TEXT NOT NULL DEFAULT '',
	logo_url   TEXT NOT NULL DEFAULT '',
	added_at   INTEGER NOT NULL,
	PRIMARY KEY (owner_id, plugin_id, media_id)
);
CREATE TABLE playlists (
	id         TEXT PRIMARY KEY,
	owner_id   TEXT NOT NULL,
	plugin_id  TEXT NOT NULL,
	name       TEXT NOT NULL,
	cover_url  TEXT NOT NULL DEFAULT '',
	count      INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL,
	items      BLOB
);
CREATE TABLE series_latest (
	plugin_id      TEXT NOT NULL,
	series_id      TEXT NOT NULL,
	season_number  INTEGER NOT NULL DEFAULT 0,
	episode_number INTEGER NOT NULL DEFAULT 0,
	air_date       TEXT NOT NULL DEFAULT '',
	found_at       INTEGER NOT NULL DEFAULT 0,
	checked_at     INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (plugin_id, series_id)
);
CREATE TABLE pileus_invites (
	code        TEXT PRIMARY KEY,
	label       TEXT NOT NULL DEFAULT '',
	share_url   TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	expires_at  INTEGER NOT NULL,
	revoked_at  INTEGER NOT NULL DEFAULT 0,
	devices     TEXT NOT NULL DEFAULT '[]'
);
`

// seedOldData scrive le righe che una versione vecchia aveva salvato.
func seedOldData(t *testing.T, db *sql.DB) {
	t.Helper()
	stmts := []string{
		`INSERT INTO watch_history(client_id,provider_id,playable_id,title,poster,progress_time,total_time,is_completed,last_updated)
		 VALUES('client1','prov1','movie1','Un film','p.jpg',300,1200,0,'2026-01-01 10:00:00')`,
		`INSERT INTO watch_history(client_id,provider_id,playable_id,title,poster,progress_time,total_time,is_completed,last_updated)
		 VALUES('client1','prov1','ep1','Un episodio','p.jpg',60,1440,0,'2026-01-02 10:00:00')`,
		`INSERT INTO pileus_devices(device_id) VALUES('dev1')`,
		`INSERT INTO pileus_profiles(profile_id,device_id,name) VALUES('prof1','dev1','Casa')`,
		`INSERT INTO plugin_secrets(plugin_id,profile_id,key,value) VALUES('p','prof1','user','marco')`,
		`INSERT INTO my_list(owner_id,plugin_id,media_id,title,added_at) VALUES('client1','prov1','m9','Da vedere',7)`,
		`INSERT INTO playlists(id,owner_id,plugin_id,name,count,updated_at) VALUES('pl1','client1','prov1','Mix',3,7)`,
		`INSERT INTO series_latest(plugin_id,series_id,season_number,episode_number,found_at) VALUES('prov1','s1',2,5,7)`,
		`INSERT INTO pileus_invites(code,label,created_at,expires_at) VALUES('ABCD','casa',7,99)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("dati della versione vecchia: %v", err)
		}
	}
}

// initDBOnOldDatabase crea il database di una versione vecchia sotto una
// directory temporanea e lo apre con InitDB (come fa il server all'avvio).
func initDBOnOldDatabase(t *testing.T) *DBManager {
	t.Helper()
	oldBase, oldDB := core.BasePath, DB
	core.BasePath = t.TempDir()
	t.Cleanup(func() { core.BasePath, DB = oldBase, oldDB })

	path := dbPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("creare data/: %v", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("apri il database vecchio: %v", err)
	}
	if _, err := db.Exec(oldSchema); err != nil {
		t.Fatalf("schema della versione vecchia: %v", err)
	}
	seedOldData(t, db)
	if err := db.Close(); err != nil {
		t.Fatalf("chiudere il database vecchio: %v", err)
	}

	if err := InitDB(); err != nil {
		t.Fatalf("avvio con il database vecchio: InitDB: %v", err)
	}
	return DB
}

// Un database creato da una versione vecchia, aperto dalla versione attuale:
// InitDB deve aggiungere colonne e tabelle che mancano, senza perdere righe.
func TestUpgrade_OldDatabaseKeepsEveryRow(t *testing.T) {
	m := initDBOnOldDatabase(t)

	var title string
	var progress float64
	if err := m.QueryRow(`SELECT title, progress_time FROM watch_history WHERE playable_id='movie1'`).Scan(&title, &progress); err != nil {
		t.Fatalf("il film salvato dalla versione vecchia non c'è più: %v", err)
	}
	if title != "Un film" || progress != 300 {
		t.Errorf("riga vecchia alterata: title=%q progress=%v", title, progress)
	}
	for _, q := range []string{
		`SELECT 1 FROM pileus_devices WHERE device_id='dev1'`,
		`SELECT 1 FROM pileus_profiles WHERE profile_id='prof1'`,
		`SELECT 1 FROM plugin_secrets WHERE value='marco'`,
		`SELECT 1 FROM my_list WHERE media_id='m9'`,
		`SELECT 1 FROM playlists WHERE id='pl1'`,
		`SELECT 1 FROM series_latest WHERE series_id='s1'`,
		`SELECT 1 FROM pileus_invites WHERE code='ABCD'`,
	} {
		var one int
		if err := m.QueryRow(q).Scan(&one); err != nil {
			t.Errorf("riga persa nell'aggiornamento (%s): %v", q, err)
		}
	}

	// Le colonne nuove esistono e sulle righe vecchie hanno il loro default.
	var parentID string
	var numbering int
	if err := m.QueryRow(`SELECT parent_id, episode_numbering FROM watch_history WHERE playable_id='ep1'`).Scan(&parentID, &numbering); err != nil {
		t.Fatalf("colonne nuove mancanti: %v", err)
	}
	if parentID != "" || numbering != 0 {
		t.Errorf("default sbagliati sulle righe vecchie: parent_id=%q numbering=%d", parentID, numbering)
	}
}

// Due avvii di fila: il secondo non deve fallire (le migrazioni sono
// idempotenti) e non deve toccare i dati.
func TestUpgrade_TwoConsecutiveStartsAreIdempotent(t *testing.T) {
	initDBOnOldDatabase(t)
	first := snapshotTables(t, DB)

	out := captureLog(func() {
		if err := InitDB(); err != nil {
			t.Fatalf("secondo avvio: InitDB: %v", err)
		}
	})
	if strings.Contains(out, "migrazione DB fallita") {
		t.Errorf("il secondo avvio ha logato migrazioni fallite:\n%s", out)
	}
	if second := snapshotTables(t, DB); second != first {
		t.Errorf("il secondo avvio ha cambiato il database:\nprimo=%s\nsecondo=%s", first, second)
	}
}

// snapshotTables è il contenuto di tutte le tabelle del server, come una
// stringa: due avvii di fila devono produrre la stessa stringa.
func snapshotTables(t *testing.T, m *DBManager) string {
	t.Helper()
	var sb strings.Builder
	tables, err := m.Query(`SELECT name FROM sqlite_master WHERE type='table' ORDER BY name`)
	if err != nil {
		t.Fatalf("elenco tabelle: %v", err)
	}
	var names []string
	for tables.Next() {
		var n string
		if err := tables.Scan(&n); err != nil {
			t.Fatalf("scan tabelle: %v", err)
		}
		names = append(names, n)
	}
	tables.Close()

	for _, tbl := range names {
		rows, err := m.Query(`SELECT * FROM ` + tbl)
		if err != nil {
			t.Fatalf("snapshot %s: %v", tbl, err)
		}
		cols, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatalf("colonne %s: %v", tbl, err)
		}
		for rows.Next() {
			vals := make([]any, len(cols))
			for i := range vals {
				vals[i] = new(any)
			}
			if err := rows.Scan(vals...); err != nil {
				rows.Close()
				t.Fatalf("snapshot scan %s: %v", tbl, err)
			}
			sb.WriteString(tbl)
			for _, v := range vals {
				sb.WriteString("|")
				fmt.Fprintf(&sb, "%v", *(v.(*any)))
			}
			sb.WriteString("\n")
		}
		rows.Close()
	}
	return sb.String()
}
