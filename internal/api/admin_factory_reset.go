package api

import (
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"

	"mycelium/internal/core"
	"mycelium/internal/downloads"
	"mycelium/internal/engine"
	"mycelium/internal/logometa"
	"mycelium/internal/managers"
	"mycelium/internal/pileus"
)

// factoryResetHandler deletes everything — profiles, paired devices, plugin
// data and caches, the plugins themselves and every setting, the admin
// password included — so the next visit starts the setup over.
// Irreversible. Body: {"password": "…"}.
func factoryResetHandler(w http.ResponseWriter, r *http.Request) {
	if !requireAdminPassword(w, r) {
		return
	}

	// Every DELETE goes in one transaction, and the first error stops the
	// reset: "irreversible and total" must not leave profiles, history or
	// invite codes behind while answering success. Nothing else — files,
	// Redis, settings — is touched until it is all committed.
	shareIDs := inviteShareIDs()  // before the rows go: they are the only copy
	deviceIDs := resetDeviceIDs() // before the rows go: their sessions are retired after the commit
	tx, err := managers.DB.Begin()
	if err != nil {
		http.Error(w, "db error (begin): "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer tx.Rollback() // no-op once Commit succeeds

	profRes, err := tx.Exec(`DELETE FROM pileus_profiles`)
	if err != nil {
		http.Error(w, "db error (profiles): "+err.Error(), http.StatusInternalServerError)
		return
	}
	// Profile PIN trusts go with the profiles (one-off sessions live in memory).
	if _, err := tx.Exec(`DELETE FROM pileus_profile_trust`); err != nil {
		http.Error(w, "db error (profile trust): "+err.Error(), http.StatusInternalServerError)
		return
	}
	histRes, err := tx.Exec(`DELETE FROM watch_history`)
	if err != nil {
		http.Error(w, "db error (watch_history): "+err.Error(), http.StatusInternalServerError)
		return
	}
	// "La mia lista" goes with the profiles and devices that own it.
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
	if _, err := tx.Exec(`DELETE FROM series_latest`); err != nil {
		http.Error(w, "db error (series_latest): "+err.Error(), http.StatusInternalServerError)
		return
	}
	// Invite codes stay valid until they expire: they go too.
	if _, err := tx.Exec(`DELETE FROM pileus_invites`); err != nil {
		http.Error(w, "db error (pileus_invites): "+err.Error(), http.StatusInternalServerError)
		return
	}
	devRes, err := tx.Exec(`DELETE FROM pileus_devices`)
	if err != nil {
		http.Error(w, "db error (devices): "+err.Error(), http.StatusInternalServerError)
		return
	}
	if _, err := tx.Exec(`DELETE FROM plugin_secrets`); err != nil {
		http.Error(w, "db error (plugin secrets): "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		http.Error(w, "db error (commit): "+err.Error(), http.StatusInternalServerError)
		return
	}
	// The devices are gone, so the playback sessions and signed /proxy URLs
	// they were handed must stop working now instead of at their signature's
	// expiry (ProxyURLTTL): ReleaseDevice retires the sessions and drops the
	// leases they hold.
	for _, id := range deviceIDs {
		managers.PlaybackLeases.ReleaseDevice(id)
	}

	// Stops an import under way, and drops what it wrote meanwhile.
	if err := pileus.DeleteAllPlaylists(); err != nil {
		log.Printf("[admin] factory reset: playlists: %v", err)
	}

	// The settings reset below wipes the api token that deletes the shares.
	if token := tsAPIToken(); token != "" {
		for _, id := range shareIDs {
			if err := tsDeleteShare(r.Context(), token, id); err != nil {
				log.Printf("[admin] factory reset: condivisione Tailscale %s non eliminata: %v", id, err)
			}
		}
	}
	if err := os.RemoveAll(core.AppPath("data", "avatars")); err != nil {
		log.Printf("[admin] factory reset: foto profili: %v", err)
	}
	pileus.ResetAllProfileAccess()
	pileus.ResetPairing()
	downloads.M.Reset()
	nProf, _ := profRes.RowsAffected()
	nHist, _ := histRes.RowsAffected()
	nDev, _ := devRes.RowsAffected()

	var redisErr string
	if managers.Redis != nil {
		if err := managers.Redis.FlushDB(r.Context()); err != nil {
			redisErr = err.Error()
		}
	}
	imgN := clearDirContents(core.AppPath("data", "imgcache"))
	logometa.Forget()
	managers.Segments.Reset()

	// Unload every running Lua plugin before touching its files on disk —
	// same order uninstallLuaPlugin uses for one plugin, just looped over
	// all of them (see internal/api/lua_admin_upload.go).
	metas := engine.LuaPlugins.GetMeta()
	for _, m := range metas {
		engine.LuaPlugins.UnloadPlugin(m.ID)
	}
	pluginN := clearDirContents(core.AppPath("plugins")) + clearPluginSubdirs()

	// Wiping the admin hash reopens POST /setup/save, which counts the tailnet
	// range as local (setupAllowedFrom): the node has to be off the tailnet by
	// then, or any peer it was shared with could claim the admin account.
	// Logout stops it and wipes data/tailscale, so the next start asks for a
	// new login. Best effort: a failure is logged, the reset goes on.
	remoteMu.Lock()
	node := remoteAcc
	remoteMu.Unlock()
	if node != nil {
		if err := node.Logout(r.Context()); err != nil {
			log.Printf("[admin] factory reset: logout dal tailnet: %v", err)
		}
	}

	if err := managers.Settings.ResetAll(); err != nil {
		http.Error(w, "settings reset error: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// The backups carry the very secrets this reset destroys — the admin hash,
	// the JWT secret, the plugin secrets — and the pre-import safety copies are
	// written unencrypted (so they can be reimported), so they go too. Nothing
	// else recreates the directory: export and stage MkdirAll it again.
	backupN := clearBackupsDir(core.AppPath("data", "backups"))

	// Clearing the admin hash already invalidated every session (the cookie
	// HMAC covers it, see admin_session.go); just drop this browser's cookie.
	http.SetCookie(w, &http.Cookie{
		Name:   adminSessionCookie,
		Value:  "",
		Path:   "/admin",
		MaxAge: -1,
	})

	log.Printf("[admin] FACTORY RESET: %d profiles, %d history rows, %d devices, %d plugins unloaded (%d dirs removed), %d webp files, %d backup files, redis flush err=%q",
		nProf, nHist, nDev, len(metas), pluginN, imgN, backupN, redisErr)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"ok":           redisErr == "",
		"redis_error":  redisErr,
		"profiles":     nProf,
		"history_rows": nHist,
		"devices":      nDev,
		"plugins":      len(metas),
		"plugin_dirs":  pluginN,
		"webp_files":   imgN,
		"backup_files": backupN,
	})
}

// clearBackupsDir removes data/backups — the exports the admin downloaded, the
// pre-import safety copies and the staged import — and returns how many files
// it deleted. Missing dir → 0, no error.
func clearBackupsDir(dir string) int {
	n := 0
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	if err := os.RemoveAll(dir); err != nil {
		log.Printf("[admin] factory reset: backup: %v", err)
	}
	return n
}

// inviteShareIDs: the share ids of the invites about to be deleted ("" for a
// link the admin pasted). Unreadable rows are left out: the reset goes on.
func inviteShareIDs() []string {
	rows, err := managers.DB.Query(`SELECT share_id FROM pileus_invites WHERE share_id <> ''`)
	if err != nil {
		log.Printf("[admin] factory reset: share id degli inviti: %v", err)
		return nil
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// resetDeviceIDs: the devices about to be deleted, so the reset can retire
// their playback sessions. Unreadable rows are left out: the reset goes on.
func resetDeviceIDs() []string {
	rows, err := managers.DB.Query(`SELECT device_id FROM pileus_devices`)
	if err != nil {
		log.Printf("[admin] factory reset: id dei dispositivi: %v", err)
		return nil
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// clearPluginSubdirs removes every entry directly inside plugins/ that
// clearDirContents left behind (it only deletes files, not directories) —
// each plugin lives in its own subdirectory. Missing dir → 0, no error.
func clearPluginSubdirs() int {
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
		if os.RemoveAll(filepath.Join(root, e.Name())) == nil {
			n++
		}
	}
	return n
}
