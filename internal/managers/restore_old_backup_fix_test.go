package managers

import (
	"context"
	"path/filepath"
	"testing"
)

// TestRestore_OldBackupImportsIntoCurrentSchema: il ripristino di un backup
// fatto con una versione vecchia (tabelle con meno colonne) su un server
// aggiornato. Le colonne che solo questa parte conosce non devono far
// fallire la copia, e il database ripristinato deve reste leggibile e
// scrivibile.
func TestRestore_OldBackupImportsIntoCurrentSchema(t *testing.T) {
	live := initDBOnOldDatabase(t) // schema attuale, coi dati della 2.x

	// Il backup: com'era prima dell'ultimo aggiornamento (nessuna colonna
	// season_number/episode_number/episode_numbering).
	backupPath := filepath.Join(t.TempDir(), "mycelium.db")
	bdb, err := openSQLite(backupPath)
	if err != nil {
		t.Fatalf("aprire il backup: %v", err)
	}
	defer bdb.Close()
	if _, err := bdb.Exec(oldSchema); err != nil {
		t.Fatalf("schema del backup: %v", err)
	}
	seedOldData(t, bdb)

	copies := []TableCopy{
		{Table: "watch_history"},
		{Table: "pileus_devices", Keep: []string{"revoked_at", "token_gen"}},
		{Table: "pileus_profiles"},
		{Table: "my_list"},
	}
	if _, err := live.ImportTables(context.Background(), backupPath, copies); err != nil {
		t.Fatalf("ripristino di un backup vecchio: %v", err)
	}

	// Dopo il ripristino il server deve poter scrivere come sempre.
	if err := live.UpsertProgress("client1", "prov1", "movie2", "", "", "Un altro film", "", 10, 1200, 0, nil, "", 0, 0, 0, 0); err != nil {
		t.Errorf("scrittura dopo il ripristino: %v", err)
	}
	var n int
	if err := live.QueryRow(`SELECT COUNT(*) FROM watch_history`).Scan(&n); err != nil {
		t.Errorf("lettura dopo il ripristino: %v", err)
	}
	if n == 0 {
		t.Error("il database ripristinato è vuoto")
	}
}
