package managers

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mycelium/internal/core"
)

// A failed rotation used to leave logFile nil forever: Append dropped every
// later line even once the log directory was writable again.
func TestPluginLogRotateFailureDoesNotKillLoggingForever(t *testing.T) {
	old := core.BasePath
	core.BasePath = t.TempDir()
	t.Cleanup(func() { core.BasePath = old })

	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	b := newPluginLogBuffer("plg", 100)
	defer b.Close()
	if b.logPath == "" {
		t.Fatal("no log path configured")
	}
	logDir := filepath.Dir(b.logPath)

	// One more byte reaches pluginLogMaxBytes, so the next Append rotates.
	b.fileMu.Lock()
	b.written = pluginLogMaxBytes - 1
	b.fileMu.Unlock()

	// The log directory disappears exactly when rotate() runs.
	if err := os.RemoveAll(logDir); err != nil {
		t.Fatalf("RemoveAll(%s): %v", logDir, err)
	}
	b.Append("rotazione fallita")

	b.fileMu.Lock()
	closed := b.logFile == nil
	b.fileMu.Unlock()
	if !closed {
		t.Fatal("failed rotation left the log file open")
	}

	// The directory comes back: logging must resume by itself.
	if err := os.MkdirAll(logDir, 0755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", logDir, err)
	}
	for i := 1; i <= 200; i++ { // far more than the reopen throttle
		b.Append(fmt.Sprintf("dopo il recupero %d", i))
	}

	got, err := os.ReadFile(b.logPath)
	if err != nil {
		t.Fatalf("plugin logging is permanently dead even though the log directory exists again: %v", err)
	}
	if !strings.Contains(string(got), "dopo il recupero 200") {
		t.Fatalf("log file does not contain the lines appended after recovery: %q", got)
	}
	// The failed rename/open must not be invisible.
	if !strings.Contains(logs.String(), b.logPath) {
		t.Errorf("the failed rotate/open was not logged, got %q", logs.String())
	}
}
