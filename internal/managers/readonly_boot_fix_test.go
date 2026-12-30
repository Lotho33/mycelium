package managers

import (
	"os"
	"path/filepath"
	"testing"

	"mycelium/internal/core"
)

// readOnlyData renders data/ non scrivibile (disco in sola lettura), come
// succede con un volume montato ro o con un filesystem che si è riempito.
func readOnlyData(t *testing.T) {
	t.Helper()
	dir := filepath.Join(core.BasePath, "data")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("rendere data/ in sola lettura: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
}

// Un database già aggiornato, riavviato con data/ in sola lettura: niente di
// nuovo va scritto (tabelle, colonne e indice esistono già), quindi l'avvio
// deve riuscire e il server deve poter servire.
func TestBoot_ReadOnlyDataDirectoryStillStarts(t *testing.T) {
	initDBOnOldDatabase(t) // primo avvio, disco scrivibile: tutto migrato
	readOnlyData(t)

	if err := InitDB(); err != nil {
		t.Fatalf("avvio con data/ in sola lettura: InitDB: %v", err)
	}
	// Il server deve poter leggere what c'è: Continue Watching e posizioni.
	var title string
	if err := DB.QueryRow(`SELECT title FROM watch_history WHERE playable_id='movie1'`).Scan(&title); err != nil {
		t.Errorf("lettura dopo il riavvio in sola lettura: %v", err)
	}
}
