package core

// Regression test: httpConnectDial bounds the CONNECT handshake with
// context.AfterFunc(ctx, conn.SetDeadline(now)) and clears that deadline
// once the tunnel is up. The callback has to be unregistered before the
// deadline is cleared: when ctx is cancelled between the successful 200 OK
// and the return, the callback can still fire after the clearing and hand
// the caller a live connection whose deadline is already in the past, so
// the next I/O fails with "i/o timeout" instead of the cancellation.

import (
	"context"
	"net"
	"testing"
)

func TestHTTPConnectDialCancelDoesNotPoisonConnDeadline(t *testing.T) {
	// The window between the handshake succeeding and the tunnel being
	// handed back is a few instructions wide, so the race is hunted with
	// many attempts rather than one.
	const attempts = 400
	handedBack, poisoned := 0, 0

	for i := 0; i < attempts; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		// The proxy answers 200 OK and cancels immediately afterwards, so the
		// cancellation lands while the client is unwinding a handshake that
		// already succeeded.
		p := startFakeHTTPProxy(t, func(c net.Conn, head string) {
			if _, err := c.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
				return
			}
			cancel()
		})

		conn, err := ProxyDialer("http://"+p.addr)(ctx, "tcp", "example.com:443")
		if err != nil {
			// Cancellation noticed, nothing handed back: the safe outcome.
			cancel()
			continue
		}
		handedBack++
		// A healthy tunnel carries no deadline left; one poisoned by the
		// callback fails this write with i/o timeout.
		if _, werr := conn.Write([]byte("probe")); werr != nil {
			poisoned++
			t.Errorf("attempt %d: CONNECT returned a connection whose deadline is already expired: %v", i, werr)
		}
		conn.Close()
		cancel()
	}

	t.Logf("%d/%d attempts completed the handshake, %d with an expired deadline",
		handedBack, attempts, poisoned)
	if handedBack == 0 {
		t.Fatal("no attempt completed the handshake: the cancellation never reached the window")
	}
}
