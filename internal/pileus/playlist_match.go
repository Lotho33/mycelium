package pileus

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Reading what other services export, and telling whether a song found by a
// plugin is the one asked for.

// importTrack is one line of a source playlist. Feed: a podcast's (OPML).
type importTrack struct {
	Title   string `json:"title"`
	Artist  string `json:"artist,omitempty"`
	Album   string `json:"album,omitempty"`
	Seconds int    `json:"seconds,omitempty"`
	Feed    string `json:"feed,omitempty"`
}

type importList struct {
	Name   string
	Tracks []importTrack
}

// csvColumns: the headers used by Exportify, TuneMyMusic, Soundiiz and
// similar, compared without case, spaces or symbols.
var csvColumns = map[string][]string{
	"title":    {"trackname", "title", "track", "song", "songname", "name", "titolo", "brano", "nomebrano"},
	"artist":   {"artistnames", "artistname", "artist", "artists", "artista", "artisti", "nomeartista"},
	"album":    {"albumname", "album", "nomealbum"},
	"ms":       {"durationms", "trackdurationms", "tracklengthms"},
	"duration": {"duration", "length", "time", "durata"},
	"list":     {"playlistname", "playlist", "nomeplaylist"},
}

func headerKey(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

var errNotPlaylist = errors.New("il file non contiene una colonna con i titoli dei brani: serve un CSV esportato, per esempio, con Exportify")

// A file that reads but holds no song: the only reason to skip one in a zip.
var errNoTracks = errors.New("nel file non ci sono brani")

// parsePlaylistCSV reads one CSV: one playlist, or more when it has a column
// with their names. name is used for the lines that have none.
func parsePlaylistCSV(name string, data []byte) ([]importList, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	first, _, _ := bytes.Cut(data, []byte("\n"))
	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	for _, sep := range []rune{';', '\t'} {
		if bytes.Count(first, []byte(string(sep))) > bytes.Count(first, []byte(string(r.Comma))) {
			r.Comma = sep
		}
	}
	head, err := r.Read()
	if err != nil {
		return nil, errNotPlaylist
	}
	col := map[string]int{}
	for field, names := range csvColumns {
		for _, n := range names {
			for i, h := range head {
				if _, ok := col[field]; !ok && headerKey(h) == n {
					col[field] = i
				}
			}
		}
	}
	if _, ok := col["title"]; !ok {
		return nil, errNotPlaylist
	}
	var out []importList
	at := map[string]int{}
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errors.New("CSV non leggibile: " + err.Error())
		}
		get := func(f string) string {
			if i, ok := col[f]; ok && i < len(rec) {
				return strings.TrimSpace(rec[i])
			}
			return ""
		}
		t := importTrack{Title: get("title"), Artist: get("artist"), Album: get("album")}
		if t.Title == "" {
			continue
		}
		if ms, err := strconv.ParseFloat(get("ms"), 64); err == nil {
			t.Seconds = int(ms/1000 + .5)
		} else {
			t.Seconds = clockSeconds(get("duration"))
		}
		list := get("list")
		if list == "" {
			list = name
		}
		i, ok := at[list]
		if !ok {
			i = len(out)
			at[list] = i
			out = append(out, importList{Name: list})
		}
		out[i].Tracks = append(out[i].Tracks, t)
	}
	if len(out) == 0 {
		return nil, errNoTracks
	}
	return out, nil
}

// clockSeconds reads "4:06", "1:02:05" or plain seconds; 0 if it's neither.
func clockSeconds(s string) int {
	total := 0
	for _, p := range strings.Split(s, ":") {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 0 {
			return 0
		}
		total = total*60 + n
	}
	if total > 24*3600 { // milliseconds with no hint in the header
		total /= 1000
	}
	return total
}

func listNameOf(file string) string {
	base := path.Base(strings.ReplaceAll(file, "\\", "/"))
	base = strings.TrimSuffix(base, path.Ext(base))
	return strings.TrimSpace(strings.ReplaceAll(base, "_", " "))
}

const (
	importMaxFile  = 20 << 20
	importMaxFiles = 300
)

// parseImportFile reads an uploaded file: CSV, a zip of them (Exportify's
// "Export All") or OPML. podcasts tells which kind came out.
func parseImportFile(name string, data []byte) (lists []importList, podcasts bool, err error) {
	if bytes.HasPrefix(data, []byte("PK\x03\x04")) {
		z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, false, errors.New("archivio zip non leggibile")
		}
		left := int64(importMaxFile)
		for n, f := range z.File {
			if n >= importMaxFiles {
				break
			}
			if !strings.EqualFold(path.Ext(f.Name), ".csv") || strings.Contains(f.Name, "__MACOSX") {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return nil, false, errors.New("archivio zip non leggibile")
			}
			b, err := io.ReadAll(io.LimitReader(rc, left+1))
			rc.Close()
			if err != nil {
				return nil, false, errors.New("archivio zip non leggibile")
			}
			if left -= int64(len(b)); left < 0 {
				return nil, false, errors.New("archivio troppo grande")
			}
			l, err := parsePlaylistCSV(listNameOf(f.Name), b)
			if err != nil {
				if errors.Is(err, errNoTracks) { // an empty playlist: skipped
					continue
				}
				// Not silently: the other playlists would be taken and none
				// would say this one is missing.
				return nil, false, fmt.Errorf("%s: %w", f.Name, err)
			}
			lists = append(lists, l...)
		}
		if len(lists) == 0 {
			return nil, false, errors.New("nell'archivio non ci sono playlist in CSV")
		}
		return lists, false, nil
	}
	head := bytes.ToLower(data[:min(len(data), 2048)])
	if bytes.Contains(head, []byte("<opml")) {
		l, err := parseOPML(data)
		return []importList{l}, true, err
	}
	lists, err = parsePlaylistCSV(listNameOf(name), data)
	return lists, false, err
}

func parseOPML(data []byte) (importList, error) {
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Strict = false
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	out := importList{Name: "Podcast"}
	seen := map[string]bool{}
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return out, errors.New("file OPML non leggibile")
		}
		el, ok := tok.(xml.StartElement)
		if !ok || !strings.EqualFold(el.Name.Local, "outline") {
			continue
		}
		var t importTrack
		for _, a := range el.Attr {
			switch strings.ToLower(a.Name.Local) {
			case "xmlurl":
				t.Feed = strings.TrimSpace(a.Value)
			case "title":
				t.Title = a.Value
			case "text":
				if t.Title == "" {
					t.Title = a.Value
				}
			}
		}
		if !isWebURL(t.Feed) || seen[t.Feed] {
			continue
		}
		seen[t.Feed] = true
		if t.Title == "" {
			t.Title = t.Feed
		}
		out.Tracks = append(out.Tracks, t)
	}
	if len(out.Tracks) == 0 {
		return out, errors.New("nel file OPML non ci sono podcast")
	}
	return out, nil
}

func isWebURL(s string) bool {
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

// ── same song? ───────────────────────────────────────────────────────────────

func normText(s string) string {
	var b strings.Builder
	space := false
	for _, r := range norm.NFKD.String(s) {
		switch {
		case unicode.Is(unicode.Mn, r) || r == '\'' || r == '’':
			continue
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(unicode.ToLower(r))
		default:
			space = true
		}
	}
	return b.String()
}

var (
	bracketRe = regexp.MustCompile(`[\(\[][^\)\]]*[\)\]]`)
	// " - 2011 Remaster", " - Radio Edit": how Spotify writes versions.
	dashRe = regexp.MustCompile(`\s+[-–]\s+(.+)$`)
	featRe = regexp.MustCompile(`(?i)\s+(feat\.?|ft\.?|featuring|con la partecipazione di)\s.*$`)
	// What says nothing about which recording it is.
	noiseRe = regexp.MustCompile(`\b(feat|ft|featuring|with|remaster|remastered|rimasterizzat[oa]|deluxe|bonus|album version|single version|original|mono|stereo|explicit|official|video|audio|lyrics?|visualizer|prod|from|soundtrack|edit|version|versione|anniversary|\d{4})\b`)
	// What makes it another recording.
	versionRe = regexp.MustCompile(`\b(live|dal vivo|unplugged|remix|rmx|acoustic|acustic[ao]|instrumental|strumentale|karaoke|cover|tribute|sped up|slowed|nightcore|8d|demo|orchestral|reprise)\b`)
	artistSep = regexp.MustCompile(`(?i)\s*[;,&/+]\s*|\s+(?:feat\.?|ft\.?|featuring|e|and|x|vs\.?|con)\s+`)
)

// splitTitle separates the title proper from the words that name another
// recording of it.
func splitTitle(s string) (string, map[string]bool) {
	versions := map[string]bool{}
	note := func(part string) bool {
		n := normText(part)
		found := versionRe.FindAllString(n, -1)
		for _, v := range found {
			versions[v] = true
		}
		return len(found) > 0 || noiseRe.MatchString(n)
	}
	out := bracketRe.ReplaceAllStringFunc(s, func(m string) string {
		if note(m) {
			return " "
		}
		return m
	})
	if m := dashRe.FindStringSubmatchIndex(out); m != nil && note(out[m[2]:m[3]]) {
		out = out[:m[0]]
	}
	out = strings.TrimSpace(featRe.ReplaceAllString(out, ""))
	if normText(out) == "" {
		out = s
	}
	// A version written bare at the end, "Song Live": how plugins usually write
	// it, with no brackets and no dash. note() only records it in versions.
	if w := strings.Fields(out); len(w) > 0 {
		note(w[len(w)-1])
	}
	return out, versions
}

func splitArtists(s string) []string {
	var out []string
	for _, a := range artistSep.Split(s, -1) {
		if a = normText(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// alike: 0…1, shared pairs of letters (Dice).
func alike(a, b string) float64 {
	if a == b {
		return 1
	}
	ra, rb := []rune(strings.ReplaceAll(a, " ", "")), []rune(strings.ReplaceAll(b, " ", ""))
	if string(ra) == string(rb) {
		return 1
	}
	if len(ra) < 2 || len(rb) < 2 {
		return 0
	}
	pairs := map[[2]rune]int{}
	for i := 0; i+1 < len(ra); i++ {
		pairs[[2]rune{ra[i], ra[i+1]}]++
	}
	same := 0
	for i := 0; i+1 < len(rb); i++ {
		if p := [2]rune{rb[i], rb[i+1]}; pairs[p] > 0 {
			pairs[p]--
			same++
		}
	}
	return 2 * float64(same) / float64(len(ra)+len(rb)-2)
}

const (
	matchSure     = .82
	matchPossible = .5
)

// matchScore says how much a found song looks like the one wanted. sure:
// enough to put it in the playlist without asking.
func matchScore(want importTrack, title, artist string, seconds int) (score float64, sure bool) {
	wt, wv := splitTitle(want.Title)
	ft, fv := splitTitle(title)
	t := alike(normText(wt), normText(ft))
	a := .6
	if want.Artist != "" {
		a = 0
		found := " " + strings.Join(splitArtists(artist), " ") + " "
		for _, w := range splitArtists(want.Artist) {
			if strings.Contains(found, " "+w+" ") {
				a = 1
				break
			}
			for _, f := range splitArtists(artist) {
				a = max(a, alike(w, f))
			}
		}
		// "Earth, Wind & Fire" split in pieces, or a band written otherwise.
		a = max(a, alike(normText(want.Artist), normText(artist)))
	}
	d := .5
	if want.Seconds > 0 && seconds > 0 {
		switch gap := max(want.Seconds-seconds, seconds-want.Seconds); {
		case gap <= 3:
			d = 1
		case gap <= 8:
			d = .7
		case gap <= 20:
			d = .3
		case gap <= 45:
			d = 0
		default:
			d = -1.5
		}
	}
	score = .55*t + .35*a + .1*d
	if len(wv) != len(fv) {
		score -= .25
	} else {
		for v := range wv {
			if !fv[v] {
				score -= .25
				break
			}
		}
	}
	return score, score >= matchSure && t >= .75 && a >= .7
}
