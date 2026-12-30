package pileus

import "testing"

// DeletePlaylistAdmin takes the playlist's row away but leaves the import job
// that made it pointing at that id: makePlaylist returns early whenever
// PlaylistID is not empty, so the playlist can never be built again and every
// choice on the job answers "playlist non trovata". deletePlaylistsForOwner and
// DeleteAllPlaylists forget the profile's jobs before deleting; the dashboard's
// delete of a single playlist did not.
func TestAuditDeletePlaylistAdminLeavesImportJobDangling(t *testing.T) {
	setupImports(t)
	if _, err := StartImport("anna", "yt", "", "", "", []ImportFile{{"Mia.csv", []byte(exportify)}}); err != nil {
		t.Fatal(err)
	}
	waitImports(t, func() bool { return imports.jobs[0].State == importDone })
	s := ListImports()[0]
	if s.PlaylistID == "" || idsOf(t, s.PlaylistID) != "alba,sere" {
		t.Fatalf("%+v", s)
	}
	if err := DeletePlaylistAdmin(s.PlaylistID); err != nil {
		t.Fatal(err)
	}
	// Reviewing the job must still work: the playlist is built again.
	if err := ChooseImport(s.ID, 3, "zlive"); err != nil {
		t.Fatalf("PROBLEM: after the dashboard deleted the playlist the job cannot be reviewed: %v", err)
	}
	now := ListImports()[0]
	if now.PlaylistID == "" || now.PlaylistID == s.PlaylistID {
		t.Fatalf("PROBLEM: the job still points at the playlist that is gone: %+v", now)
	}
	if got := idsOf(t, now.PlaylistID); got != "alba,sere,zlive" {
		t.Fatalf("playlist ricreata %q", got)
	}
}
