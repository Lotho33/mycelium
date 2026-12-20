package remote

import (
	"sync/atomic"
	"testing"
	"time"
)

// forceDetect runs a detection with the cache expired and waits for the
// background PTR lookup it may have started to finish.
func forceDetect(t *testing.T) External {
	t.Helper()
	ext.Lock()
	ext.at = time.Time{}
	ext.Unlock()
	e, ok := DetectExternal()
	if !ok {
		t.Fatal("detection found no external node")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		ext.Lock()
		busy := ext.ptrBusy
		ext.Unlock()
		if !busy {
			return e
		}
		if time.Now().After(deadline) {
			t.Fatal("PTR lookup never finished")
		}
		time.Sleep(time.Millisecond)
	}
}

// A failed PTR lookup must not be cached for ever: while the tailnet
// resolver is not answering yet (MagicDNS still coming up, timeout),
// later detections must ask again and pick the name up once it answers.
func TestAuditExternalFailedPTRIsCachedForever(t *testing.T) {
	const fqdn = "mycelium.tail1234.ts.net"
	var asked atomic.Int32
	resolving := atomic.Bool{} // false: the resolver does not answer
	fakeInterfaces(t, []ifaceInfo{{Name: "tailscale0", Up: true, Addrs: []string{"100.101.102.103/32"}}},
		func(ip string) string {
			asked.Add(1)
			if resolving.Load() {
				return fqdn
			}
			return ""
		})

	if e := forceDetect(t); e.FQDN != "" || e.Host() != "100.101.102.103" {
		t.Fatalf("first detection with a silent resolver: %+v", e)
	}
	if n := asked.Load(); n != 1 {
		t.Fatalf("PTR asked %d time(s) after the first detection", n)
	}

	resolving.Store(true) // the resolver answers from now on
	var e External
	for i := 0; i < 30; i++ { // > 2× externalTTL: enough to retry every way
		e = forceDetect(t)
	}
	if asked.Load() <= 1 || e.FQDN != fqdn || e.Host() != fqdn || !e.Matches(fqdn) {
		t.Fatalf("MagicDNS name never retried: the PTR was asked %d time(s) in total, so the one failed lookup is cached for ever. External=%+v Host()=%q Matches(%q)=%v",
			asked.Load(), e, e.Host(), fqdn, e.Matches(fqdn))
	}
}
