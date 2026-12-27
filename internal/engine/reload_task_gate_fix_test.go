package engine

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// A whole reload — the dashboard's «Riavvia», a hot reload of the manifest, or
// an auto-update (which unloads and loads the same directory again) — replaces
// m.plugins[id] with a new *LuaPlugin. The anti-stacking state (the plugin's
// task lock and the set of functions with a run going) belongs to the plugin
// id, not to the instance: a task still running on the old instance must keep
// the replacement from starting a second execution of the same task, and a
// manual run must keep being refused.

func taskGateManifest(id, version string) string {
	return fmt.Sprintf(`id: %s
name: T
version: %s
direct_egress: true
pool_size: 2
entrypoints:
  probe: probe
tasks:
  - function: probe
    cron: "@every 5m"
`, id, version)
}

// The task logs one marker per execution. A run that started before the reload
// still calls the plugin by id, so its marker lands in the buffer the reload
// created: every execution of the task shows up there.
const taskGateInit = "function probe()\n  mycelium.log(\"RUN\")\n  return {}\nend\n"

// holdBgTaskSlots fills bgTaskSem so a task run parks on the slot instead of
// running — what a sync waiting beside a heavier background task does. The
// returned function gives every taken slot back and is safe to call twice.
func holdBgTaskSlots(t *testing.T) func() {
	t.Helper()
	held := 0
	for i := 0; i < bgTaskSlots()+4; i++ {
		if !TryAcquireBgTaskSem() {
			break
		}
		held++
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			for i := 0; i < held; i++ {
				ReleaseBgTaskSem()
			}
		})
	}
	t.Cleanup(release)
	return release
}

func TestReloadDoesNotStackTheSameTask(t *testing.T) {
	const id = "t.reload.gate"
	dir := writeTestPlugin(t, taskGateManifest(id, "v1"), taskGateInit)
	m := newTestManager(t)
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin: %v", err)
	}
	p1 := hotReloadPlugin(t, m, id)
	if len(p1.Manifest.Tasks) != 1 {
		t.Fatalf("manifest has %d tasks, want 1", len(p1.Manifest.Tasks))
	}
	task := p1.Manifest.Tasks[0]

	releaseSlots := holdBgTaskSlots(t)

	var wg sync.WaitGroup
	// finish releases the slots and waits for every started run: bounded, so a
	// run that never returns fails the test instead of hanging it.
	finish := func() bool {
		releaseSlots()
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		return waitForHotReload("the task runs to finish", 10*time.Second, func() bool {
			select {
			case <-done:
				return true
			default:
				return false
			}
		})
	}
	defer func() {
		if !finish() {
			t.Error("a task run never finished")
		}
	}()

	// A scheduled run of the task, still going: it holds the plugin's task lock
	// and waits for a bgTaskSem slot.
	wg.Add(1)
	go func() {
		defer wg.Done()
		m.runTaskNow(p1, task)
	}()
	if !waitForHotReload("the run to take the plugin's task lock", 5*time.Second, func() bool {
		rel, ok := m.TryAcquirePluginTaskLock(id)
		if ok {
			rel()
		}
		return !ok
	}) {
		t.Fatal("the first run never took the plugin's task lock")
	}

	// «Riavvia» (or an auto-update of the same version): the same directory,
	// loaded again, so the plugin gets a new instance.
	if err := m.loadPlugin(dir); err != nil {
		t.Fatalf("loadPlugin (reload): %v", err)
	}
	p2 := hotReloadPlugin(t, m, id)
	if p2 == p1 {
		t.Fatal("the reload did not replace the plugin instance")
	}

	// The replacement's own run of the same task must be refused while the run
	// that started before the reload is still going (runTaskNow: "a run of t
	// already running or queued makes this one a no-op"). The refusal is waited
	// for before any slot is released: runTaskNow gives up at once when the task
	// is busy, so its return means it was refused, while a run that was not
	// refused parks on a bgTaskSem slot and never returns.
	decided := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		m.runTaskNow(p2, task)
		close(decided)
	}()
	if !waitForHotReload("the replacement's run to be refused", 5*time.Second, func() bool {
		select {
		case <-decided:
			return true
		default:
			return false
		}
	}) {
		t.Error("after the reload the same task was not refused: the replacement started a second execution beside the one already going")
	}

	// The dashboard's manual run must be refused too (TryAcquirePluginTaskLock:
	// "a manual run never overlaps a scheduled run of the same plugin").
	if rel, ok := m.TryAcquirePluginTaskLock(id); ok {
		rel()
		t.Error("after the reload a manual run was admitted while a run of the same plugin is still going")
	}

	if !finish() {
		t.Error("a task run never finished")
	}
	// Exactly one execution: the one that started before the reload.
	lines, _ := p2.LogBuf.Snapshot()
	runs := 0
	for _, l := range lines {
		if strings.Contains(l, "RUN") {
			runs++
		}
	}
	if runs != 1 {
		t.Errorf("the task ran %d times, want 1: a reload let a second execution of the same task start beside the one already running", runs)
	}
}
