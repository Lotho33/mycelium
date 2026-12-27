package api

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"mycelium/internal/core"
	"mycelium/internal/downloads"
	"mycelium/internal/logometa"
	"mycelium/internal/managers"
	"mycelium/internal/pileus"
)

// Destructive dashboard actions: they require the admin password again in
// the body, on top of the session cookie.

func requireAdminPassword(w http.ResponseWriter, r *http.Request) bool {
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Password == "" {
		http.Error(w, "password richiesta", http.StatusBadRequest)
		return false
	}
	if err := core.VerifyAdmin(body.Password, managers.Settings.MasterAdminHash()); err != nil {
		// Not 401/403: the dashboard treats those as "session gone" and
		// redirects to the login instead of showing this.
		http.Error(w, "password errata", http.StatusUnprocessableEntity)
		return false
	}
	return true
}

// wipeProfilesHandler deletes every Pileus profile with its watch history
// and per-profile plugin secrets; paired devices stay. Body:
// {"password": "…"}.
func wipeProfilesHandler(w http.ResponseWriter, r *http.Request) {
	if !requireAdminPassword(w, r) {
		return
	}

	// Every DELETE goes in one transaction, and the first error stops the wipe:
	// a half-done one must not answer success while "La mia lista" and the
	// per-profile secrets are still there. Nothing else is touched until it is
	// all committed.
	tx, err := managers.DB.Begin()
	if err != nil {
		http.Error(w, "db error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer tx.Rollback() // no-op once Commit succeeds

	profRes, err := tx.Exec(`DELETE FROM pileus_profiles`)
	if err != nil {
		http.Error(w, "db error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// Profile PIN trusts go with the profiles (one-off sessions live in memory).
	if _, err := tx.Exec(`DELETE FROM pileus_profile_trust`); err != nil {
		http.Error(w, "db error (profile trust): "+err.Error(), http.StatusInternalServerError)
		return
	}
	histRes, err := tx.Exec(`DELETE FROM watch_history`)
	if err != nil {
		http.Error(w, "db error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// "La mia lista" is per profile too.
	if _, err := tx.Exec(`DELETE FROM my_list`); err != nil {
		http.Error(w, "db error (my_list): "+err.Error(), http.StatusInternalServerError)
		return
	}
	// So do their playlists and the imports still going.
	for _, table := range []string{"playlists", "playlist_imports"} {
		if _, err := tx.Exec(`DELETE FROM ` + table); err != nil {
			http.Error(w, "db error ("+table+"): "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if _, err := tx.Exec(`DELETE FROM plugin_secrets`); err != nil {
		http.Error(w, "db error (plugin secrets): "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		http.Error(w, "db error (commit): "+err.Error(), http.StatusInternalServerError)
		return
	}
	// Stops an import under way, and drops what it wrote meanwhile.
	if err := pileus.DeleteAllPlaylists(); err != nil {
		log.Printf("[admin] wipe profiles: playlists: %v", err)
	}

	_ = os.RemoveAll(core.AppPath("data", "avatars"))
	pileus.ResetAllProfileAccess()
	downloads.M.DeleteProfileOwned()
	nProf, _ := profRes.RowsAffected()
	nHist, _ := histRes.RowsAffected()

	var nRedis int
	if managers.Redis != nil {
		nRedis, _ = managers.Redis.DelByPattern(r.Context(), "mycelium:plugin:*:user:*:secrets")
	}

	log.Printf("[admin] wipe profiles: %d profiles, %d history rows, %d per-profile redis keys", nProf, nHist, nRedis)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"ok":           true,
		"profiles":     nProf,
		"history_rows": nHist,
		"redis_keys":   nRedis,
	})
}

// wipePluginDataHandler flushes Redis and clears the WebP image cache and
// the plugins' on-disk caches; plugins stay installed and configured. Body:
// {"password": "…"}.
func wipePluginDataHandler(w http.ResponseWriter, r *http.Request) {
	if !requireAdminPassword(w, r) {
		return
	}

	var redisErr string
	if managers.Redis != nil {
		if err := managers.Redis.FlushDB(r.Context()); err != nil {
			redisErr = err.Error()
		}
	}

	imgN := clearDirContents(core.AppPath("data", "imgcache"))
	logometa.Forget()
	fileN := clearPluginCacheFiles()
	managers.Segments.Reset() // warm segments come from plugin streams too

	log.Printf("[admin] wipe plugin data: redis flush err=%q, %d webp files, %d plugin cache files", redisErr, imgN, fileN)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"ok":                 redisErr == "",
		"redis_error":        redisErr,
		"webp_files":         imgN,
		"plugin_cache_files": fileN,
	})
}

// clearDirContents deletes every regular file directly inside dir (the
// directory stays). Dotfiles are kept (placeholders like .gitkeep). A
// missing dir gives 0.
func clearDirContents(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if os.Remove(filepath.Join(dir, e.Name())) == nil {
			n++
		}
	}
	return n
}

// pluginCacheFiles lists a plugin directory's regenerated runtime files, by
// naming convention (*_cache.json, *_index.json): never source or
// configuration.
func pluginCacheFiles(dir string) []string {
	var out []string
	for _, pat := range []string{"*_cache.json", "*_index.json"} {
		m, _ := filepath.Glob(filepath.Join(dir, pat))
		out = append(out, m...)
	}
	return out
}

// clearPluginCacheFiles removes the regenerated cache files (pluginCacheFiles)
// from every plugins/<id>/ directory. Plugins repopulate them on the next sync.
func clearPluginCacheFiles() int {
	root := core.AppPath("plugins")
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		for _, f := range pluginCacheFiles(filepath.Join(root, e.Name())) {
			if os.Remove(f) == nil {
				n++
			}
		}
	}
	return n
}
