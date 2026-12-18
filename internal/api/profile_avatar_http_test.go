package api

// Tests for profile_avatar.go: thumbnail cropping, avatar storage paths,
// the public picture route, and the admin upload/delete handlers. The DB is
// the in-memory SQLite from setupProfileAPITestDB (same pattern as the rest
// of the package's profile tests) and file storage is redirected to a temp
// dir via core.BasePath, so nothing touches Redis, the real database or the
// developer's data/.

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"

	_ "modernc.org/sqlite"
)

// redirectAvatarTestBase points core.BasePath (and so core.AppPath, which
// avatarPath is built from) at a per-test temp dir.
func redirectAvatarTestBase(t *testing.T) {
	t.Helper()
	prev := core.BasePath
	core.BasePath = t.TempDir()
	t.Cleanup(func() { core.BasePath = prev })
}

// withAdminSession installs the session signing key so adminAuthMiddleware
// accepts the cookie minted by createAdminSession.
func withAdminSession(t *testing.T) {
	t.Helper()
	SetAdminSessionKey([]byte("test-master-secret"))
	t.Cleanup(func() { SetAdminSessionKey(nil) })
}

// serveAvatarRequest routes the request through the real profile mux (so
// PathValue("id") is populated, as in production) and returns the recorder.
func serveAvatarRequest(t *testing.T, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	RegisterPileusProfileRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// multipartAvatarRequest builds an admin request with an optional multipart
// "image" part, carrying a valid session cookie. An empty field writes no
// parts at all.
func multipartAvatarRequest(t *testing.T, method, path, field, filename string, content []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if field != "" {
		part, err := mw.CreateFormFile(field, filename)
		if err != nil {
			t.Fatalf("multipart: %v", err)
		}
		if _, err := part.Write(content); err != nil {
			t.Fatalf("multipart write: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("multipart close: %v", err)
	}
	req := httptest.NewRequest(method, path, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: createAdminSession()})
	return req
}

func insertAvatarTestProfile(t *testing.T, id, name, avatarURL string) {
	t.Helper()
	if _, err := managers.DB.Exec(
		`INSERT INTO pileus_profiles (profile_id, device_id, name, avatar_url) VALUES (?, ?, ?, ?)`,
		id, "test-device", name, avatarURL); err != nil {
		t.Fatalf("insert test profile: %v", err)
	}
}

func profileAvatarURLInDB(t *testing.T, id string) string {
	t.Helper()
	var url string
	if err := managers.DB.QueryRow(
		`SELECT avatar_url FROM pileus_profiles WHERE profile_id = ?`, id).Scan(&url); err != nil {
		t.Fatalf("query avatar_url: %v", err)
	}
	return url
}

func jpegBytes(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 16, 16)), nil); err != nil {
		t.Fatalf("jpeg encode: %v", err)
	}
	return buf.Bytes()
}

// A wide picture is cropped to its centred square and scaled to size×size.
func TestSquareThumb_CentredCropAndOpaqueBackground(t *testing.T) {
	// 300×100 with an opaque blue square exactly in the centred crop
	// (x 100-199): the whole output must be that square, scaled up.
	src := image.NewRGBA(image.Rect(0, 0, 300, 100))
	for y := 0; y < 100; y++ {
		for x := 100; x < 200; x++ {
			src.Set(x, y, color.RGBA{0x10, 0x20, 0xf0, 0xff})
		}
	}
	out := squareThumb(src, 64)
	if b := out.Bounds(); b.Dx() != 64 || b.Dy() != 64 {
		t.Fatalf("bounds %v, want 64×64", b)
	}
	r, g, b, _ := out.At(32, 32).RGBA()
	if r > 0x3000 || g > 0x3000 || b < 0xd000 {
		t.Fatalf("centre pixel not the cropped square: r=%x g=%x b=%x", r, g, b)
	}

	// Vertical crop: 100×300 with an opaque red band in the middle third.
	src2 := image.NewRGBA(image.Rect(0, 0, 100, 300))
	for y := 100; y < 200; y++ {
		for x := 0; x < 100; x++ {
			src2.Set(x, y, color.RGBA{0xf0, 0x10, 0x10, 0xff})
		}
	}
	out2 := squareThumb(src2, 64)
	r, g, b, _ = out2.At(32, 32).RGBA()
	if r < 0xd000 || g > 0x3000 || b > 0x3000 {
		t.Fatalf("centre pixel not the cropped band: r=%x g=%x b=%x", r, g, b)
	}

	// A fully transparent source shows the opaque background fill (JPEG has
	// no alpha, so the thumbnail is pre-filled).
	out3 := squareThumb(image.NewRGBA(image.Rect(0, 0, 50, 50)), 64)
	r, g, b, a := out3.At(32, 32).RGBA()
	const tol = 0x100
	if r < 0x1f1f-tol || r > 0x1f1f+tol || g < 0x2424-tol || g > 0x2424+tol ||
		b < 0x3030-tol || b > 0x3030+tol || a != 0xffff {
		t.Fatalf("centre pixel not the background fill: r=%x g=%x b=%x a=%x", r, g, b, a)
	}
}

func TestAvatarPath_AndRemoveProfileAvatar(t *testing.T) {
	redirectAvatarTestBase(t)

	want := filepath.Join(core.BasePath, "data", "avatars", "prof1.jpg")
	if got := avatarPath("prof1"); got != want {
		t.Fatalf("avatarPath = %q, want %q", got, want)
	}

	if err := os.MkdirAll(filepath.Dir(want), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(want, []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	RemoveProfileAvatar("prof1")
	if _, err := os.Stat(want); !os.IsNotExist(err) {
		t.Fatalf("avatar file still present after RemoveProfileAvatar (err=%v)", err)
	}
	RemoveProfileAvatar("never-stored") // no file: must be a no-op, not a panic
}

func TestRemoveProfileAvatar_RefusesTraversalIDs(t *testing.T) {
	redirectAvatarTestBase(t)

	// Without the profileIDRe guard, avatarPath("evil/../victim") would
	// normalise to data/victim.jpg — outside the avatars directory. The
	// guard must reject the id before any path is built.
	bad := "evil/../victim"
	target := filepath.Join(core.BasePath, "data", "avatars", bad+".jpg")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	RemoveProfileAvatar(bad)
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("traversal id deleted a file outside the avatars dir: %v", err)
	}
}

func TestServeProfileAvatar_ServesStoredPicture(t *testing.T) {
	redirectAvatarTestBase(t)
	const id = "serveme0000000001"
	data := jpegBytes(t)
	dest := avatarPath(id)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, data, 0o644); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /profile-avatar/{id}", serveProfileAvatar)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/profile-avatar/"+id, nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("Content-Type = %q, want image/jpeg", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=604800" {
		t.Fatalf("Cache-Control = %q, want the long public cache", cc)
	}
	if !bytes.Equal(rec.Body.Bytes(), data) {
		t.Fatal("response body does not match the stored file")
	}
}

func TestServeProfileAvatar_NotFoundCases(t *testing.T) {
	redirectAvatarTestBase(t)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /profile-avatar/{id}", serveProfileAvatar)

	cases := map[string]string{
		"valid id, no stored file": "nosuchprofile000001",
		"id failing the regex":     "bad!id",
		"id longer than 64 chars":  strings.Repeat("a", 65),
	}
	for name, id := range cases {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/profile-avatar/"+id, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: expected 404, got %d", name, rec.Code)
		}
	}
}

func TestUploadProfileAvatar_StoresPictureAndUpdatesProfile(t *testing.T) {
	setupProfileAPITestDB(t)
	redirectAvatarTestBase(t)
	const id = "upload000000000001"
	insertAvatarTestProfile(t, id, "Luigi", "")

	// 600×400 picture: wider than tall, so the crop must keep the middle.
	withAdminSession(t)
	req := multipartAvatarRequest(t, http.MethodPost, "/admin/pileus/profiles/"+id+"/avatar",
		"image", "pic.png", solidPNG(t, color.NRGBA{0x30, 0x90, 0x30, 0xff}, 600, 400))
	rec := serveAvatarRequest(t, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		AvatarURL string `json:"avatar_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	prefix := core.ServerURLPrefix + "profile-avatar/" + id + "?v="
	if !strings.HasPrefix(out.AvatarURL, prefix) {
		t.Fatalf("avatar_url = %q, want prefix %q", out.AvatarURL, prefix)
	}
	v := strings.TrimPrefix(out.AvatarURL, prefix)
	if v == "" {
		t.Fatal("missing cache-busting version")
	}
	if _, err := strconv.ParseInt(v, 36, 64); err != nil {
		t.Fatalf("version %q is not base-36: %v", v, err)
	}

	// Stored file: a 256×256 JPEG at data/avatars/<id>.jpg, no leftover tmp.
	stored, err := os.ReadFile(avatarPath(id))
	if err != nil {
		t.Fatalf("stored avatar: %v", err)
	}
	img, err := jpeg.Decode(bytes.NewReader(stored))
	if err != nil {
		t.Fatalf("stored avatar is not a JPEG: %v", err)
	}
	if b := img.Bounds(); b.Dx() != avatarSize || b.Dy() != avatarSize {
		t.Fatalf("stored size %v, want %d×%d", b, avatarSize, avatarSize)
	}
	if _, err := os.Stat(avatarPath(id) + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp file left behind: %v", err)
	}

	// The profile row got the new URL and kept its name.
	if got := profileAvatarURLInDB(t, id); got != out.AvatarURL {
		t.Fatalf("db avatar_url = %q, want %q", got, out.AvatarURL)
	}
	var name string
	if err := managers.DB.QueryRow(
		`SELECT name FROM pileus_profiles WHERE profile_id = ?`, id).Scan(&name); err != nil {
		t.Fatalf("query name: %v", err)
	}
	if name != "Luigi" {
		t.Fatalf("profile name changed to %q", name)
	}
}

func TestUploadProfileAvatar_RejectsBadRequests(t *testing.T) {
	setupProfileAPITestDB(t)
	redirectAvatarTestBase(t)
	const id = "upload000000000002"
	insertAvatarTestProfile(t, id, "Mario", "")
	withAdminSession(t)

	t.Run("no image field", func(t *testing.T) {
		req := multipartAvatarRequest(t, http.MethodPost, "/admin/pileus/profiles/"+id+"/avatar", "", "", nil)
		rec := serveAvatarRequest(t, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "nessuna immagine ricevuta") {
			t.Fatalf("expected 400 missing-image, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("not an image", func(t *testing.T) {
		req := multipartAvatarRequest(t, http.MethodPost, "/admin/pileus/profiles/"+id+"/avatar",
			"image", "pic.png", []byte("definitely not an image"))
		rec := serveAvatarRequest(t, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "formato immagine non supportato") {
			t.Fatalf("expected 400 unsupported-format, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("unknown profile", func(t *testing.T) {
		req := multipartAvatarRequest(t, http.MethodPost, "/admin/pileus/profiles/nosuchprofile/avatar",
			"image", "pic.png", solidPNG(t, color.NRGBA{0xff, 0xff, 0xff, 0xff}, 8, 8))
		rec := serveAvatarRequest(t, req)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "profilo non trovato") {
			t.Fatalf("expected 404 unknown-profile, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("oversized upload", func(t *testing.T) {
		big := make([]byte, maxAvatarUpload+1)
		for i := range big {
			big[i] = byte('a' + i%26)
		}
		req := multipartAvatarRequest(t, http.MethodPost, "/admin/pileus/profiles/"+id+"/avatar",
			"image", "big.png", big)
		rec := serveAvatarRequest(t, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "immagine oltre 10 MB") {
			t.Fatalf("expected 400 too-large, got %d: %s", rec.Code, rec.Body.String())
		}
	})
}

func TestDeleteProfileAvatar_ClearsStoredPicture(t *testing.T) {
	setupProfileAPITestDB(t)
	redirectAvatarTestBase(t)
	const id = "delete000000000001"
	insertAvatarTestProfile(t, id, "Peach", "mycelium:/profile-avatar/old?v=1")
	dest := avatarPath(id)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, jpegBytes(t), 0o644); err != nil {
		t.Fatal(err)
	}
	withAdminSession(t)

	req := multipartAvatarRequest(t, http.MethodDelete, "/admin/pileus/profiles/"+id+"/avatar", "", "", nil)
	rec := serveAvatarRequest(t, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || !out.OK {
		t.Fatalf("expected {\"ok\":true}, got %s", rec.Body.String())
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("stored picture not removed: %v", err)
	}
	if got := profileAvatarURLInDB(t, id); got != "" {
		t.Fatalf("avatar_url = %q, want empty", got)
	}
}

func TestDeleteProfileAvatar_UnknownProfile(t *testing.T) {
	setupProfileAPITestDB(t)
	redirectAvatarTestBase(t)
	withAdminSession(t)

	req := multipartAvatarRequest(t, http.MethodDelete, "/admin/pileus/profiles/nosuchprofile/avatar", "", "", nil)
	rec := serveAvatarRequest(t, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}
