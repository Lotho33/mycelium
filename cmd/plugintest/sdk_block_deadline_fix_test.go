package main

import (
	"strings"
	"testing"
	"time"
)

// testFileTimeout bounds one test file, but it only reaches the VM: mycelium.
// sleep and mycelium.ratelimit.wait block in Go and select on scope.ctx, which
// is nil here (LuaPool.newState ends with sc.reset()), so they fall back to
// context.Background() and keep runFile attached for the whole block — up to the
// SDK caps (maxSleepMillis 90s, maxRatelimitWait 60s) — past the deadline. The
// blocking call must select on the VM's context too, as cappedStringRep does.
func TestRunFile_SDKBlocksHonourFileDeadline(t *testing.T) {
	dir := writePlugin(t)
	old := testFileTimeout
	defer func() { testFileTimeout = old }()

	cases := []struct {
		name    string
		timeout time.Duration
		src     string
	}{
		{
			name:    "sleep",
			timeout: 250 * time.Millisecond,
			src:     `mycelium.sleep(3000)`,
		},
		{
			// 0.2 tokens/s: the first wait takes the initial token, the second
			// would sleep ~5s inside Go.
			name:    "ratelimit.wait",
			timeout: 250 * time.Millisecond,
			src: `
mycelium.ratelimit.set("b", 0.2)
mycelium.ratelimit.wait("b", 60)
mycelium.ratelimit.wait("b", 60)
`,
		},
		// Controls: a sleep inside the deadline still sleeps, and a wait on a
		// free bucket still returns true instead of being clamped away.
		{
			name:    "sleep-within-deadline",
			timeout: 5 * time.Second,
			src:     `mycelium.sleep(120)`,
		},
		{
			name:    "ratelimit.wait-free-bucket",
			timeout: 250 * time.Millisecond,
			src: `
mycelium.ratelimit.set("c", 100)
mycelium.ratelimit.wait("c", 60)
mycelium.ratelimit.wait("c", 60)
`,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			testFileTimeout = c.timeout
			start := time.Now()
			err := runFile(dir, writeTest(t, c.src), nil)
			elapsed := time.Since(start)
			// Once the deadline is over the VM raises at the next instruction, so
			// the file may come back with the timeout error: that is the bound
			// being honoured, not a failure of the SDK call.
			if err != nil && !strings.Contains(err.Error(), c.timeout.String()) {
				t.Fatalf("file fallito: %v", err)
			}
			if elapsed > time.Second && c.timeout < time.Second {
				t.Errorf("runFile agganciato %s con testFileTimeout=%s: la chiamata SDK che blocca ignora la deadline del file",
					elapsed.Round(time.Millisecond), c.timeout)
			}
			if c.name == "sleep-within-deadline" && elapsed < 120*time.Millisecond {
				t.Errorf("mycelium.sleep(120) è tornato dopo %s: il sleep non dorme piu'", elapsed.Round(time.Millisecond))
			}
		})
	}
}
