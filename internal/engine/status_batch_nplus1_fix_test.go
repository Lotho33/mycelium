package engine

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	"mycelium/internal/managers"
)

// stubRedis is an in-process RESP server that answers PING/GET/MGET/SET and
// counts round-trips, so a test can tell N+1 individual GETs from one MGET.
type stubRedis struct {
	ln  net.Listener
	mu  sync.Mutex
	get int // GET commands served
	mge int // MGET commands served
	val map[string]string
}

func newStubRedis(t *testing.T) *stubRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &stubRedis{ln: ln, val: map[string]string{}}
	go s.serve()
	t.Cleanup(func() { ln.Close() })
	return s
}

// useStubRedis points the process-wide managers.Redis at the stub and restores
// the previous value on cleanup.
func useStubRedis(t *testing.T, s *stubRedis) {
	t.Helper()
	prev := managers.Redis
	t.Cleanup(func() { managers.Redis = prev })
	if err := managers.InitRedis(s.ln.Addr().String()); err != nil {
		t.Fatalf("InitRedis(%s): %v", s.ln.Addr(), err)
	}
}

func (s *stubRedis) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

func (s *stubRedis) handle(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	for {
		args, ok := readRESPCommand(r)
		if !ok {
			return
		}
		if len(args) == 0 {
			continue // empty pipeline: go-redis expects no reply
		}
		switch strings.ToUpper(args[0]) {
		case "PING":
			w.WriteString("+PONG\r\n")
		case "GET":
			s.mu.Lock()
			s.get++
			v, found := s.val[args[1]]
			s.mu.Unlock()
			writeBulk(w, v, found)
		case "MGET":
			s.mu.Lock()
			s.mge++
			var body strings.Builder
			for _, k := range args[1:] {
				v, found := s.val[k]
				writeBulk(&body, v, found)
			}
			s.mu.Unlock()
			fmt.Fprintf(w, "*%d\r\n%s", len(args)-1, body.String())
		case "SET":
			s.mu.Lock()
			s.val[args[1]] = args[2]
			s.mu.Unlock()
			w.WriteString("+OK\r\n")
		default:
			// HELLO and friends: a Redis error makes go-redis stay on RESP2.
			w.WriteString("-ERR unknown command\r\n")
		}
		if err := w.Flush(); err != nil {
			return
		}
	}
}

// counts returns the (GET, MGET) round-trips served so far.
func (s *stubRedis) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.get, s.mge
}

func (s *stubRedis) set(key, value string) {
	s.mu.Lock()
	s.val[key] = value
	s.mu.Unlock()
}

func writeBulk(w io.Writer, v string, found bool) {
	if !found {
		io.WriteString(w, "$-1\r\n")
		return
	}
	fmt.Fprintf(w, "$%d\r\n%s\r\n", len(v), v)
}

func readRESPLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// readRESPCommand reads one RESP array of bulk strings (what go-redis sends).
func readRESPCommand(r *bufio.Reader) ([]string, bool) {
	hdr, err := readRESPLine(r)
	if err != nil || !strings.HasPrefix(hdr, "*") {
		return nil, false
	}
	n, err := strconv.Atoi(hdr[1:])
	if err != nil {
		return nil, false
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		h, err := readRESPLine(r)
		if err != nil || !strings.HasPrefix(h, "$") {
			return nil, false
		}
		l, err := strconv.Atoi(h[1:])
		if err != nil || l < 0 {
			return nil, false
		}
		buf := make([]byte, l+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, false
		}
		args = append(args, string(buf[:l]))
	}
	return args, true
}

// newFixManager builds count running plugins, each with a scheduled task and no
// required setting: statusFallback then has to read their health, which is what
// made a batch read cost one GET per plugin.
func newFixManager(t *testing.T, count int) (*LuaPluginManager, []string) {
	t.Helper()
	m := &LuaPluginManager{plugins: make(map[string]*LuaPlugin, count)}
	ids := make([]string, 0, count)
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("fix.nb%d", i)
		ids = append(ids, id)
		m.plugins[id] = &LuaPlugin{Manifest: LuaManifest{
			ID:    id,
			Name:  "NPlus" + strconv.Itoa(i),
			Tasks: []LuaManifestTask{{Function: "sync", Cron: "@every 1h"}},
		}}
		// "false" = started, so RunStateOf is running.
		managers.Settings.SetInMemory(pluginDisabledKey(id), "false")
	}
	return m, ids
}

// GetStatusBatch must read every plugin's health inside its own MGET: one
// round-trip for N plugins, not 1 MGET + N GET.
func TestFix_GetStatusBatch_SingleMGetNoPerPluginGet(t *testing.T) {
	const n = 10
	s := newStubRedis(t)
	useStubRedis(t, s)
	m, ids := newFixManager(t, n)

	statuses := m.GetStatusBatch(ids)
	if len(statuses) != n {
		t.Fatalf("GetStatusBatch: %d statuses, want %d", len(statuses), n)
	}
	for _, id := range ids {
		if statuses[id].Label != StatusSyncing {
			t.Fatalf("GetStatusBatch[%s].Label = %q, want %q (running, scheduled, never ran)", id, statuses[id].Label, StatusSyncing)
		}
	}

	gets, mgets := s.counts()
	if gets != 0 || mgets != 1 {
		t.Fatalf("GetStatusBatch(%d plugins): %d GET + %d MGET round-trips, want 0 GET + 1 MGET", n, gets, mgets)
	}
}

// GetMetaWithStatus must not fall back to one GET per plugin either.
func TestFix_GetMetaWithStatus_SingleMGetNoPerPluginGet(t *testing.T) {
	const n = 10
	s := newStubRedis(t)
	useStubRedis(t, s)
	m, _ := newFixManager(t, n)

	metas := m.GetMetaWithStatus()
	if len(metas) != n {
		t.Fatalf("GetMetaWithStatus: %d metas, want %d", len(metas), n)
	}
	for _, meta := range metas {
		if meta.Status.Label != StatusSyncing {
			t.Fatalf("GetMetaWithStatus[%s].Status.Label = %q, want %q", meta.ID, meta.Status.Label, StatusSyncing)
		}
	}

	gets, mgets := s.counts()
	if gets != 0 || mgets != 1 {
		t.Fatalf("GetMetaWithStatus(%d plugins): %d GET + %d MGET round-trips, want 0 GET + 1 MGET", n, gets, mgets)
	}
}

// GetReachabilityBatch must read every plugin's health in one MGET and report
// the same values as the per-plugin GetReachability.
func TestFix_GetReachabilityBatch_SingleMGetNoPerPluginGet(t *testing.T) {
	const n = 10
	s := newStubRedis(t)
	useStubRedis(t, s)
	m, ids := newFixManager(t, n)

	// plugin 1: successful run; plugin 2: over the failure threshold.
	s.set(pluginHealthKey(ids[1]), `{"last_ok_unix":1700000000,"consecutive_failures":0}`)
	s.set(pluginHealthKey(ids[2]), `{"last_ok_unix":1700000001,"consecutive_failures":2}`)

	got := m.GetReachabilityBatch(ids)
	gets, mgets := s.counts()
	if gets != 0 || mgets != 1 {
		t.Fatalf("GetReachabilityBatch(%d plugins): %d GET + %d MGET round-trips, want 0 GET + 1 MGET", n, gets, mgets)
	}
	if len(got) != n {
		t.Fatalf("GetReachabilityBatch: %d entries, want %d", len(got), n)
	}
	if got[ids[2]].Reachable {
		t.Fatalf("GetReachabilityBatch[%s].Reachable = true, want false after %d consecutive failures", ids[2], reachableFailureThreshold)
	}

	// Parity with the per-plugin read (its own GETs are the reference here).
	for _, id := range ids {
		wantReachable, wantLastOk := m.GetReachability(id)
		if got[id].Reachable != wantReachable || got[id].LastOkUnix != wantLastOk {
			t.Fatalf("GetReachabilityBatch[%s] = %+v, GetReachability = (%v, %d)", id, got[id], wantReachable, wantLastOk)
		}
	}
}

// The ListPlugins sequence (status batch + reachability batch) must not fall
// back to individual GETs: two MGETs in total for N plugins.
func TestFix_ListPluginsSequence_TwoMGetNoGet(t *testing.T) {
	const n = 10
	s := newStubRedis(t)
	useStubRedis(t, s)
	m, ids := newFixManager(t, n)

	statusMap := m.GetStatusBatch(ids)
	reachability := m.GetReachabilityBatch(ids)
	if len(statusMap) != n || len(reachability) != n {
		t.Fatalf("batches: %d statuses / %d reachability, want %d each", len(statusMap), len(reachability), n)
	}

	gets, mgets := s.counts()
	if gets != 0 || mgets != 2 {
		t.Fatalf("ListPlugins sequence (%d plugins): %d GET + %d MGET round-trips, want 0 GET + 2 MGET", n, gets, mgets)
	}
}

// The batch must return the same statuses as the per-plugin read.
func TestFix_GetStatusBatch_MatchesGetStatus(t *testing.T) {
	s := newStubRedis(t)
	useStubRedis(t, s)
	m, ids := newFixManager(t, 6)

	// plugin 1: explicit status; plugin 2: health with a successful run;
	// plugin 3: health with consecutive failures; the rest: nothing stored.
	s.set(pluginStatusKey(ids[1]), `{"label":"error","detail":"boom"}`)
	s.set(pluginHealthKey(ids[2]), `{"last_ok_unix":1700000000,"consecutive_failures":0}`)
	s.set(pluginHealthKey(ids[3]), `{"last_ok_unix":1700000000,"consecutive_failures":2}`)

	want := make(map[string]PluginStatus, len(ids))
	for _, id := range ids {
		want[id] = m.GetStatus(id)
	}
	got := m.GetStatusBatch(ids)
	if len(got) != len(want) {
		t.Fatalf("GetStatusBatch: %d statuses, want %d", len(got), len(want))
	}
	for _, id := range ids {
		if got[id] != want[id] {
			t.Fatalf("GetStatusBatch[%s] = %+v, GetStatus = %+v", id, got[id], want[id])
		}
	}
}
