package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// loadSlowSearchPlugin installs a plugin whose search sleeps long enough to be
// cancelled mid-call, but not so long that a failing run hangs the suite.
func loadSlowSearchPlugin(t *testing.T, id string, sleepMillis int) *LuaPluginManager {
	t.Helper()
	dir := writeTestPlugin(t,
		"id: "+id+"\nname: T\npool_size: 1\nentrypoints:\n  search: search\n",
		fmt.Sprintf(`function search(args) mycelium.sleep(%d) return { items = {} } end`, sleepMillis))
	m := newTestManager(t)
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}
	return m
}

// A coalesced read (search, details, browse, streams) is shared between
// identical callers, but a caller that goes away must be released: today it
// waits for the whole flight, so a cancelled request keeps its RPC — and the
// plugin's LState — busy for the entire entrypoint budget.
func TestCallEntrypointJSONCtx_CancelReleasesTheCaller(t *testing.T) {
	m := loadSlowSearchPlugin(t, "t.coalesce.leader", 1500)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)

	start := time.Now()
	_, err := m.CallEntrypointJSONCtx(ctx, "t.coalesce.leader", "search", nil, "")
	el := time.Since(start)
	if err == nil {
		t.Fatalf("la chiamata è tornata dopo %s senza errore, ma il client aveva annullato: una richiesta annullata non deve attendere il volo condiviso", el)
	}
	if el > 600*time.Millisecond {
		t.Fatalf("la chiamata è tornata dopo %s, vuole poco dopo l'annullamento dei 100ms", el)
	}
}

// The other side of the same rule: one caller cancelling must not spoil the
// result for the others waiting on the same call.
func TestCallEntrypointJSONCtx_CancelKeepsTheSharedResult(t *testing.T) {
	m := loadSlowSearchPlugin(t, "t.coalesce.follower", 1500)

	type outcome struct {
		err    error
		waited time.Duration
	}
	got := make(chan outcome, 2)
	run := func(cancelAfter time.Duration) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if cancelAfter > 0 {
			time.AfterFunc(cancelAfter, cancel)
		}
		start := time.Now()
		_, err := m.CallEntrypointJSONCtx(ctx, "t.coalesce.follower", "search", nil, "")
		got <- outcome{err: err, waited: time.Since(start)}
	}
	// Both start together, so one leads and the other joins the same flight;
	// the first is the one that cancels, whichever of the two it is.
	go run(100 * time.Millisecond)
	go run(0)

	var cancelled, kept outcome
	for range 2 {
		o := <-got
		if o.err != nil {
			cancelled = o
			continue
		}
		kept = o
	}
	if cancelled.err == nil {
		t.Fatal("il client che ha annullato ha ricevuto comunque il risultato")
	}
	if cancelled.waited > 600*time.Millisecond {
		t.Fatalf("il client che ha annullato ha attenduto %s", cancelled.waited)
	}
	if kept.err != nil {
		t.Fatalf("il chiamante rimasto ha perso il risultato condiviso: %v", kept.err)
	}
}

// A client whose deadline ran out asks again at once: it must find the call it
// was waiting for, and a call nobody comes back for must stop.
func TestReadCoalescer_AbandonedCall(t *testing.T) {
	old := abandonedReadGrace
	t.Cleanup(func() { abandonedReadGrace = old })

	var c readCoalescer
	runs, stopped := 0, make(chan struct{})
	started, finish := make(chan struct{}, 2), make(chan struct{})
	fn := func(ctx context.Context) (json.RawMessage, error) {
		runs++
		started <- struct{}{}
		select {
		case <-finish:
			return json.RawMessage(`{"ok":true}`), nil
		case <-ctx.Done():
			close(stopped)
			return nil, ctx.Err()
		}
	}
	leave := func(key string) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, err := c.do(ctx, key, fn); done <- err }()
		<-started
		cancel()
		if err := <-done; err == nil {
			t.Fatal("il chiamante che ha annullato ha avuto un risultato")
		}
	}

	abandonedReadGrace = time.Hour
	leave("riprova")
	got := make(chan error, 1)
	go func() { _, err := c.do(context.Background(), "riprova", fn); got <- err }()
	for joined := false; !joined; time.Sleep(time.Millisecond) {
		c.mu.Lock()
		joined = c.flights["riprova"].refs == 1
		c.mu.Unlock()
	}
	close(finish)
	if err := <-got; err != nil || runs != 1 {
		t.Fatalf("il secondo tentativo: err=%v, chiamate al plugin=%d, vuole 1", err, runs)
	}

	finish = make(chan struct{})
	abandonedReadGrace = 10 * time.Millisecond
	leave("sola")
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("la chiamata che nessuno aspetta non è stata fermata")
	}
}
