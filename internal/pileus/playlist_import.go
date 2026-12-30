package pileus

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"

	"mycelium/internal/managers"
)

// Imports of playlists (CSV of other services, a link the plugin can open)
// and of podcast subscriptions (OPML), started from the dashboard. One worker
// takes the jobs in turn, one song at a time with a pause between them: the
// sites behind the plugins block an address that asks too quickly.

const (
	importQueued  = "queued"
	importRunning = "running"
	importPaused  = "paused" // a restart or repeated errors: resumed by hand
	importDone    = "done"

	entryWaiting = ""
	entryFound   = "found"
	entryDoubt   = "doubt"
	entryMissing = "missing"
	entrySkipped = "skipped"

	importKindSongs    = "songs"
	importKindLink     = "link"
	importKindPodcasts = "podcasts"

	importMaxJobs   = 100
	importMaxTracks = playlistMaxItems
	importMaxPages  = 40
)

// Vars for tests.
var (
	importPause   = 1500 * time.Millisecond
	importRetries = []time.Duration{5 * time.Second, 20 * time.Second, time.Minute}
	importBackend = lookupBackend
)

// ImportCard is a song the plugin found.
type ImportCard struct {
	ID        string            `json:"id"`
	Title     string            `json:"title"`
	PosterURL string            `json:"poster_url,omitempty"`
	MediaType string            `json:"media_type,omitempty"`
	Extra     map[string]string `json:"extra,omitempty"`
}

func cardOf(i *gen.CatalogItem) ImportCard {
	return ImportCard{ID: i.Id, Title: i.Title, PosterURL: i.PosterUrl, MediaType: i.MediaType, Extra: i.Extra}
}

func (c ImportCard) item() *gen.CatalogItem {
	return &gen.CatalogItem{Id: c.ID, Title: c.Title, PosterUrl: c.PosterURL, MediaType: c.MediaType, Extra: c.Extra}
}

// ImportEntry is one song wanted and what came of it.
type ImportEntry struct {
	importTrack
	State string      `json:"state,omitempty"`
	Card  *ImportCard `json:"card,omitempty"`
	// Doubtful or missing: what to choose from, best first.
	Candidates []ImportCard `json:"candidates,omitempty"`
}

type importJob struct {
	ID         string        `json:"id"`
	ProfileID  string        `json:"profile_id"`
	PluginID   string        `json:"plugin_id"`
	Kind       string        `json:"kind"`
	Name       string        `json:"name"`
	Link       string        `json:"link,omitempty"`
	State      string        `json:"state"`
	Error      string        `json:"error,omitempty"`
	CreatedAt  int64         `json:"created_at"`
	PlaylistID string        `json:"playlist_id,omitempty"`
	Entries    []ImportEntry `json:"entries"`

	cancel context.CancelFunc
}

// ImportSummary is a job in the dashboard's list.
type ImportSummary struct {
	ID         string `json:"id"`
	ProfileID  string `json:"profile_id"`
	PluginID   string `json:"plugin_id"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	State      string `json:"state"`
	Error      string `json:"error,omitempty"`
	PlaylistID string `json:"playlist_id,omitempty"`
	Total      int    `json:"total"`
	Done       int    `json:"done"`
	Found      int    `json:"found"`
	Doubt      int    `json:"doubt"`
	Missing    int    `json:"missing"`
}

var imports struct {
	sync.Mutex
	jobs    []*importJob // oldest first
	working bool
}

func (j *importJob) summary() ImportSummary {
	s := ImportSummary{ID: j.ID, ProfileID: j.ProfileID, PluginID: j.PluginID, Kind: j.Kind,
		Name: j.Name, State: j.State, Error: j.Error, PlaylistID: j.PlaylistID, Total: len(j.Entries)}
	for _, e := range j.Entries {
		if e.State != entryWaiting {
			s.Done++
		}
		switch e.State {
		case entryFound:
			s.Found++
		case entryDoubt:
			s.Doubt++
		case entryMissing:
			s.Missing++
		}
	}
	return s
}

// save stores j; imports must be locked.
func (j *importJob) save() {
	b, err := json.Marshal(j)
	if err == nil {
		err = managers.DB.PutPlaylistImport(j.ID, j.CreatedAt, b)
	}
	if err != nil {
		log.Printf("[pileus/import] %s: %v", j.ID, err)
	}
}

// LoadPlaylistImports brings back the imports of before a restart. Those
// still going wait to be resumed from the dashboard.
func LoadPlaylistImports() {
	blobs, err := managers.DB.ListPlaylistImports()
	if err != nil {
		log.Printf("[pileus/import] load: %v", err)
		return
	}
	imports.Lock()
	defer imports.Unlock()
	imports.jobs = nil
	for _, b := range blobs {
		j := &importJob{}
		if json.Unmarshal(b, j) != nil || j.ID == "" {
			continue
		}
		if j.State == importQueued || j.State == importRunning {
			j.State, j.Error = importPaused, "Interrotta dal riavvio del server."
			j.save()
		}
		imports.jobs = append(imports.jobs, j)
	}
}

func ListImports() []ImportSummary {
	imports.Lock()
	defer imports.Unlock()
	out := make([]ImportSummary, 0, len(imports.jobs))
	for _, j := range slices.Backward(imports.jobs) {
		out = append(out, j.summary())
	}
	return out
}

var ErrNoImport = errors.New("importazione non trovata")

// findImport: imports must be locked.
func findImport(id string) (*importJob, error) {
	for _, j := range imports.jobs {
		if j.ID == id {
			return j, nil
		}
	}
	return nil, ErrNoImport
}

// GetImport returns a job's summary and a copy of its entries.
func GetImport(id string) (ImportSummary, []ImportEntry, error) {
	imports.Lock()
	defer imports.Unlock()
	j, err := findImport(id)
	if err != nil {
		return ImportSummary{}, nil, err
	}
	return j.summary(), slices.Clone(j.Entries), nil
}

// ImportFile is one uploaded file.
type ImportFile struct {
	Name string
	Data []byte
}

// StartImport queues what is in files, or the playlist at link, for a
// profile. songPlugin/podcastPlugin: where to look for each kind; the one
// that isn't needed may be empty. Returns how many playlists were queued.
func StartImport(profileID, songPlugin, podcastPlugin, link, name string, files []ImportFile) (int, error) {
	if !profileExists(profileID) {
		return 0, errors.New("profilo non trovato")
	}
	name = strings.TrimSpace(name)
	var jobs []*importJob
	add := func(kind, pluginID, listName string, tracks []importTrack) error {
		if pluginID == "" {
			if kind == importKindPodcasts {
				return errors.New("per importare i podcast serve un plugin di podcast attivo")
			}
			return errors.New("serve un plugin musicale attivo")
		}
		if len(tracks) > importMaxTracks {
			return fmt.Errorf("«%s» ha più di %d brani", listName, importMaxTracks)
		}
		j := &importJob{ID: newID(), ProfileID: profileID, PluginID: pluginID, Kind: kind,
			Name: listName, State: importQueued, CreatedAt: time.Now().Unix()}
		for _, t := range tracks {
			j.Entries = append(j.Entries, ImportEntry{importTrack: t})
		}
		jobs = append(jobs, j)
		return nil
	}
	if link = strings.TrimSpace(link); link != "" {
		if !isWebURL(link) {
			return 0, errors.New("il link deve iniziare con https://")
		}
		if strings.Contains(link, "spotify.com/") {
			return 0, errors.New("i link di Spotify non si possono leggere: esporta la playlist in CSV con Exportify e carica il file")
		}
		if err := add(importKindLink, songPlugin, name, nil); err != nil {
			return 0, err
		}
		jobs[0].Link = link
	}
	// Podcast of the files not read yet are already in the list by the time
	// the worker gets to them: they count against the cap too.
	pending := 0
	for _, f := range files {
		lists, podcasts, err := parseImportFile(f.Name, f.Data)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", f.Name, err)
		}
		if podcasts {
			have, err := managers.DB.GetMyList(profileID, "")
			if err != nil {
				return 0, err
			}
			if len(have)+pending+len(lists[0].Tracks) > managers.MyListMax {
				return 0, fmt.Errorf("%s: troppi podcast, la lista del profilo tiene al massimo %d titoli", f.Name, managers.MyListMax)
			}
			if err := add(importKindPodcasts, podcastPlugin, lists[0].Name, lists[0].Tracks); err != nil {
				return 0, err
			}
			pending += len(lists[0].Tracks)
			continue
		}
		for _, l := range lists {
			if name != "" && len(files) == 1 && len(lists) == 1 {
				l.Name = name
			}
			if err := add(importKindSongs, songPlugin, cmp.Or(l.Name, "Playlist importata"), l.Tracks); err != nil {
				return 0, err
			}
		}
	}
	if len(jobs) == 0 {
		return 0, errors.New("scegli un file o incolla un link")
	}
	imports.Lock()
	defer imports.Unlock()
	if len(imports.jobs)+len(jobs) > importMaxJobs {
		return 0, fmt.Errorf("troppe importazioni in elenco (al massimo %d): chiudi quelle finite", importMaxJobs)
	}
	for _, j := range jobs {
		imports.jobs = append(imports.jobs, j)
		j.save()
	}
	startImportWorker()
	return len(jobs), nil
}

func ResumeImport(id string) error {
	imports.Lock()
	defer imports.Unlock()
	j, err := findImport(id)
	if err != nil {
		return err
	}
	if j.State == importPaused {
		j.State, j.Error = importQueued, ""
		j.save()
		startImportWorker()
	}
	return nil
}

// CloseImport stops a job, if it's going, and drops it from the list. The
// playlist it made stays.
func CloseImport(id string) error {
	imports.Lock()
	defer imports.Unlock()
	if _, err := findImport(id); err != nil {
		return err
	}
	dropImports(func(j *importJob) bool { return j.ID == id })
	return nil
}

// forgetImports drops a profile's jobs ("" = all).
func forgetImports(profileID string) {
	imports.Lock()
	defer imports.Unlock()
	dropImports(func(j *importJob) bool { return profileID == "" || j.ProfileID == profileID })
}

// forgetPlaylistImports clears the playlist link from the jobs that made it:
// its row is gone, and while PlaylistID is not empty makePlaylist builds
// nothing and every choice on the job asks for a playlist that does not exist.
// The caller must hold neither lock: a choice takes imports then playlistMu.
func forgetPlaylistImports(playlistID string) {
	imports.Lock()
	defer imports.Unlock()
	for _, j := range imports.jobs {
		if j.PlaylistID == playlistID {
			j.PlaylistID = ""
			j.save()
		}
	}
}

func dropImports(match func(*importJob) bool) {
	imports.jobs = slices.DeleteFunc(imports.jobs, func(j *importJob) bool {
		if !match(j) {
			return false
		}
		if j.cancel != nil {
			j.cancel()
		}
		if err := managers.DB.DeletePlaylistImport(j.ID); err != nil {
			log.Printf("[pileus/import] delete %s: %v", j.ID, err)
		}
		return true
	})
}

// ── worker ───────────────────────────────────────────────────────────────────

// startImportWorker: imports must be locked.
func startImportWorker() {
	if !imports.working {
		imports.working = true
		go importWorker()
	}
}

func importWorker() {
	for {
		imports.Lock()
		i := slices.IndexFunc(imports.jobs, func(j *importJob) bool { return j.State == importQueued })
		if i < 0 {
			imports.working = false
			imports.Unlock()
			return
		}
		j := imports.jobs[i]
		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKeyProfileID{}, j.ProfileID))
		j.State, j.cancel = importRunning, cancel
		imports.Unlock()

		err := runImport(ctx, j)

		imports.Lock()
		stopped := ctx.Err() != nil // closed from the dashboard: it is gone already
		j.cancel = nil
		cancel()
		if !stopped {
			if err != nil {
				j.State, j.Error = importPaused, readableImportErr(err)
				log.Printf("[pileus/import] %s (%s): %v", j.Name, j.PluginID, err)
			} else {
				j.State, j.Error = importDone, ""
			}
			j.save()
		}
		imports.Unlock()
	}
}

func readableImportErr(err error) string {
	s := strings.TrimSpace(err.Error())
	if i := strings.LastIndex(s, "desc = "); i >= 0 {
		s = s[i+len("desc = "):]
	}
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return s
}

// persistently runs f again, waiting longer each time, while it fails.
func persistently(ctx context.Context, f func(context.Context) error) error {
	for try := 0; ; try++ {
		call, cancel := context.WithTimeout(ctx, 90*time.Second)
		err := f(call)
		cancel()
		if err == nil || ctx.Err() != nil || try == len(importRetries) {
			return err
		}
		if !sleepCtx(ctx, importRetries[try]) {
			return ctx.Err()
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func runImport(ctx context.Context, j *importJob) error {
	b, err := importBackend(j.PluginID)
	if err != nil {
		return errors.New("il plugin non è attivo")
	}
	if j.Kind == importKindLink {
		return importFromLink(ctx, b, j)
	}
	saved := 0
	for i := range j.Entries {
		imports.Lock()
		e := j.Entries[i]
		imports.Unlock()
		if e.State != entryWaiting {
			continue
		}
		var got ImportEntry
		if j.Kind == importKindPodcasts {
			got, err = followPodcast(ctx, b, j, e)
			// A feed that's gone is that podcast's problem, not a block.
		} else {
			err = persistently(ctx, func(c context.Context) (err error) {
				got, err = findSong(c, b, e)
				return err
			})
		}
		if err != nil {
			return err
		}
		imports.Lock()
		if ctx.Err() == nil {
			// Chosen or skipped by hand while it was being looked for.
			if j.Entries[i].State == entryWaiting {
				j.Entries[i] = got
			}
			if saved++; saved%20 == 0 {
				j.save()
			}
		}
		imports.Unlock()
		if i < len(j.Entries)-1 && !sleepCtx(ctx, importPause) {
			return ctx.Err()
		}
	}
	if j.Kind == importKindPodcasts || ctx.Err() != nil {
		return ctx.Err()
	}
	imports.Lock()
	defer imports.Unlock()
	if ctx.Err() != nil { // closed, or its profile deleted, just now
		return ctx.Err()
	}
	return j.makePlaylist()
}

// makePlaylist creates the playlist from what was found; none found, none
// made. imports must be locked.
func (j *importJob) makePlaylist() error {
	if j.PlaylistID != "" {
		return nil
	}
	var items []*gen.CatalogItem
	for _, e := range j.Entries {
		if e.State == entryFound && e.Card != nil {
			items = append(items, e.Card.item())
		}
	}
	if len(items) == 0 {
		return nil
	}
	row, err := createPlaylist(j.ProfileID, j.PluginID, j.Name, items)
	if err != nil {
		return err
	}
	j.PlaylistID = row.ID
	return nil
}

func searchSongs(ctx context.Context, b PipelineProvider, query string) ([]*gen.CatalogItem, error) {
	// kind: a plugin that knows it leaves out albums and artists, and asks
	// its site for less.
	items, _, err := b.Search(ctx, query, 1, map[string]string{"kind": "song"})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(items, func(i *gen.CatalogItem) bool { return i.IsDir || i.Id == "" }), nil
}

func findSong(ctx context.Context, b PipelineProvider, e ImportEntry) (ImportEntry, error) {
	title, _ := splitTitle(e.Title)
	artist := e.Artist
	if a := splitArtists(artist); len(a) > 0 && strings.ContainsAny(artist, ";,") {
		artist = a[0] // "Tizio, Caio, Sempronio" finds less than "Tizio"
	}
	items, err := searchSongs(ctx, b, strings.TrimSpace(artist+" "+title))
	if err != nil {
		return e, err
	}
	rank(&e, items)
	if e.State == entryMissing && artist != "" {
		if !sleepCtx(ctx, importPause) {
			return e, ctx.Err()
		}
		more, err := searchSongs(ctx, b, title)
		if err != nil {
			return e, err
		}
		rank(&e, append(items, more...))
	}
	return e, nil
}

func seconds(i *gen.CatalogItem) int {
	n, _ := strconv.ParseFloat(i.Extra["duration"], 64)
	return int(n)
}

// rank decides e from what was found.
func rank(e *ImportEntry, items []*gen.CatalogItem) {
	type scored struct {
		card  ImportCard
		score float64
		sure  bool
	}
	var all []scored
	seen := map[string]bool{}
	for _, i := range items {
		if seen[i.Id] {
			continue
		}
		seen[i.Id] = true
		s, sure := matchScore(e.importTrack, i.Title, i.Extra["artist"], seconds(i))
		all = append(all, scored{cardOf(i), s, sure})
	}
	// Stable: equal scores keep the plugin's own order.
	slices.SortStableFunc(all, func(a, b scored) int { return cmp.Compare(b.score, a.score) })
	e.Card, e.Candidates = nil, nil
	if len(all) > 0 && all[0].sure {
		e.State, e.Card = entryFound, &all[0].card
		return
	}
	e.State = entryMissing
	if len(all) > 0 && all[0].score >= matchPossible {
		e.State = entryDoubt
	}
	for _, s := range all[:min(len(all), 5)] {
		e.Candidates = append(e.Candidates, s.card)
	}
}

func importFromLink(ctx context.Context, b PipelineProvider, j *importJob) error {
	if j.Name == "" {
		name := "Playlist importata"
		call, cancel := context.WithTimeout(ctx, 60*time.Second)
		if d, err := b.GetDetails(call, j.Link); err == nil && d.GetItem().GetTitle() != "" {
			name = d.Item.Title
		}
		cancel()
		imports.Lock()
		j.Name = name
		imports.Unlock()
	}
	var found []ImportEntry
	for page := 1; page <= importMaxPages; page++ {
		var resp *gen.BrowseResponse
		if err := persistently(ctx, func(c context.Context) (err error) {
			resp, err = b.Browse(c, j.Link, page)
			return err
		}); err != nil {
			return err
		}
		for _, i := range resp.Items {
			if i.IsDir || i.Id == "" || len(found) >= importMaxTracks {
				continue
			}
			c := cardOf(i)
			found = append(found, ImportEntry{State: entryFound, Card: &c, importTrack: importTrack{
				Title: i.Title, Artist: i.Extra["artist"], Album: i.Extra["album"], Seconds: seconds(i)}})
		}
		if len(found) >= importMaxTracks { // full: the pages left would add nothing
			break
		}
		if !resp.HasMore || len(resp.Items) == 0 {
			break
		}
		if !sleepCtx(ctx, importPause) {
			return ctx.Err()
		}
	}
	if len(found) == 0 {
		return errors.New("nessun brano a quel link: la playlist deve essere pubblica o visibile a chi ha il link")
	}
	imports.Lock()
	defer imports.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	j.Entries = found
	return j.makePlaylist()
}

// followPodcast saves a show as the app does when its "Segui" is tapped. The
// plugin is given the feed's address as an id.
func followPodcast(ctx context.Context, b PipelineProvider, j *importJob, e ImportEntry) (ImportEntry, error) {
	call, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	d, err := b.GetDetails(call, e.Feed)
	if ctx.Err() != nil {
		return e, ctx.Err()
	}
	if err != nil || d.GetItem().GetId() == "" {
		e.State = entryMissing
		return e, nil
	}
	c := cardOf(d.Item)
	c.Title = cmp.Or(c.Title, e.Title)
	extra := map[string]string{"is_dir": "1"}
	for _, k := range []string{"plot", "author"} {
		if v := c.Extra[k]; v != "" {
			extra[k] = v
		}
	}
	c.Extra = extra
	if err := managers.DB.AddToMyList(j.ProfileID, managers.MyListEntry{PluginID: j.PluginID,
		MediaID: c.ID, Title: c.Title, PosterURL: c.PosterURL, MediaType: "podcast", Extra: extra}); err != nil {
		return e, err
	}
	e.State, e.Card = entryFound, &c
	return e, nil
}

// ── review ───────────────────────────────────────────────────────────────────

// ChooseImport settles entry n: mediaID is one of its candidates, "" leaves
// the song out. With the playlist already made, the song goes in its place.
func ChooseImport(id string, n int, mediaID string) error {
	imports.Lock()
	defer imports.Unlock()
	j, err := findImport(id)
	if err != nil {
		return err
	}
	if n < 0 || n >= len(j.Entries) || j.Kind != importKindSongs {
		return errors.New("brano non trovato")
	}
	e := &j.Entries[n]
	if mediaID == "" {
		e.State = entrySkipped
		j.save()
		return nil
	}
	at := slices.IndexFunc(e.Candidates, func(c ImportCard) bool { return c.ID == mediaID })
	if at < 0 {
		return errors.New("brano non trovato")
	}
	card := e.Candidates[at]
	if j.PlaylistID != "" {
		_, err := changePlaylist("", j.PlaylistID, func(r *managers.PlaylistRow) error {
			items := playlistItems(*r)
			return setPlaylistItems(r, slices.Insert(items, j.placeOf(n, items), card.item()))
		})
		if err != nil {
			return errors.New(readableImportErr(err))
		}
	}
	e.State, e.Card, e.Candidates = entryFound, &card, nil
	if j.State == importDone {
		if err := j.makePlaylist(); err != nil { // the first song found at all
			return errors.New(readableImportErr(err))
		}
	}
	j.save()
	return nil
}

// placeOf: after the nearest song that comes before entry n in the source and
// is still in the playlist, wherever the user moved it.
func (j *importJob) placeOf(n int, items []*gen.CatalogItem) int {
	at := make(map[string]int, len(items))
	for i, it := range items {
		at[it.Id] = i
	}
	for i := n - 1; i >= 0; i-- {
		if e := j.Entries[i]; e.State == entryFound && e.Card != nil {
			if p, ok := at[e.Card.ID]; ok {
				return p + 1
			}
		}
	}
	return 0
}

// SearchImport looks entry n up again with the user's words.
func SearchImport(ctx context.Context, id string, n int, query string) error {
	imports.Lock()
	j, err := findImport(id)
	if err == nil && (n < 0 || n >= len(j.Entries) || j.Kind != importKindSongs) {
		err = errors.New("brano non trovato")
	}
	imports.Unlock()
	if err != nil {
		return err
	}
	if query = strings.TrimSpace(query); query == "" {
		return errors.New("scrivi cosa cercare")
	}
	b, err := importBackend(j.PluginID)
	if err != nil {
		return errors.New("il plugin non è attivo")
	}
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, ctxKeyProfileID{}, j.ProfileID), 60*time.Second)
	defer cancel()
	items, err := searchSongs(ctx, b, query)
	if err != nil {
		return errors.New("la ricerca non è riuscita, riprova")
	}
	imports.Lock()
	defer imports.Unlock()
	// Closed from the dashboard while it was being looked for: gone, and its
	// row deleted with it, so saving j would put it back.
	if j, err = findImport(id); err != nil {
		return err
	}
	e := &j.Entries[n]
	if e.State == entryFound {
		return nil
	}
	e.Candidates = nil
	for _, i := range items[:min(len(items), 8)] {
		e.Candidates = append(e.Candidates, cardOf(i))
	}
	e.State = entryDoubt
	if len(e.Candidates) == 0 {
		e.State = entryMissing
	}
	j.save()
	return nil
}

// ── playlists from the dashboard ─────────────────────────────────────────────

type AdminPlaylist struct {
	ID        string `json:"id"`
	ProfileID string `json:"profile_id"`
	PluginID  string `json:"plugin_id"`
	Name      string `json:"name"`
	CoverURL  string `json:"cover_url"`
	Count     int32  `json:"count"`
	UpdatedAt int64  `json:"updated_at"`
}

func ListPlaylistsAdmin() ([]AdminPlaylist, error) {
	rows, err := managers.DB.ListPlaylists("", "")
	out := make([]AdminPlaylist, 0, len(rows))
	for _, r := range rows {
		out = append(out, AdminPlaylist{r.ID, r.OwnerID, r.PluginID, r.Name, r.CoverURL, r.Count, r.UpdatedAt})
	}
	return out, err
}

func GetPlaylistAdmin(id string) ([]ImportCard, error) {
	row, err := loadPlaylist("", id)
	if err != nil {
		return nil, errors.New(readableImportErr(err))
	}
	out := []ImportCard{}
	for _, i := range playlistItems(row) {
		out = append(out, cardOf(i))
	}
	return out, nil
}

func RenamePlaylistAdmin(id, name string) error {
	_, err := changePlaylist("", id, func(r *managers.PlaylistRow) (err error) {
		r.Name, err = playlistName(name)
		return err
	})
	if err != nil {
		return errors.New(readableImportErr(err))
	}
	return nil
}

func RemoveFromPlaylistAdmin(id, mediaID string) error {
	_, err := changePlaylist("", id, func(r *managers.PlaylistRow) error {
		return setPlaylistItems(r, slices.DeleteFunc(playlistItems(*r), func(i *gen.CatalogItem) bool { return i.Id == mediaID }))
	})
	if err != nil {
		return errors.New(readableImportErr(err))
	}
	return nil
}

// Under playlistMu as well: an edit in flight would store the row back after
// the delete, since PutPlaylist is an upsert (see DeletePlaylist).
func DeletePlaylistAdmin(id string) error {
	playlistMu.Lock()
	err := managers.DB.DeletePlaylist(id)
	playlistMu.Unlock()
	if err != nil {
		return err
	}
	// The jobs that made it, as deletePlaylistsForOwner does for a profile's:
	// let go of the playlist, so they can build it again from what they found.
	// Outside playlistMu: a choice holds imports and then takes it.
	forgetPlaylistImports(id)
	return nil
}
