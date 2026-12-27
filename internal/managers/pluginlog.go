package managers

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"

	"mycelium/internal/core"
)

const (
	pluginLogMaxBytes = 2 * 1024 * 1024 // 2 MB per file
	pluginLogMaxFiles = 3               // keep .log + 2 rotated
	// pluginLogReopenEvery caps how often Append retries a failed log open,
	// so a broken log directory costs one open per N lines instead of one per line.
	pluginLogReopenEvery = 64
)

// PluginLogBuffer keeps a plugin's last N log lines in memory and writes
// them to a file rotated at 2 MB.
type PluginLogBuffer struct {
	lines []string
	total int64 // monotonically increasing, never wraps
	mu    sync.Mutex
	max   int

	fileMu  sync.Mutex
	logFile *os.File
	logPath string
	written int64
	// sinceOpen counts appends since the last reopen attempt; warnLogged makes
	// sure a failing log directory is reported once, not on every retry.
	sinceOpen  int
	warnLogged bool
	// closed is set by Close(): the reopen path is meant to survive a transient
	// open failure, not to undo a deliberate close.
	closed bool
}

func newPluginLogBuffer(pluginID string, maxLines int) *PluginLogBuffer {
	b := &PluginLogBuffer{max: maxLines}
	logDir := core.AppPath("data", "logs")
	if err := os.MkdirAll(logDir, 0755); err == nil {
		b.logPath = filepath.Join(logDir, pluginID+".log")
		b.openLogFile()
	}
	return b
}

func (b *PluginLogBuffer) openLogFile() {
	f, err := os.OpenFile(b.logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		b.warnLog("apertura log", err)
		return
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		b.warnLog("stat log", err)
		return
	}
	b.logFile = f
	b.written = info.Size()
	b.sinceOpen = 0
}

// warnLog reports a log-file failure once: the log file is the channel that
// may be broken, so the error has nowhere else to go. Called with fileMu held.
func (b *PluginLogBuffer) warnLog(op string, err error) {
	if b.warnLogged {
		return
	}
	b.warnLogged = true
	log.Printf("⚠️ %s plugin (%s): %v", op, b.logPath, err)
}

func (b *PluginLogBuffer) rotate() {
	if b.logFile != nil {
		b.logFile.Close()
		b.logFile = nil
	}
	// Shift rotated files: .log.2 → removed, .log.1 → .log.2, .log → .log.1
	for i := pluginLogMaxFiles - 1; i >= 1; i-- {
		older := fmt.Sprintf("%s.%d", b.logPath, i)
		newer := fmt.Sprintf("%s.%d", b.logPath, i-1)
		if i == 1 {
			newer = b.logPath
		}
		// ENOENT is normal: the rotated file may not exist yet.
		if err := os.Rename(newer, older); err != nil && !errors.Is(err, os.ErrNotExist) {
			b.warnLog("rotazione log", err)
		}
	}
	b.written = 0
	b.openLogFile()
}

// maxPluginLogLine caps one line a plugin logs.
const maxPluginLogLine = 4 << 10

func (b *PluginLogBuffer) Append(line string) {
	if len(line) > maxPluginLogLine {
		line = line[:maxPluginLogLine] + "…"
	}
	b.mu.Lock()
	b.lines = append(b.lines, line)
	if len(b.lines) > b.max {
		b.lines = b.lines[1:]
	}
	b.total++
	b.mu.Unlock()

	b.fileMu.Lock()
	defer b.fileMu.Unlock()
	if b.closed {
		// A hot reload or an unload closes this buffer while an in-flight plugin
		// call may still log here: reopening would leak an fd nobody owns.
		return
	}
	if b.logFile == nil {
		// A failed rotation must not silence logging for the rest of the
		// process: retry the open, throttled so a broken directory does not
		// cost an open syscall per line.
		b.sinceOpen++
		if b.sinceOpen < pluginLogReopenEvery {
			return
		}
		b.openLogFile()
		if b.logFile == nil {
			return
		}
	}
	data := []byte(line + "\n")
	if b.written+int64(len(data)) > pluginLogMaxBytes {
		b.rotate()
	}
	if b.logFile != nil {
		n, _ := b.logFile.Write(data)
		b.written += int64(n)
	}
}

func (b *PluginLogBuffer) Lines() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.lines))
	copy(out, b.lines)
	return out
}

// Snapshot returns a copy of all lines and the current total count.
func (b *PluginLogBuffer) Snapshot() (lines []string, total int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	lines = make([]string, len(b.lines))
	copy(lines, b.lines)
	return lines, b.total
}

func (b *PluginLogBuffer) Close() {
	b.fileMu.Lock()
	defer b.fileMu.Unlock()
	b.closed = true
	if b.logFile != nil {
		b.logFile.Close()
		b.logFile = nil
	}
}

// NewPluginLogBuffer is the exported constructor for use outside the managers package.
func NewPluginLogBuffer(pluginID string, maxLines int) *PluginLogBuffer {
	return newPluginLogBuffer(pluginID, maxLines)
}
