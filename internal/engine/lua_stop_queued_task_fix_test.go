package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mycelium/internal/managers"
)

// runTaskNow checks IsOperational BEFORE it waits on p.gate.mu and bgTaskSem,
// so a task queued behind a saturated bgTaskSem (two warmups, or 1 slot on a
// low-end machine) still ran its entrypoint after the admin pressed «Ferma» on
// that plugin: the outbound calls the admin wanted cut kept going, for up to
// the entrypoint timeout.
func TestFix_StoppedPlugin_DoesNotRunTaskQueuedOnBgTaskSem(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	// Closed at cleanup, i.e. after every defer of this test: the queued run
	// must still be able to reach the server while it is being checked.
	t.Cleanup(srv.Close)

	dir := writeTestPlugin(t,
		// cron "": manual-only, so loadPlugin's scheduler pass cannot run this
		// task beside the one this test queues by hand.
		"id: t.stopqueued\nname: T\ndirect_egress: true\npool_size: 1\n"+
			"entrypoints:\n  probe: probe\ntasks:\n  - function: probe\n    cron: \"\"\n",
		fmt.Sprintf("function probe(args)\n\tmycelium.network.get(\"%s\")\n\treturn { ok = true }\nend", srv.URL))

	m := newTestManager(t)
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}
	id := "t.stopqueued"
	managers.Settings.SetInMemory(pluginDisabledKey(id), "false")
	m.mu.RLock()
	p := m.plugins[id]
	m.mu.RUnlock()
	if p == nil || len(p.Manifest.Tasks) == 0 {
		t.Fatal("plugin o task non caricati")
	}
	if !m.IsOperational(id) {
		t.Fatal("il plugin dovrebbe essere operativo prima del test")
	}

	// Saturate the process-wide background-task budget, as two warmups would.
	// Each holder takes one slot and gives it back when its release closes.
	slots := cap(bgTaskSem)
	release := make([]chan struct{}, slots)
	var holders sync.WaitGroup
	holders.Add(slots)
	for i := range release {
		ch := make(chan struct{})
		release[i] = ch
		go func(ch chan struct{}) {
			defer holders.Done()
			bgTaskSem <- struct{}{}
			<-ch
			<-bgTaskSem
		}(ch)
	}
	t.Cleanup(func() {
		for _, ch := range release {
			if ch != nil {
				close(ch)
			}
		}
		holders.Wait()
	})
	for waited := time.Now(); len(bgTaskSem) < slots && time.Since(waited) < 5*time.Second; {
		time.Sleep(time.Millisecond)
	}
	if len(bgTaskSem) != slots {
		t.Fatalf("bgTaskSem non saturato: %d/%d slot presi", len(bgTaskSem), slots)
	}

	done := make(chan struct{})
	go func() {
		m.runTaskNow(p, p.Manifest.Tasks[0])
		close(done)
	}()

	// Wait until it is parked: gate.mu is held and every slot is taken, so it
	// cannot have got past the gate yet.
	for waited := time.Now(); ; {
		if p.gate.mu.TryLock() {
			p.gate.mu.Unlock() // not parked yet: keep polling
		} else {
			break
		}
		if time.Since(waited) > 5*time.Second {
			t.Fatal("il task non si è messo in coda su bgTaskSem entro 5s")
		}
		select {
		case <-done:
			t.Fatal("runTaskNow non ha mai attenduto bgTaskSem")
		default:
		}
		time.Sleep(2 * time.Millisecond)
	}

	// The admin stops the plugin while the task waits.
	managers.Settings.SetInMemory(pluginDisabledKey(id), "true")
	if m.IsOperational(id) {
		t.Fatal("IsOperational() == true dopo la chiusura del plugin")
	}

	close(release[0]) // one slot frees up
	release[0] = nil
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("runTaskNow non termina dopo la liberazione di uno slot")
	}

	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Errorf("il task di un plugin fermato ha eseguito %d chiamate di rete, want 0", got)
	}
}
