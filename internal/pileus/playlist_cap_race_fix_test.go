package pileus

import (
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"mycelium/internal/managers"

	_ "modernc.org/sqlite"
)

// The cap is counted from what is already stored, so counting it and writing
// the new playlist have to be one step: SavePlaylist without an id and the
// import worker run in parallel, and a check on a snapshot lets them all
// through at once.
func TestPlaylistPerOwnerCapHoldsUnderParallelCalls(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(managers.PlaylistsSchema); err != nil {
		t.Fatal(err)
	}
	old := managers.DB
	managers.DB = managers.NewDBManager(db)
	t.Cleanup(func() {
		db.Close()
		managers.DB = old
	})

	const callers = 900
	var made, refused atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := createPlaylist("anna", "yt", fmt.Sprintf("P%d", i), nil)
			switch {
			case err == nil:
				made.Add(1)
			case status.Code(err) == codes.ResourceExhausted:
				refused.Add(1)
			default:
				t.Errorf("createPlaylist: %v", err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	have, err := managers.DB.ListPlaylists("anna", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(have) > playlistsPerOwner {
		t.Fatalf("%d playlist per un profilo, il limite dichiarato è %d", len(have), playlistsPerOwner)
	}
	if made.Load() != playlistsPerOwner || len(have) != playlistsPerOwner {
		t.Fatalf("%d createPlaylist accettate e %d righe scritte, attendute %d", made.Load(), len(have), playlistsPerOwner)
	}
	if refused.Load() != callers-playlistsPerOwner {
		t.Fatalf("%d rifiutate con RESOURCE_EXHAUSTED, attendute %d", refused.Load(), callers-playlistsPerOwner)
	}
}
