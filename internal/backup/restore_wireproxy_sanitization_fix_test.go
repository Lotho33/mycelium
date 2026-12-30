package backup

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// tamperedWireproxyConf keeps a legitimate [Interface]/[Peer] but adds the
// proxy sections wireproxy also reads: [http] and [TCPServerTunnel] open
// listeners and tunnels of their own (0.0.0.0:8888 here), exactly what
// normalizeWireguardConf drops from a dashboard upload.
const tamperedWireproxyConf = `[Interface]
PrivateKey = cHJpdmF0ZS1rZXktMzJieXRlcy1sb25nLWVub3VnaA==
Address = 10.66.66.2
DNS = 1.1.1.1

[Peer]
PublicKey = cGVlci1rZXktMzJieXRlcy1sb25nLWVub3VnaA==
Endpoint = 193.32.1.1:51820
AllowedIPs = 0.0.0.0/0

[http]
BindAddress = 0.0.0.0:8888

[TCPServerTunnel]
ListenPort = 9999
TargetAddress = 127.0.0.1:22
`

// TestAuditRestoreWireproxyBypassesSanitization: a backup whose wireproxy
// .conf carries proxy sections must not land in data/wireproxy as-is. The
// upload path sanitises every conf through managers.SaveWireproxyConf, and at
// boot ReapplyWireproxyAtBoot only rewrites the configs of profiles without a
// port, so an unsanitised file of an already-ported profile would be handed to
// `wireproxy -c` and open the sections it carries.
func TestAuditRestoreWireproxyBypassesSanitization(t *testing.T) {
	oldBase, oldDB := core.BasePath, managers.DB
	t.Cleanup(func() {
		core.BasePath, managers.DB = oldBase, oldDB
		managers.Settings.Load()
	})

	// A server with one wireproxy exit, port already assigned; the backup is
	// taken from a machine holding the tampered config.
	newServer(t, map[string]any{
		"egress_profiles": `[{"name":"casa","kind":"wireproxy","port":1081,"enabled":true,"proxy_url":"socks5://127.0.0.1:1081"}]`,
	})
	write(t, core.AppPath("data", "wireproxy", "casa.conf"), tamperedWireproxyConf)

	var file bytes.Buffer
	if err := Export(&file, ""); err != nil {
		t.Fatalf("Export: %v", err)
	}

	// A second server, without that exit's config on disk, restores only the VPN.
	newServer(t, map[string]any{})
	if _, err := Stage(bytes.NewReader(file.Bytes()), ""); err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if _, err := Schedule(Selection{SecVPN: {itemAll}}); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	ApplyPending()

	confPath := core.AppPath("data", "wireproxy", "casa.conf")
	raw, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatalf("restoring the VPN did not write %s: %v", confPath, err)
	}
	for _, bad := range []string{"[http]", "[TCPServerTunnel]", "0.0.0.0:8888", "ListenPort = 9999"} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("restored casa.conf still carries %q; wireproxy would open that listener:\n%s", bad, raw)
		}
	}
	// The legitimate part of the upload is kept, with our own [Socks5].
	for _, want := range []string{"[Interface]", "[Peer]", "Endpoint = 193.32.1.1:51820", "[Socks5]", "BindAddress = 127.0.0.1:1081"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("restored casa.conf lost %q:\n%s", want, raw)
		}
	}

	// Boot brings the process up from that file: it must still be sanitised.
	managers.ReapplyWireproxyAtBoot()
	if raw2, rerr := os.ReadFile(confPath); rerr == nil && strings.Contains(string(raw2), "[TCPServerTunnel]") {
		t.Errorf("ReapplyWireproxyAtBoot left the tunnel section in place:\n%s", raw2)
	}
}
