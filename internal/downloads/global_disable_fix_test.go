package downloads

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Il switch globale «download attivi» (admin → Download attivi) deve fermare
// davvero il server: i job in coda non partono e le richieste nuove vengono
// rifiutate, anche con le options del client ancora in cache.
func TestFix_GlobalDisableStopsJobsAndRefusesRequests(t *testing.T) {
	e := newEnv(t)

	// Le options sono in cache con l'interruttore acceso: Available=true.
	if o, err := e.m.Options(context.Background(), "example", "s1", "prof"); err != nil || !o.Available {
		t.Fatalf("options con download accesi: %+v %v", o, err)
	}
	queued := e.create(t, "prof")
	later := e.create(t, "p2", func(r *CreateRequest) {
		r.ItemMeta.StreamID = "s2"
		// Unix() tronca al secondo: con un secondo solo l'ora poteva essere già passata.
		r.NotBefore = time.Now().Add(2 * time.Second).Unix()
	})
	if later.Status != StatusScheduled {
		t.Fatalf("job non programmato: %+v", later)
	}

	e.set("download_enabled", "0")

	// Un job già in coda non parte.
	e.m.dispatch(context.Background())
	e.waitIdle(t)
	if e.runCount() != 0 {
		t.Fatalf("download %s eseguito anche con i download disattivati", queued.ID)
	}
	if got, _ := e.m.Get("prof", queued.ID); got == nil || got.Status != StatusQueued {
		t.Fatalf("job in coda lasciato stare: %+v", got)
	}

	// Una richiesta nuova è rifiutata, non accettata dalle options in cache.
	_, err := e.m.Create(context.Background(), CreateRequest{
		Owner: "prof", PluginID: "example", ItemMeta: ItemMeta{StreamID: "s1", Title: "Ep 1"},
	})
	var ua ErrUnavailable
	if !errors.As(err, &ua) {
		t.Fatalf("richiesta nuova accettata con i download disattivati: %v", err)
	}
	if ua.Reason != "I download sono disattivati sul server" {
		t.Fatalf("motivo inatteso: %q", ua.Reason)
	}

	// Il job programmato non parte quando arriva la sua ora.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		e.m.dispatch(context.Background())
		e.waitIdle(t)
	}
	if e.runCount() != 0 {
		t.Fatalf("job programmato %s eseguito con i download disattivati", later.ID)
	}
	if got, _ := e.m.Get("p2", later.ID); got == nil || got.Status != StatusScheduled {
		t.Fatalf("job programmato lasciato stare: %+v", got)
	}

	// Riaccendendo l'interruttore la coda riparte.
	e.set("download_enabled", "1")
	e.waitStatus(t, "prof", queued.ID, StatusCompleted)
}
