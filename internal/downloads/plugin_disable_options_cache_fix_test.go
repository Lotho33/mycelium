package downloads

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"mycelium/internal/engine"
)

// Un plugin a cui l'admin toglie il download (unload, o re-upload con un
// manifest senza download.enabled) deve fermare subito le richieste nuove:
// le options già in cache non devono continuare ad accettarle per optionsTTL.
func TestFix_PluginDisableSkipsCachedOptions(t *testing.T) {
	e := newEnv(t)
	prevCfg := pluginDownloadConfig
	var down atomic.Bool
	pluginDownloadConfig = func(id string) engine.LuaManifestDownload {
		cfg := prevCfg(id)
		cfg.Enabled = cfg.Enabled && !down.Load()
		return cfg
	}
	t.Cleanup(func() { pluginDownloadConfig = prevCfg })

	// Le options sono in cache col plugin scaricabile: Available=true.
	if o, err := e.m.Options(context.Background(), "example", "s1", "prof"); err != nil || !o.Available {
		t.Fatalf("options con plugin scaricabile: %+v %v", o, err)
	}

	down.Store(true) // l'admin spegne il download di quel plugin

	_, err := e.m.Create(context.Background(), CreateRequest{
		Owner: "prof", PluginID: "example", ItemMeta: ItemMeta{StreamID: "s1", Title: "Ep 1"},
	})
	var ua ErrUnavailable
	if !errors.As(err, &ua) {
		t.Fatalf("Create accettato con il download del plugin spento: %v", err)
	}
	if ua.Reason != "Questo plugin non permette il download" {
		t.Fatalf("motivo inatteso: %q", ua.Reason)
	}

	if _, _, err = e.m.CreateBatch(context.Background(), BatchRequest{
		Owner: "prof", PluginID: "example",
		Items: []ItemMeta{{StreamID: "s1", Title: "Ep 1"}},
	}); !errors.As(err, &ua) {
		t.Fatalf("CreateBatch accettato con il download del plugin spento: %v", err)
	}
	if ua.Reason != "Questo plugin non permette il download" {
		t.Fatalf("motivo inatteso: %q", ua.Reason)
	}
}
