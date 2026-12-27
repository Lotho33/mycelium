package main

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

const playlistImportCap = 32 << 20

// TestPlaylistImportCapNotCutToOneMiB: the playlist import posts a whole CSV
// (or zip) in one multipart request, so the server-wide cap on that path must
// match the handler's own 32 MiB limit instead of the 1 MiB JSON default.
func TestPlaylistImportCapNotCutToOneMiB(t *testing.T) {
	if got := maxRequestBody("/admin/playlist-imports"); got != playlistImportCap {
		t.Errorf("maxRequestBody(/admin/playlist-imports) = %d, want %d", got, playlistImportCap)
	}
	// Other admin JSON routes stay at the default.
	if got := maxRequestBody("/admin/settings/save"); got != 1<<20 {
		t.Errorf("maxRequestBody(/admin/settings/save) = %d, want %d", got, 1<<20)
	}
}

// multipartBody builds a multipart form with one "file" part of size n.
func multipartBody(t *testing.T, n int) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField("profile_id", "p"); err != nil {
		t.Fatalf("WriteField: %v", err)
	}
	fw, err := w.CreateFormFile("file", "playlist.csv")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := io.Copy(fw, strings.NewReader(strings.Repeat("x", n))); err != nil {
		t.Fatalf("copy file part: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return &buf, w.FormDataContentType()
}

// importHandler mirrors internal/api.startImportAdmin: it caps the body at
// 32 MiB and parses the multipart form.
func importHandler(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, playlistImportCap)
	if err := r.ParseMultipartForm(playlistImportCap); err != nil {
		http.Error(w, "file non leggibili o oltre 32 MB", http.StatusBadRequest)
		return
	}
	defer r.MultipartForm.RemoveAll()
	for _, h := range r.MultipartForm.File["file"] {
		f, err := h.Open()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		b, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		io.WriteString(w, strconv.Itoa(len(b)))
	}
}

func postImport(t *testing.T, body *bytes.Buffer, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/playlist-imports", importHandler)
	h := bodyLimitMiddleware(mux)
	req := httptest.NewRequest(http.MethodPost, "/admin/playlist-imports", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// A realistic Exportify CSV (a few hundred songs, ~2 MiB) must reach the
// handler whole: the server-wide cap must not truncate it first.
func TestPlaylistImportReachesHandlerWhole(t *testing.T) {
	body, ct := multipartBody(t, 2<<20)
	rec := postImport(t, body, ct)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 — body sent %d bytes, detail %q", rec.Code, body.Len(), rec.Body.String())
	}
	if got := strings.TrimSpace(rec.Body.String()); got != "2097152" {
		t.Errorf("handler read %s bytes, want 2097152 (multipart payload truncated)", got)
	}
}

// The handler's own 32 MiB cap still rejects an oversized upload.
func TestPlaylistImportStillRejectsOver32MiB(t *testing.T) {
	body, ct := multipartBody(t, playlistImportCap+(1<<20))
	rec := postImport(t, body, ct)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 for an upload past 32 MiB", rec.Code)
	}
}
