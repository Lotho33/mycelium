package pileus

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"
)

// A zip of CSVs: "Export All" of Exportify.
func zipOfCSV(files ...[2]string) []byte {
	var z bytes.Buffer
	w := zip.NewWriter(&z)
	for _, f := range files {
		e, err := w.Create(f[0])
		if err != nil {
			panic(err)
		}
		if _, err := e.Write([]byte(f[1])); err != nil {
			panic(err)
		}
	}
	if err := w.Close(); err != nil {
		panic(err)
	}
	return z.Bytes()
}

const rottCSV = "Track URI,Track Name,Album Name,Artist Name(s),Duration (ms)\r\n" +
	"spotify:1,Una,X,Vasco Rossi,246000\r\n"

// Headers changed by hand, or another kind of CSV: the file is not a playlist.
const notPlaylistCSV = "Foo,Bar\r\n1,2\r\n"

// The same file alone is refused by name; inside the zip it used to vanish.
func TestZipCSVUnreadableIsNotDroppedInSilence(t *testing.T) {
	if _, _, err := parseImportFile("Rotta.csv", []byte(notPlaylistCSV)); err == nil {
		t.Fatal("a CSV that is not a playlist was taken alone")
	}
	lists, _, err := parseImportFile("spotify.zip", zipOfCSV(
		[2]string{"spotify/Una.csv", rottCSV},
		[2]string{"spotify/Rotta.csv", notPlaylistCSV},
	))
	if err == nil {
		t.Fatalf("Rotta.csv was dropped in silence: %d playlists %+v", len(lists), lists)
	}
	if !strings.Contains(err.Error(), "Rotta.csv") {
		t.Fatalf("the error does not name the file: %v", err)
	}
	if _, _, err := parseImportFile("spotify.zip", zipOfCSV(
		[2]string{"spotify/Rotta.csv", notPlaylistCSV},
	)); err == nil {
		t.Fatal("a zip of nothing but unreadable CSVs was taken")
	}
}

// An empty playlist is still skipped: it is in the archive and reads fine.
func TestZipCSVEmplyPlaylistStillSkipped(t *testing.T) {
	lists, _, err := parseImportFile("spotify.zip", zipOfCSV(
		[2]string{"spotify/Una.csv", rottCSV},
		[2]string{"spotify/Vuota.csv", "Track URI,Track Name,Album Name,Artist Name(s),Duration (ms)\r\n"},
	))
	if err != nil || len(lists) != 1 || lists[0].Name != "Una" {
		t.Fatalf("%+v %v", lists, err)
	}
}

func TestImportZipDoesNotQueueAroundAnUnreadableCSV(t *testing.T) {
	setupImports(t)
	n, err := StartImport("anna", "yt", "", "", "", []ImportFile{{"spotify.zip", zipOfCSV(
		[2]string{"spotify/Una.csv", rottCSV},
		[2]string{"spotify/Rotta.csv", notPlaylistCSV},
	)}})
	if err == nil || n != 0 {
		t.Fatalf("Rotta.csv was dropped in silence: %d queued, err=%v", n, err)
	}
	if !strings.Contains(err.Error(), "Rotta.csv") {
		t.Fatalf("the admin is not told which file: %v", err)
	}
}
