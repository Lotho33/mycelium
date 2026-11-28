package api

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mycelium/internal/managers"
	"mycelium/internal/remote"
)

func setupInvitesDB(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(managers.InvitesSchema); err != nil {
		t.Fatal(err)
	}
	prev := managers.DB
	managers.DB = managers.NewDBManager(db)
	t.Cleanup(func() { db.Close(); managers.DB = prev })
}

func withRemote(t *testing.T, s remoteStatusResponse) {
	prev := inviteRemoteStatus
	inviteRemoteStatus = func() remoteStatusResponse { return s }
	t.Cleanup(func() { inviteRemoteStatus = prev })
}

func runningRemote() remoteStatusResponse {
	s := remoteStatusResponse{AppURL: "https://casa.tail1.ts.net/app/"}
	s.Status = remote.Status{Hostname: "casa", FQDN: "casa.tail1.ts.net", NodeID: "nNODE1CNTRL", IPv4: "100.64.0.5"}
	return s
}

// A fake Tailscale API: records calls, answers device invites.
func fakeTailscale(t *testing.T) *[]string {
	calls := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls = append(*calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer tskey-api-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/device/nNODE1CNTRL/device-invites":
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), `"multiUse":false`) {
				t.Errorf("body = %s", b)
			}
			w.Write([]byte(`[{"id":"inv42","inviteUrl":"https://login.tailscale.com/admin/invite/abc"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/tailnet/-/devices":
			w.Write([]byte(`{"devices":[{"nodeId":"nOTHER","addresses":["100.64.0.9"]},{"nodeId":"nNODE1CNTRL","addresses":["100.64.0.5","fd7a::5"]}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/device/nNODE1CNTRL/key":
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), `"keyExpiryDisabled":true`) {
				t.Errorf("key body = %s", b)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/tailnet/-/dns/preferences":
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"message":"no DNS servers configured"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/tailnet/-/settings":
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), `"httpsEnabled":true`) {
				t.Errorf("settings body = %s", b)
			}
		case r.Method == http.MethodDelete && r.URL.Path == "/device-invites/inv42":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	prev := tsAPIBase
	tsAPIBase = srv.URL
	t.Cleanup(func() { tsAPIBase = prev })
	return calls
}

func doJSON(t *testing.T, h http.HandlerFunc, method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	w := httptest.NewRecorder()
	h(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

func TestCreateInvite_SharesTheNode(t *testing.T) {
	setupInvitesDB(t)
	withRemote(t, runningRemote())
	calls := fakeTailscale(t)
	t.Setenv("MYCELIUM_REMOTE_API_TOKEN", "tskey-api-test")

	w, out := doJSON(t, createInvite, http.MethodPost, "/admin/pileus/invites", `{"label":"Fratello"}`)
	if w.Code != http.StatusOK || out["share_url"] != "https://login.tailscale.com/admin/invite/abc" || out["label"] != "Fratello" {
		t.Fatalf("create = %d %v", w.Code, out)
	}
	code, _ := out["code"].(string)
	if len(code) != 10 {
		t.Fatalf("code %q", code)
	}
	if _, ok := out["ShareID"]; ok {
		t.Fatal("the share id leaks to the dashboard")
	}

	r := httptest.NewRequest(http.MethodDelete, "/admin/pileus/invites/"+code, nil)
	r.SetPathValue("code", code)
	rw := httptest.NewRecorder()
	revokeInvite(rw, r)
	var rev map[string]any
	_ = json.Unmarshal(rw.Body.Bytes(), &rev)
	if rw.Code != http.StatusOK || rev["share_deleted"] != true {
		t.Fatalf("revoke = %d %v", rw.Code, rev)
	}
	want := []string{"POST /device/nNODE1CNTRL/device-invites", "DELETE /device-invites/inv42"}
	if strings.Join(*calls, ",") != strings.Join(want, ",") {
		t.Fatalf("calls = %v", *calls)
	}
}

// A link pasted by the admin is used as is, the API is not called.
func TestCreateInvite_PastedLink(t *testing.T) {
	setupInvitesDB(t)
	withRemote(t, runningRemote())
	calls := fakeTailscale(t)
	t.Setenv("MYCELIUM_REMOTE_API_TOKEN", "tskey-api-test")
	w, out := doJSON(t, createInvite, http.MethodPost, "/", `{"share_url":"https://login.tailscale.com/admin/invite/manual"}`)
	if w.Code != http.StatusOK || out["share_url"] != "https://login.tailscale.com/admin/invite/manual" || len(*calls) != 0 {
		t.Fatalf("create = %d %v, calls %v", w.Code, out, *calls)
	}
	if w, _ := doJSON(t, createInvite, http.MethodPost, "/", `{"share_url":"http://x"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("non-https link accepted: %d", w.Code)
	}
}

// A bad token: the error says so, and no invite is stored.
func TestCreateInvite_BadToken(t *testing.T) {
	setupInvitesDB(t)
	withRemote(t, runningRemote())
	fakeTailscale(t)
	t.Setenv("MYCELIUM_REMOTE_API_TOKEN", "tskey-api-wrong")
	w, _ := doJSON(t, createInvite, http.MethodPost, "/", `{}`)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "scaduto") {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	if list, _ := managers.DB.ListInvites(0); len(list) != 0 {
		t.Fatalf("invite stored anyway: %v", list)
	}
}

// Without remote access there is no address to invite to.
func TestCreateInviteNeedsRemote(t *testing.T) {
	setupInvitesDB(t)
	withRemote(t, remoteStatusResponse{})
	if w, _ := doJSON(t, createInvite, http.MethodPost, "/", `{"label":"x"}`); w.Code != http.StatusConflict {
		t.Fatalf("status = %d", w.Code)
	}
}

func TestListInvites_MessageParts(t *testing.T) {
	setupInvitesDB(t)
	withRemote(t, runningRemote())
	t.Setenv("MYCELIUM_REMOTE_API_TOKEN", "")
	_, out := doJSON(t, listInvites, http.MethodGet, "/", "")
	if out["address"] != "casa.tail1.ts.net" || out["app_url"] != "https://casa.tail1.ts.net/app/" ||
		!strings.HasPrefix(out["downloads"].(string), "https://github.com/") || out["auto_share"] != false {
		t.Fatalf("list = %v", out)
	}
}

// The machine's own Tailscale in use (no built-in node): the server finds
// its device by its Tailscale IP.
func TestCreateInvite_ExternalTailscale(t *testing.T) {
	setupInvitesDB(t)
	s := runningRemote()
	s.NodeID, s.IPv4 = "", ""
	s.External = &remote.External{IPv4: "100.64.0.5"}
	withRemote(t, s)
	calls := fakeTailscale(t)
	t.Setenv("MYCELIUM_REMOTE_API_TOKEN", "tskey-api-test")
	w, out := doJSON(t, createInvite, http.MethodPost, "/", `{}`)
	if w.Code != http.StatusOK || out["share_url"] == "" {
		t.Fatalf("create = %d %v", w.Code, out)
	}
	if (*calls)[0] != "GET /tailnet/-/devices" || (*calls)[1] != "POST /device/nNODE1CNTRL/device-invites" {
		t.Fatalf("calls = %v", *calls)
	}
}

// The setup runs every chosen step; one failing (MagicDNS refused here) is
// reported and doesn't stop the others.
func TestTailscaleSetup(t *testing.T) {
	withRemote(t, runningRemote())
	calls := fakeTailscale(t)
	t.Setenv("MYCELIUM_REMOTE_API_TOKEN", "tskey-api-test")
	w, out := doJSON(t, tailscaleSetup, http.MethodPost, "/", `{"key_expiry":true,"magic_dns":true,"https":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	got := map[string]bool{}
	for _, st := range out["steps"].([]any) {
		m := st.(map[string]any)
		got[m["step"].(string)] = m["ok"].(bool)
		if m["step"] == "magic_dns" && !strings.Contains(m["error"].(string), "no DNS servers") {
			t.Errorf("magic_dns error = %v", m["error"])
		}
	}
	if !got["key_expiry"] || !got["https"] || got["magic_dns"] || len(got) != 3 {
		t.Fatalf("steps = %v", got)
	}
	if len(*calls) != 3 {
		t.Fatalf("calls = %v", *calls)
	}
	// Only what is asked for.
	*calls = nil
	doJSON(t, tailscaleSetup, http.MethodPost, "/", `{"key_expiry":true}`)
	if len(*calls) != 1 || (*calls)[0] != "POST /device/nNODE1CNTRL/key" {
		t.Fatalf("calls = %v", *calls)
	}
}

func TestTailscaleSetup_NoToken(t *testing.T) {
	withRemote(t, runningRemote())
	t.Setenv("MYCELIUM_REMOTE_API_TOKEN", "")
	if w, _ := doJSON(t, tailscaleSetup, http.MethodPost, "/", `{"key_expiry":true}`); w.Code != http.StatusConflict {
		t.Fatalf("status = %d", w.Code)
	}
}
