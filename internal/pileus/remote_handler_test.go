package pileus

import (
	"net"
	"testing"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
)

func TestRemoteLocalHostName(t *testing.T) {
	for host, want := range map[string]bool{
		"10.0.0.204:8000":          true,
		"192.168.1.10":             true,
		"[fd00::1]:8000":           true,
		"mycelium.local:8000":      true,
		"nas:8000":                 true,
		"100.101.102.103:8000":     false, // tailnet
		"mycelium.tail1234.ts.net": false,
		"demo.example.com":         false,
		"8.8.8.8:8000":             false,
		"":                         false,
	} {
		if got := localHostName(host); got != want {
			t.Errorf("localHostName(%q) = %v, want %v", host, got, want)
		}
	}
	if homeIP(net.ParseIP("100.64.0.1")) || !homeIP(net.ParseIP("172.16.5.5")) {
		t.Error("homeIP ranges")
	}
	for host, want := range map[string]bool{
		"100.101.102.103:8000":     true,
		"[fd7a:115c:a1e0::5]:8000": true,
		"mycelium.tail1234.ts.net": true,
		"mycelium":                 true,
		"demo.example.com":         false,
		"10.0.0.204:8000":          false,
	} {
		if got := tailnetHostName(host); got != want {
			t.Errorf("tailnetHostName(%q) = %v, want %v", host, got, want)
		}
	}
	if !tailnetIP(net.ParseIP("100.101.102.103")) || tailnetIP(net.ParseIP("10.0.0.5")) {
		t.Error("tailnetIP ranges")
	}
}

func TestValidRemotePlay(t *testing.T) {
	if validRemotePlay(nil) || validRemotePlay(&gen.RemotePlay{PluginId: "au"}) {
		t.Error("a play without a source passed")
	}
	if !validRemotePlay(&gen.RemotePlay{PluginId: "au", StreamId: "ep::1", StartAt: 12}) {
		t.Error("a valid play was refused")
	}
	if validRemotePlay(&gen.RemotePlay{PluginId: "au", StreamId: "ep::1", StartAt: -1}) {
		t.Error("a negative start passed")
	}
}
