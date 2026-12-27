package pileus

// DeleteProfile takes the profile id from the client and deleteProfile builds
// a path from it (data/avatars/<id>.jpg). An id like "../../victim" must be
// refused — NotFound, like UpdateProfile / SetProfilePreferences already do —
// and must never reach os.Remove outside the avatars directory.

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// setupDeleteProfileTestDB: profiles "fam" (no PIN) and "me" plus the
// "La mia lista" table deleteProfile touches, on an in-memory database, with
// core.BasePath (and so core.AppPath) redirected to a temp dir — nothing here
// writes to the developer's data/.
func setupDeleteProfileTestDB(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(testPinSchema + managers.MyListSchema + managers.PlaylistsSchema + newEpWatchHistory); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		`INSERT INTO pileus_profiles(profile_id,device_id,name) VALUES('fam','tv','Famiglia'),('me','tv','Personale')`,
	); err != nil {
		t.Fatal(err)
	}
	prev := managers.DB
	managers.DB = managers.NewDBManager(db)
	clearPinCache()
	profileSessions.drop("", "")
	t.Cleanup(func() {
		db.Close()
		managers.DB = prev
		clearPinCache()
		profileSessions.drop("", "")
	})
	prevBase := core.BasePath
	core.BasePath = t.TempDir()
	t.Cleanup(func() { core.BasePath = prevBase })
}

// victimFile writes the file an escaping profile id would resolve to (the same
// path deleteProfile builds) and returns it.
func victimFile(t *testing.T, profileID string) string {
	t.Helper()
	p := core.AppPath("data", "avatars", profileID+".jpg")
	if filepath.Dir(p) == core.AppPath("data", "avatars") {
		t.Fatalf("test id %q stays inside data/avatars, the test proves nothing", profileID)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A paired device sends a traversal profile_id: the call must be refused and
// the file it points at must survive.
func TestDeleteProfile_TraversalIDKeepsForeignFile(t *testing.T) {
	setupDeleteProfileTestDB(t)
	h := testAuthHandler()
	const bad = "../../victim"
	victim := victimFile(t, bad)

	_, err := h.DeleteProfile(devCtx("phone"), &gen.DeleteProfileRequest{ProfileId: bad})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("DeleteProfile(%q) = %v, want NotFound", bad, err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("traversal profile id removed %s, outside data/avatars: %v", victim, err)
	}
}

// An unknown profile answers NotFound, as the contract in profileAccessible
// promises ("AuthService handlers answer NotFound") and as the sibling
// handlers do; today it is reported as deleted.
func TestDeleteProfile_UnknownProfileIsNotFound(t *testing.T) {
	setupDeleteProfileTestDB(t)
	h := testAuthHandler()

	_, err := h.DeleteProfile(devCtx("phone"), &gen.DeleteProfileRequest{ProfileId: "no-such-profile"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("DeleteProfile on an unknown profile = %v, want NotFound", err)
	}
	if !profileExists("fam") {
		t.Fatal("a rejected DeleteProfile touched another profile")
	}
}

// The same guard holds on the dashboard route, which reaches deleteProfile
// without going through the gRPC handler.
func TestDeleteProfile_TraversalIDKeepsForeignFileViaDeleteProfileAdmin(t *testing.T) {
	setupDeleteProfileTestDB(t)
	const bad = "../../victim"
	victim := victimFile(t, bad)

	if err := deleteProfile(bad); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("traversal profile id removed %s, outside data/avatars: %v", victim, err)
	}
}

// Control: a real profile still loses its own picture.
func TestDeleteProfile_RemovesItsOwnAvatar(t *testing.T) {
	setupDeleteProfileTestDB(t)
	h := testAuthHandler()
	avatar := core.AppPath("data", "avatars", "fam.jpg")
	if err := os.MkdirAll(filepath.Dir(avatar), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(avatar, []byte("jpeg"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := h.DeleteProfile(devCtx("phone"), &gen.DeleteProfileRequest{ProfileId: "fam"}); err != nil {
		t.Fatalf("DeleteProfile(fam): %v", err)
	}
	if _, err := os.Stat(avatar); !os.IsNotExist(err) {
		t.Fatalf("avatar of the deleted profile still there (err=%v)", err)
	}
	if profileExists("fam") {
		t.Fatal("profile row survived the delete")
	}
}
