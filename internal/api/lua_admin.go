// Admin endpoints for Lua plugins: lua_admin.go (route table),
// lua_admin_tasks.go (manual task runs, start/stop/restart),
// lua_admin_settings.go (settings), lua_admin_upload.go (ZIP
// install/uninstall), lua_admin_logs.go (logs, SSE),
// lua_admin_files.go (file editor), lua_admin_memory.go (memory profile),
// lua_admin_sources.go (install from an address, automatic updates),
// lua_admin_helpers.go (helpers).
package api

import "net/http"

// RegisterLuaAdminRoutes registers admin endpoints for Lua plugin management.
func RegisterLuaAdminRoutes(mux *http.ServeMux) {
	auth := adminAuthMiddleware
	mux.HandleFunc("POST /admin/lua-plugins/settings/{plugin_id}", auth(saveLuaPluginSettings))
	mux.HandleFunc("POST /admin/lua-plugins/run-task/{plugin_id}/{task}", auth(runLuaTask))
	mux.HandleFunc("POST /admin/lua-plugins/state/{plugin_id}", auth(setLuaPluginState))
	mux.HandleFunc("POST /admin/lua-plugins/upload", auth(uploadLuaPlugin))
	mux.HandleFunc("DELETE /admin/lua-plugins/uninstall", auth(uninstallLuaPlugin))
	// Same rate-limit as the other password-gated destructive actions
	// (admin_wipe.go) — a stolen admin session cookie without the real
	// password shouldn't get unlimited guesses here either.
	mux.HandleFunc("POST /admin/lua-plugins/wipe-data/{plugin_id}", rateLimitMiddleware(wipeLimiter, auth(wipePluginDataFor)))
	mux.HandleFunc("GET /admin/lua-plugins/logs", auth(getLuaPluginLogs))
	mux.HandleFunc("GET /admin/lua-plugins/logs/stream", auth(getLuaPluginLogsSSE))
	mux.HandleFunc("GET /admin/lua-plugins/memory", auth(getLuaPluginMemory))
	mux.HandleFunc("GET /admin/lua-plugins/files/{plugin_id}", auth(listLuaPluginFiles))
	mux.HandleFunc("GET /admin/lua-plugins/file/{plugin_id}", auth(getLuaPluginFile))
	mux.HandleFunc("PUT /admin/lua-plugins/file/{plugin_id}", auth(putLuaPluginFile))
	// Installs from an address and updates from it (lua_admin_sources.go).
	mux.HandleFunc("POST /admin/lua-plugins/install-url", auth(installPluginFromURL))
	mux.HandleFunc("GET /admin/lua-plugins/sources", auth(listPluginSources))
	mux.HandleFunc("POST /admin/lua-plugins/sources/check", auth(checkAllPluginSources))
	mux.HandleFunc("POST /admin/lua-plugins/sources/{plugin_id}", auth(setPluginSource))
	mux.HandleFunc("DELETE /admin/lua-plugins/sources/{plugin_id}", auth(deletePluginSource))
	mux.HandleFunc("POST /admin/lua-plugins/sources/{plugin_id}/check", auth(checkPluginSourceNow))
	startPluginAutoUpdate()
}
