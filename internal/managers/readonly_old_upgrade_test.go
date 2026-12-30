package managers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mycelium/internal/core"
)

// Un database di una versione vecchia su un data/ in sola lettura (volume
// montato ro, filesystem pieno): l'aggiornamento non può scrivere, quindi
// l'avvio deve fallire subito con un errore chiaro — non hangare, non partire
// con uno schema a metà — e deve risistemarsi da solo appena il disco torna
// scrivibile, senza perdere le righe vecchie.
func TestBoot_OldDatabaseOnReadOnlyDiskFailsClearlyAndSelfHeals(t *testing.T) {
	oldBase, oldDB := core.BasePath, DB
	t.Cleanup(func() { core.BasePath, DB = oldBase, oldDB })

	dir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("creare data/: %v", err)
	}
	core.BasePath = filepath.Dir(dir)

	// Il database della versione vecchia, chiuso: come dopo uno spegnimento.
	seed, err := openSQLite(dbPath())
	if err != nil {
		t.Fatalf("apri il database vecchio: %v", err)
	}
	if _, err := seed.Exec(oldSchema); err != nil {
		t.Fatalf("schema della versione vecchia: %v", err)
	}
	seedOldData(t, seed)
	if err := seed.Close(); err != nil {
		t.Fatalf("chiudere il database vecchio: %v", err)
	}

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("rendere data/ in sola lettura: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	err = InitDB()
	if err == nil {
		t.Fatal("avvio riuscito con schema vecchio e data/ in sola lettura: le migrazioni non possono essere applicate, l'avvio avrebbe dovuto fallire")
	}
	if !strings.Contains(err.Error(), "readonly") {
		t.Errorf("errore poco chiaro per un disco in sola lettura: %v", err)
	}

	// Il disco torna scrivibile: l'avvio successivo migra e riprende, con i
	// dati della versione vecchia al loro posto.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("tornare scrivibile data/: %v", err)
	}
	if err := InitDB(); err != nil {
		t.Fatalf("riavvio con data/ scrivibile: InitDB: %v", err)
	}
	var title string
	if err := DB.QueryRow(`SELECT title FROM watch_history WHERE playable_id='movie1'`).Scan(&title); err != nil {
		t.Errorf("il film salvato dalla versione vecchia è perso: %v", err)
	}
	if title != "Un film" {
		t.Errorf("riga vecchia alterata: title=%q", title)
	}
}
