package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"mycelium/internal/pileus"
)

// RegisterPlaylistRoutes wires the dashboard's Playlist page: the profiles'
// playlists and the imports from other services.
func RegisterPlaylistRoutes(mux *http.ServeMux) {
	auth := adminAuthMiddleware
	mux.HandleFunc("GET /admin/playlists", auth(listPlaylistsAdmin))
	mux.HandleFunc("GET /admin/playlists/{id}", auth(getPlaylistAdmin))
	mux.HandleFunc("POST /admin/playlists/{id}", auth(changePlaylistAdmin))
	mux.HandleFunc("DELETE /admin/playlists/{id}", auth(deletePlaylistAdmin))
	mux.HandleFunc("POST /admin/playlist-imports", auth(startImportAdmin))
	mux.HandleFunc("GET /admin/playlist-imports/{id}", auth(getImportAdmin))
	mux.HandleFunc("DELETE /admin/playlist-imports/{id}", auth(closeImportAdmin))
	mux.HandleFunc("POST /admin/playlist-imports/{id}/resume", auth(resumeImportAdmin))
	mux.HandleFunc("POST /admin/playlist-imports/{id}/entries/{n}", auth(reviewImportAdmin))
}

// ImportMaxUpload caps an uploaded playlist import; cmd/server mirrors it in
// maxRequestBody so the request is not cut before this limit applies.
const ImportMaxUpload = 32 << 20

// playlistReply answers {ok:true}, or the error in Italian as {detail}.
func playlistReply(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, pileus.ErrNoImport):
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": err.Error()})
	case err != nil:
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

func listPlaylistsAdmin(w http.ResponseWriter, r *http.Request) {
	lists, err := pileus.ListPlaylistsAdmin()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"playlists": lists, "imports": pileus.ListImports()})
}

func getPlaylistAdmin(w http.ResponseWriter, r *http.Request) {
	items, err := pileus.GetPlaylistAdmin(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// changePlaylistAdmin: {"name":"…"} renames, {"remove":"<media id>"} takes a
// song out.
func changePlaylistAdmin(w http.ResponseWriter, r *http.Request) {
	var body struct{ Name, Remove string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid JSON body"})
		return
	}
	if body.Remove != "" {
		playlistReply(w, pileus.RemoveFromPlaylistAdmin(r.PathValue("id"), body.Remove))
		return
	}
	playlistReply(w, pileus.RenamePlaylistAdmin(r.PathValue("id"), body.Name))
}

func deletePlaylistAdmin(w http.ResponseWriter, r *http.Request) {
	playlistReply(w, pileus.DeletePlaylistAdmin(r.PathValue("id")))
}

// startImportAdmin takes a multipart form: profile_id, music_plugin,
// podcast_plugin, name, link and any number of "file".
func startImportAdmin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, ImportMaxUpload)
	if err := r.ParseMultipartForm(ImportMaxUpload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "file non leggibili o oltre 32 MB"})
		return
	}
	defer r.MultipartForm.RemoveAll()
	var files []pileus.ImportFile
	for _, h := range r.MultipartForm.File["file"] {
		f, err := h.Open()
		if err != nil {
			playlistReply(w, err)
			return
		}
		b, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			playlistReply(w, err)
			return
		}
		files = append(files, pileus.ImportFile{Name: h.Filename, Data: b})
	}
	n, err := pileus.StartImport(r.FormValue("profile_id"), r.FormValue("music_plugin"),
		r.FormValue("podcast_plugin"), r.FormValue("link"), r.FormValue("name"), files)
	if err != nil {
		playlistReply(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "queued": n})
}

func getImportAdmin(w http.ResponseWriter, r *http.Request) {
	sum, entries, err := pileus.GetImport(r.PathValue("id"))
	if err != nil {
		playlistReply(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"import": sum, "entries": entries})
}

func closeImportAdmin(w http.ResponseWriter, r *http.Request) {
	playlistReply(w, pileus.CloseImport(r.PathValue("id")))
}

func resumeImportAdmin(w http.ResponseWriter, r *http.Request) {
	playlistReply(w, pileus.ResumeImport(r.PathValue("id")))
}

// reviewImportAdmin settles one song: {"choose":"<media id>"},
// {"skip":true} or {"search":"words"}.
func reviewImportAdmin(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	n, err := strconv.Atoi(r.PathValue("n"))
	var body struct {
		Choose, Search string
		Skip           bool
	}
	if err != nil || json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid request"})
		return
	}
	switch {
	case body.Search != "":
		err = pileus.SearchImport(r.Context(), id, n, body.Search)
	case body.Choose != "" || body.Skip:
		err = pileus.ChooseImport(id, n, body.Choose)
	default:
		err = errors.New("scegli un brano")
	}
	playlistReply(w, err)
}
