package managers

import (
	"os"
	"testing"

	"mycelium/internal/core"
)

// fdsTo counts the open file descriptors of this process pointing at path.
func fdsTo(t *testing.T, path string) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("cannot count open fds on this platform: %v", err)
	}
	n := 0
	for _, e := range entries {
		target, err := os.Readlink("/proc/self/fd/" + e.Name())
		if err != nil {
			continue
		}
		if target == path {
			n++
		}
	}
	return n
}

// Close() must be terminal. A hot reload closes the old buffer (lua_plugin.go
// loadPlugin/UnloadPlugin) while an in-flight plugin call can still Append to
// it: the reopen-on-demand path in Append would then open a fresh fd that
// nobody owns any more, so every reload with a call in flight leaks one.
func TestPluginLogBufferCloseIsTerminal(t *testing.T) {
	old := core.BasePath
	core.BasePath = t.TempDir()
	t.Cleanup(func() { core.BasePath = old })

	b := newPluginLogBuffer("plg", 100)
	if b.logPath == "" {
		t.Fatal("no log path configured")
	}
	if n := fdsTo(t, b.logPath); n != 1 {
		t.Fatalf("expected one open fd on %s after open, got %d", b.logPath, n)
	}

	b.Close()
	if n := fdsTo(t, b.logPath); n != 0 {
		t.Fatalf("Close() left %d fd(s) open on %s", n, b.logPath)
	}

	before, err := os.ReadFile(b.logPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", b.logPath, err)
	}

	// Far more lines than the reopen throttle in Append.
	for i := 0; i < pluginLogReopenEvery+10; i++ {
		b.Append("dopo la chiusura")
	}

	if n := fdsTo(t, b.logPath); n != 0 {
		t.Fatalf("Append reopened the log file after Close(): %d fd(s) leaked", n)
	}
	after, err := os.ReadFile(b.logPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", b.logPath, err)
	}
	if len(after) != len(before) {
		t.Fatalf("the closed buffer wrote %d new bytes to %s", len(after)-len(before), b.logPath)
	}
}
