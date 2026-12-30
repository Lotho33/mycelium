package logometa

import (
	"context"
	"errors"
	"image"
	"testing"
	"time"
)

// The worker is one goroutine for the whole test binary and a test may leave
// it work: no pauses, and nothing it does on its own reaches the network. The
// machine is a normal one whatever it is: -race alone makes it look low-end.
func init() {
	slowPause = time.Millisecond
	lowEnd = func() bool { return false }
	offline := func(context.Context, string) (image.Image, error) {
		return nil, errors.New("no network in tests")
	}
	fetch, fetchBackdrop = offline, offline
}

// setHook replaces one of the package's hooks for the length of the test, under
// the lock the worker reads them with.
func setHook[T any](t *testing.T, hook *T, v T) {
	t.Helper()
	mu.Lock()
	prev := *hook
	*hook = v
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		*hook = prev
		mu.Unlock()
	})
}
