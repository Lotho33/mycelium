package api

// The dashboard's SSE watcher renders getPluginsInfo every adminEventsTick
// (1.5 s). Reading each plugin's runtime status one by one cost two Redis
// round-trips per plugin (status + health fallback); the batch read that
// ListPlugins and GetMetaWithStatus already use costs one MGET in total.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"mycelium/internal/engine"
	"mycelium/internal/managers"
)

// adminStubRedis is an in-process RESP server answering PING/GET/MGET/SET and
// counting round-trips, so a test can tell N individual GETs from one MGET.
type adminStubRedis struct {
	addr string
	mu   sync.Mutex
	get  int
	mge  int
}

func newAdminStubRedis(t *testing.T) *adminStubRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &adminStubRedis{addr: ln.Addr().String()}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.handle(conn)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return s
}

func (s *adminStubRedis) handle(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	for {
		args, ok := adminReadRESPCommand(r)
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
			s.mu.Unlock()
			io.WriteString(w, "$-1\r\n") // nothing stored: the fallback path
		case "MGET":
			s.mu.Lock()
			s.mge++
			s.mu.Unlock()
			fmt.Fprintf(w, "*%d\r\n", len(args)-1)
			for range args[1:] {
				io.WriteString(w, "$-1\r\n")
			}
		case "SET":
			w.WriteString("+OK\r\n")
		default:
			// HELLO and friends: an error keeps go-redis on RESP2.
			w.WriteString("-ERR unknown command\r\n")
		}
		if err := w.Flush(); err != nil {
			return
		}
	}
}

// counts returns the (GET, MGET) round-trips served so far.
func (s *adminStubRedis) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.get, s.mge
}

func (s *adminStubRedis) reset() {
	s.mu.Lock()
	s.get, s.mge = 0, 0
	s.mu.Unlock()
}

func adminRESPLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// adminReadRESPCommand reads one RESP array of bulk strings.
func adminReadRESPCommand(r *bufio.Reader) ([]string, bool) {
	hdr, err := adminRESPLine(r)
	if err != nil || !strings.HasPrefix(hdr, "*") {
		return nil, false
	}
	n, err := strconv.Atoi(hdr[1:])
	if err != nil || n < 0 {
		return nil, false
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		h, err := adminRESPLine(r)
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

// nPlus1PluginManifest: no required setting, a real cron task, so the plugin is
// running with scheduled tasks and never stored a status — the case where
// statusFallback has to read the health key too.
func nPlus1PluginManifest(id string) string {
	return fmt.Sprintf(`id: %s
name: NPlus1
version: 1.0.0
description: prova N+1
direct_egress: true
pool_size: 1
entrypoints:
  probe: probe
settings:
  global:
    - id: base_url
      label: Base URL
      type: string
      default: http://default.invalid
tasks:
  - function: sync
    cron: "@every 1h"
`, id)
}

// getPluginsInfo must read every plugin's status in one MGET: no per-plugin
// GET, whatever the number of plugins.
func TestFix_GetPluginsInfo_SingleMGetNoPerPluginGet(t *testing.T) {
	const n = 10
	s := newAdminStubRedis(t)
	prevRedis := managers.Redis
	t.Cleanup(func() { managers.Redis = prevRedis })
	if err := managers.InitRedis(s.addr); err != nil {
		t.Fatalf("InitRedis(%s): %v", s.addr, err)
	}

	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("nplus1.plugin%d", i)
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(nPlus1PluginManifest(id)), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "init.lua"), []byte("function probe() return {} end"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := engine.LuaPlugins.LoadPlugin(dir); err != nil {
			t.Fatalf("LoadPlugin %s: %v", id, err)
		}
		t.Cleanup(func() { engine.LuaPlugins.UnloadPlugin(id) })
		// "false" = started: running with a scheduled task, so the status has
		// to be derived from the health key.
		managers.Settings.SetInMemory("plugin_"+id+"_disabled", "false")
		ids = append(ids, id)
	}

	// Load and warm-up traffic is not what this measures.
	s.reset()
	rec := httptest.NewRecorder()
	getPluginsInfo(rec, httptest.NewRequest(http.MethodGet, "/admin/plugins/info", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var all map[string]map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	for _, id := range ids {
		p, ok := all[id]
		if !ok {
			t.Fatalf("plugin %q missing from the response (have %d entries)", id, len(all))
		}
		rs, _ := p["runtime_status"].(map[string]any)
		if rs == nil || rs["label"] != engine.StatusSyncing {
			t.Fatalf("plugin %q runtime_status = %v, want label %q", id, rs, engine.StatusSyncing)
		}
	}

	gets, mgets := s.counts()
	if gets != 0 || mgets != 1 {
		t.Fatalf("getPluginsInfo with %d plugins: %d GET + %d MGET round-trips, want 0 GET + 1 MGET", n, gets, mgets)
	}
}
