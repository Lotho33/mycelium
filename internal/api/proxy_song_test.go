package api

import (
	"bytes"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSong is a song as YouTube serves it (Opus in WebM): the EBML signature,
// then bytes that look like nothing. With lookalike, they contain by chance
// what an MPEG-TS packet boundary looks like, as about one song in a thousand.
func fakeSong(size int, lookalike bool) []byte {
	b := make([]byte, size)
	rand.New(rand.NewSource(1)).Read(b)
	copy(b, "\x1a\x45\xdf\xa3")
	if lookalike {
		for k := 0; k < 4; k++ {
			b[size/2+k*188] = 0x47
		}
	}
	return b
}

func TestProxySegment_SongArrivesWhole(t *testing.T) {
	setupRangeTest(t)
	song := fakeSong(400<<10, true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/webm")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(song))
	}))
	defer upstream.Close()
	resp := rangeGet(t, proxied(proxyServer(t), upstream.URL+"/videoplayback"), "")
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, song) {
		t.Fatalf("song altered: %d bytes of %d", len(got), len(song))
	}
	if ct := resp.Header.Get("Content-Type"); ct != "audio/webm" {
		t.Errorf("content-type %q", ct)
	}
	if resp.ContentLength != int64(len(song)) {
		t.Errorf("content-length %d: a cut would pass for the end of the song", resp.ContentLength)
	}
}

// The player hears the start while the rest is on its way, and a connection
// dropped by the CDN half way leaves no hole.
func TestProxySegment_SongStreamsAndResumes(t *testing.T) {
	setupRangeTest(t)
	song := fakeSong(400<<10, false)
	half := len(song) / 2
	heard := make(chan struct{})
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/webm")
		if calls.Add(1) > 1 {
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(song))
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(song)))
		w.Write(song[:half])
		w.(http.Flusher).Flush()
		select {
		case <-heard:
		case <-time.After(3 * time.Second):
			t.Error("the player got nothing until the whole song was in")
		}
		panic(http.ErrAbortHandler)
	}))
	defer upstream.Close()
	resp := rangeGet(t, proxied(proxyServer(t), upstream.URL+"/videoplayback"), "")
	defer resp.Body.Close()
	first := make([]byte, 64<<10)
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatal(err)
	}
	close(heard)
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(append(first, rest...), song) {
		t.Fatalf("song altered: %d bytes of %d", len(first)+len(rest), len(song))
	}
}
