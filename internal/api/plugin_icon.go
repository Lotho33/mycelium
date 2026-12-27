package api

import (
	"net/http"
	"path/filepath"
	"strings"

	"mycelium/internal/engine"
)

// pluginIcon serves a plugin's branding icon (manifest `icon:`) for the Pileus
// side menu. Public, no auth — an icon is not secret and the client fetches it
// without a token, the same way it hits /pileus/info. 404 when the plugin
// declares no icon or the file is missing; the client then falls back to a
// built-in glyph.
//
// Route: GET /plugin-icon/{plugin_id}
func pluginIcon(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("plugin_id")
	if id == "" {
		http.NotFound(w, r)
		return
	}
	path, ok := engine.LuaPlugins.IconPath(id)
	if !ok {
		http.NotFound(w, r)
		return
	}

	// SVG is the supported format (crisp at any size, themable via
	// currentColor). Anything else is served with a best-effort type but the
	// client only renders SVG.
	switch strings.ToLower(filepath.Ext(path)) {
	case ".svg":
		w.Header().Set("Content-Type", "image/svg+xml")
	case ".png":
		w.Header().Set("Content-Type", "image/png")
	}
	// Kept, but checked every time (304 when unchanged): with a max-age the
	// dashboard went on showing the old icon after a plugin update, even on a
	// forced reload, which doesn't reach images asked for by the page's script.
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	http.ServeFile(w, r, path)
}
