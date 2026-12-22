package api

import (
	"encoding/json"
	"log"
	"net/http"

	"mycelium/internal/engine"
)

// ─── task runner ──────────────────────────────────────────────────────────────

func runLuaTask(w http.ResponseWriter, r *http.Request) {
	pluginID := r.PathValue("plugin_id")
	task := r.PathValue("task")

	// Take a bgTaskSem slot without waiting: busy answers at once with an
	// error instead of the task running beside heavy scheduled ones.
	if !engine.TryAcquireBgTaskSem() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"ok":false,"message":"un altro task è già in corso, riprova tra poco"}`))
		return
	}
	// Also the per-plugin lock, so a manual run never overlaps a scheduled run
	// of the same plugin.
	releaseTaskLock, gotLock := engine.LuaPlugins.TryAcquirePluginTaskLock(pluginID)
	if !gotLock {
		engine.ReleaseBgTaskSem()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"ok":false,"message":"un task di questo plugin è già in corso, riprova tra poco"}`))
		return
	}

	go func() {
		defer engine.ReleaseBgTaskSem()
		defer releaseTaskLock()
		// Runs in its own goroutine: recover so a panic can't crash the process.
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[lua] manual task %s/%s: PANIC recuperato: %v", pluginID, task, r)
			}
		}()
		_, err := engine.LuaPlugins.CallEntrypoint(pluginID, task, nil, "")
		engine.LuaPlugins.RecordTaskResult(pluginID, err == nil)
		if err != nil {
			log.Printf("[lua] manual task %s/%s: %v", pluginID, task, err)
		} else {
			log.Printf("[lua] manual task %s/%s: OK", pluginID, task)
			engine.MarkTaskRan(pluginID, task)
		}
	}()
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"ok":true,"message":"task started in background"}`))
}

// ─── lifecycle (start / stop / restart) ──────────────────────────────────────

// setLuaPluginState drives a plugin's operational lifecycle from the dashboard.
// Body: {"action": "start" | "stop" | "restart"}.
//   - start   : allowed only when no required setting is unset
//   - stop    : always allowed
//   - restart : reloads manifest + scripts from disk; only on a running plugin
func setLuaPluginState(w http.ResponseWriter, r *http.Request) {
	pluginID := r.PathValue("plugin_id")
	if !engine.LuaPlugins.Has(pluginID) {
		http.Error(w, "plugin non trovato", http.StatusNotFound)
		return
	}
	var body struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "JSON non valido", http.StatusBadRequest)
		return
	}

	switch body.Action {
	case "start":
		if missing := engine.LuaPlugins.MissingRequiredSettings(pluginID); len(missing) > 0 {
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok": false, "message": "configurazione incompleta", "missing_required": missing,
			})
			return
		}
		engine.LuaPlugins.SetRunEnabled(pluginID, true)
		// Run the due tasks now instead of at the next restart (RunDueTasksNow).
		engine.LuaPlugins.RunDueTasksNow(pluginID)
	case "stop":
		engine.LuaPlugins.SetRunEnabled(pluginID, false)
	case "restart":
		if !engine.LuaPlugins.IsOperational(pluginID) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok": false, "message": "riavvio possibile solo su un plugin attivo",
			})
			return
		}
		// Same lock as an install: this reloads manifest and scripts from disk,
		// so it must not run beside an install merging into the same directory.
		pluginUploadMu.Lock()
		defer pluginUploadMu.Unlock()
		dir, err := findLuaPluginDir(pluginID)
		if err != nil {
			http.Error(w, "directory plugin non trovata", http.StatusNotFound)
			return
		}
		// LoadPlugin swaps the old plugin out only once the new one loads, so a
		// reload that fails leaves the plugin registered: unloading first would
		// deregister an intact plugins/<id> that the Has() guard above then
		// refuses to restart.
		if err := engine.LuaPlugins.LoadPlugin(dir); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"ok": false, "message": "reload fallito: " + err.Error(),
			})
			return
		}
	default:
		http.Error(w, "azione non valida (start|stop|restart)", http.StatusBadRequest)
		return
	}

	log.Printf("[lua] plugin %s: %s → %s", pluginID, body.Action, engine.LuaPlugins.RunStateOf(pluginID))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "run_state": engine.LuaPlugins.RunStateOf(pluginID),
	})
}
