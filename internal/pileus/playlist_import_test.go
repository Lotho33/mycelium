package pileus

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	_ "modernc.org/sqlite"

	"mycelium/internal/managers"
)

const exportify = "\ufeffTrack URI,Track Name,Album Name,Artist Name(s),Duration (ms)\r\n" +
	"spotify:1,Albachiara - Remastered 2019,Non siamo mica gli americani,Vasco Rossi,246000\r\n" +
	"spotify:2,\"Sere nere\",11 novembre,\"Tiziano Ferro;Altro\",240500\r\n" +
	"spotify:3,Introvabile,X,Nessuno,100000\r\n" +
	"spotify:4,Zombie,No Need to Argue,The Cranberries,306000\r\n"

func TestParseImportFile(t *testing.T) {
	lists, podcasts, err := parseImportFile("Le_mie_canzoni.csv", []byte(exportify))
	if err != nil || podcasts || len(lists) != 1 || lists[0].Name != "Le mie canzoni" {
		t.Fatalf("%+v %v %v", lists, podcasts, err)
	}
	if tr := lists[0].Tracks[1]; tr != (importTrack{Title: "Sere nere", Artist: "Tiziano Ferro;Altro", Album: "11 novembre", Seconds: 241}) {
		t.Fatalf("track %+v", tr)
	}
	// Semicolons, Italian headers, playlists told apart by a column.
	lists, _, err = parseImportFile("x.csv", []byte("Titolo;Artista;Durata;Playlist name\nUno;A;4:06;Rock\nDue;B;1:02:05;Pop\nTre;C;;Rock\n"))
	if err != nil || len(lists) != 2 || len(lists[0].Tracks) != 2 || lists[0].Tracks[0].Seconds != 246 || lists[1].Tracks[0].Seconds != 3725 {
		t.Fatalf("%+v %v", lists, err)
	}
	if _, _, err := parseImportFile("x.csv", []byte("a,b\n1,2\n")); err == nil {
		t.Fatal("a CSV of something else was taken")
	}

	var z bytes.Buffer
	w := zip.NewWriter(&z)
	for _, n := range []string{"spotify/Una.csv", "spotify/Due.csv", "leggimi.txt"} {
		f, _ := w.Create(n)
		f.Write([]byte(exportify))
	}
	w.Close()
	if lists, _, err = parseImportFile("spotify.zip", z.Bytes()); err != nil || len(lists) != 2 || lists[0].Name != "Una" {
		t.Fatalf("zip: %+v %v", lists, err)
	}

	lists, podcasts, err = parseImportFile("sub.opml", []byte(`<?xml version="1.0"?><opml version="1.0"><body>
		<outline text="feeds"><outline type="rss" text="Uno &amp; due" xmlUrl="https://a.it/f"/>
		<outline text="doppio" xmlUrl="https://a.it/f"/><outline text="file" xmlUrl="file:///etc/passwd"/></outline></body></opml>`))
	if err != nil || !podcasts || len(lists[0].Tracks) != 1 || lists[0].Tracks[0].Title != "Uno & due" {
		t.Fatalf("opml: %+v %v %v", lists, podcasts, err)
	}
}

func TestMatchScore(t *testing.T) {
	for _, c := range []struct {
		want          importTrack
		title, artist string
		secs          int
		sure          bool
	}{
		{importTrack{Title: "Albachiara - Remastered 2019", Artist: "Vasco Rossi", Seconds: 246}, "Albachiara", "Vasco Rossi", 245, true},
		{importTrack{Title: "Bad Guy (with Justin Bieber)", Artist: "Billie Eilish;Justin Bieber", Seconds: 194}, "bad guy", "Billie Eilish", 194, true},
		{importTrack{Title: "Perché no", Artist: "Lucio Battisti"}, "Perche' No", "Lucio Battisti", 0, true},
		{importTrack{Title: "September", Artist: "Earth, Wind & Fire", Seconds: 215}, "September", "Earth, Wind & Fire", 216, true},
		{importTrack{Title: "Nuvole Bianche", Artist: "Ludovico Einaudi", Seconds: 357}, "Nuvole Bianche (Live)", "Ludovico Einaudi", 357, false},
		{importTrack{Title: "Zombie", Artist: "The Cranberries", Seconds: 306}, "Zombie (Karaoke Version)", "Karaoke Star", 306, false},
		{importTrack{Title: "Zombie", Artist: "The Cranberries", Seconds: 306}, "Zombie", "Bad Wolves", 254, false},
		{importTrack{Title: "Hello", Artist: "Adele", Seconds: 295}, "Hello", "Adele", 900, false},
		{importTrack{Title: "One (Live)", Artist: "U2", Seconds: 280}, "One (Live)", "U2", 281, true},
		{importTrack{Title: "夜に駆ける", Artist: "YOASOBI", Seconds: 261}, "夜に駆ける", "YOASOBI", 261, true},
	} {
		if s, sure := matchScore(c.want, c.title, c.artist, c.secs); sure != c.sure {
			t.Errorf("%q ~ %q (%s): %.2f sure=%v", c.want.Title, c.title, c.artist, s, sure)
		}
	}
}

// fakePlugin answers searches from a table; everything else is unused.
type fakePlugin struct {
	PipelineProvider
	songs    []*gen.CatalogItem
	failures int
	block    chan struct{}
}

func song(id, title, artist, secs string) *gen.CatalogItem {
	return &gen.CatalogItem{Id: id, Title: title, MediaType: "music", PosterUrl: "http://c/" + id,
		Extra: map[string]string{"artist": artist, "duration": secs}}
}

func (f *fakePlugin) Search(ctx context.Context, q string, _ int, filters map[string]string) ([]*gen.CatalogItem, bool, error) {
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	if f.failures > 0 {
		f.failures--
		return nil, false, errors.New("rpc error: code = Internal desc = il sito non risponde")
	}
	var out []*gen.CatalogItem
	for _, s := range f.songs {
		t, _ := splitTitle(s.Title)
		if strings.Contains(normText(q), normText(t)) {
			out = append(out, s)
		}
	}
	return append(out, &gen.CatalogItem{Id: "dir", Title: q, IsDir: true}), false, nil
}

func (f *fakePlugin) Browse(_ context.Context, dir string, page int) (*gen.BrowseResponse, error) {
	if page == 1 {
		return &gen.BrowseResponse{Items: f.songs[:1], HasMore: true}, nil
	}
	return &gen.BrowseResponse{Items: f.songs[1:2]}, nil
}

func (f *fakePlugin) GetDetails(_ context.Context, id string) (*gen.DetailsResponse, error) {
	if strings.Contains(id, "rotto") {
		return nil, errors.New("404")
	}
	return &gen.DetailsResponse{Item: &gen.CatalogItem{Id: "show:" + id, Title: "Titolo", IsDir: true, MediaType: "podcast"}}, nil
}

func setupImports(t *testing.T) *fakePlugin {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(testPinSchema + managers.PlaylistsSchema + managers.MyListSchema +
		`INSERT INTO pileus_profiles(profile_id,device_id,name) VALUES('anna','tel','Anna'),('bruno','tel','Bruno');`); err != nil {
		t.Fatal(err)
	}
	old, oldBackend, oldPause, oldRetries := managers.DB, importBackend, importPause, importRetries
	managers.DB = managers.NewDBManager(db)
	f := &fakePlugin{songs: []*gen.CatalogItem{
		song("alba", "Albachiara", "Vasco Rossi", "246"),
		song("sere", "Sere nere", "Tiziano Ferro", "241"),
		song("zlive", "Zombie (Live)", "The Cranberries", "306"),
		song("zcover", "Zombie", "Bad Wolves", "254"),
	}}
	importBackend = func(string) (PipelineProvider, error) { return f, nil }
	importPause, importRetries = 0, []time.Duration{0}
	t.Cleanup(func() {
		forgetImports("")
		waitImports(t, func() bool { return !imports.working })
		managers.DB, importBackend, importPause, importRetries = old, oldBackend, oldPause, oldRetries
		db.Close()
	})
	return f
}

func waitImports(t *testing.T, ok func() bool) {
	t.Helper()
	for range 500 {
		imports.Lock()
		done := ok()
		imports.Unlock()
		if done {
			return
		}
		time.Sleep(4 * time.Millisecond)
	}
	t.Fatalf("timeout: %+v", ListImports())
}

func idsOf(t *testing.T, playlist string) string {
	t.Helper()
	cards, err := GetPlaylistAdmin(playlist)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range cards {
		ids = append(ids, c.ID)
	}
	return strings.Join(ids, ",")
}

func TestImportCSV_ReviewAndRestart(t *testing.T) {
	setupImports(t)
	n, err := StartImport("anna", "yt", "", "", "", []ImportFile{{"Mia.csv", []byte(exportify)}})
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
	waitImports(t, func() bool { return imports.jobs[0].State == importDone })
	s := ListImports()[0]
	if s.Found != 2 || s.Doubt != 1 || s.Missing != 1 || s.Done != 4 || s.PlaylistID == "" {
		t.Fatalf("%+v", s)
	}
	if got := idsOf(t, s.PlaylistID); got != "alba,sere" {
		t.Fatal(got)
	}
	// The user moves things in the app meanwhile: a chosen song follows the
	// one it came after.
	if _, err := changePlaylist("anna", s.PlaylistID, func(r *managers.PlaylistRow) error {
		items := playlistItems(*r)
		slices.Reverse(items)
		return setPlaylistItems(r, items)
	}); err != nil {
		t.Fatal(err)
	}
	if err := ChooseImport(s.ID, 3, "not-a-candidate"); err == nil {
		t.Fatal("took a song that wasn't offered")
	}
	if err := ChooseImport(s.ID, 3, "zlive"); err != nil {
		t.Fatal(err)
	}
	if got := idsOf(t, s.PlaylistID); got != "sere,zlive,alba" {
		t.Fatal(got)
	}
	if err := SearchImport(context.Background(), s.ID, 2, "albachiara"); err != nil {
		t.Fatal(err)
	}
	LoadPlaylistImports() // restart
	s, entries, err := GetImport(s.ID)
	if err != nil || s.State != importDone || s.Found != 3 || entries[2].Candidates[0].ID != "alba" {
		t.Fatalf("%+v %+v %v", s, entries, err)
	}
	if err := ChooseImport(s.ID, 2, ""); err != nil {
		t.Fatal(err)
	}
	if err := CloseImport(s.ID); err != nil || len(ListImports()) != 0 {
		t.Fatal(err)
	}
	if idsOf(t, s.PlaylistID) == "" {
		t.Fatal("closing the import took the playlist away")
	}
}

func TestImport_PausesOnErrorsAndResumes(t *testing.T) {
	f := setupImports(t)
	f.failures = 2 // the first try and its only retry
	if _, err := StartImport("anna", "yt", "", "", "Nome mio", []ImportFile{{"Mia.csv", []byte(exportify)}}); err != nil {
		t.Fatal(err)
	}
	waitImports(t, func() bool { return imports.jobs[0].State == importPaused })
	s := ListImports()[0]
	if s.Error != "il sito non risponde" || s.Done != 0 || s.PlaylistID != "" {
		t.Fatalf("%+v", s)
	}
	if err := ResumeImport(s.ID); err != nil {
		t.Fatal(err)
	}
	waitImports(t, func() bool { return imports.jobs[0].State == importDone })
	if l, _ := ListPlaylistsAdmin(); len(l) != 1 || l[0].Name != "Nome mio" || l[0].ProfileID != "anna" {
		t.Fatalf("%+v", l)
	}
}

func TestImport_ClosedWhileRunning(t *testing.T) {
	f := setupImports(t)
	f.block = make(chan struct{})
	if _, err := StartImport("anna", "yt", "", "", "", []ImportFile{{"Mia.csv", []byte(exportify)}}); err != nil {
		t.Fatal(err)
	}
	waitImports(t, func() bool { return imports.jobs[0].State == importRunning })
	if err := CloseImport(ListImports()[0].ID); err != nil {
		t.Fatal(err)
	}
	waitImports(t, func() bool { return !imports.working })
	if l, _ := ListPlaylistsAdmin(); len(l) != 0 {
		t.Fatalf("%+v", l)
	}
	if b, _ := managers.DB.ListPlaylistImports(); len(b) != 0 {
		t.Fatal("still stored")
	}
}

func TestImport_LinkAndPodcasts(t *testing.T) {
	setupImports(t)
	if _, err := StartImport("anna", "yt", "", "https://open.spotify.com/playlist/1", "", nil); err == nil {
		t.Fatal("a Spotify link was taken")
	}
	if _, err := StartImport("nessuno", "yt", "", "https://m/1", "", nil); err == nil {
		t.Fatal("unknown profile")
	}
	if _, err := StartImport("anna", "yt", "", "https://m/1", "", nil); err != nil {
		t.Fatal(err)
	}
	opml := []byte(`<opml><outline text="Buono" xmlUrl="https://a/f"/><outline text="Perso" xmlUrl="https://rotto/f"/></opml>`)
	if _, err := StartImport("anna", "yt", "pod", "", "", []ImportFile{{"p.opml", opml}}); err != nil {
		t.Fatal(err)
	}
	waitImports(t, func() bool { return !imports.working })
	l, _ := ListPlaylistsAdmin()
	if len(l) != 1 || l[0].Name != "Titolo" || idsOf(t, l[0].ID) != "alba,sere" {
		t.Fatalf("%+v", l)
	}
	if s := ListImports()[0]; s.Found != 1 || s.Missing != 1 || s.Kind != importKindPodcasts {
		t.Fatalf("%+v", s)
	}
	mine, _ := managers.DB.GetMyList("anna", "pod")
	if len(mine) != 1 || mine[0].MediaID != "show:https://a/f" || mine[0].Extra["is_dir"] != "1" {
		t.Fatalf("%+v", mine)
	}
}

func TestPlaylistRPC(t *testing.T) {
	setupImports(t)
	h := &MediaHandler{}
	as := func(p string) context.Context {
		return context.WithValue(context.WithValue(context.Background(), ctxKeyDeviceID{}, "tel"), ctxKeyProfileID{}, p)
	}
	p, err := h.SavePlaylist(as("anna"), &gen.SavePlaylistRequest{Playlist: &gen.Playlist{PluginId: "yt", Name: " Mia ",
		Items: []*gen.CatalogItem{song("a", "A", "x", "1"), song("a", "A", "x", "1")}}})
	if err != nil || p.Name != "Mia" || p.Count != 1 || p.CoverUrl != "http://c/a" {
		t.Fatal(p, err)
	}
	r, err := h.AddToPlaylist(as("anna"), &gen.AddToPlaylistRequest{Id: p.Id, Items: []*gen.CatalogItem{song("a", "A", "x", "1"), song("b", "B", "x", "1")}})
	if err != nil || r.Added != 1 {
		t.Fatal(r, err)
	}
	// A rename leaves the songs alone.
	if p, err = h.SavePlaylist(as("anna"), &gen.SavePlaylistRequest{Playlist: &gen.Playlist{Id: p.Id, Name: "Nuova"}}); err != nil || p.Count != 2 {
		t.Fatal(p, err)
	}
	// Another profile can't see, change or delete it.
	if _, err := h.GetPlaylist(as("bruno"), &gen.PlaylistRequest{Id: p.Id}); err == nil {
		t.Fatal("bruno reads anna's playlist")
	}
	if _, err := h.AddToPlaylist(as("bruno"), &gen.AddToPlaylistRequest{Id: p.Id, Items: []*gen.CatalogItem{song("c", "C", "x", "1")}}); err == nil {
		t.Fatal("bruno changes anna's playlist")
	}
	h.DeletePlaylist(as("bruno"), &gen.DeletePlaylistRequest{Id: p.Id})
	got, err := h.GetPlaylist(as("anna"), &gen.PlaylistRequest{Id: p.Id})
	if err != nil || len(got.Items) != 2 || got.Items[1].Extra["artist"] != "x" || got.Name != "Nuova" {
		t.Fatal(got, err)
	}
	if l, _ := h.GetPlaylists(as("anna"), &gen.PlaylistsRequest{PluginId: "altro"}); len(l.Playlists) != 0 {
		t.Fatal(l)
	}
	if _, err := h.DeletePlaylist(as("anna"), &gen.DeletePlaylistRequest{Id: p.Id}); err != nil {
		t.Fatal(err)
	}
	if l, _ := h.GetPlaylists(as("anna"), &gen.PlaylistsRequest{}); len(l.Playlists) != 0 {
		t.Fatal(l)
	}
}
