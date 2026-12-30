package downloads

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"strconv"
)

// What a downloaded audio file is, told from its own bytes: neither the URL
// (googlevideo has no extension) nor the Content-Type (podcast hosts send
// anything) can be trusted.

// containerTypes maps every container a finished file can have (its file
// extension too) to the Content-Type it is served with.
var containerTypes = map[string]string{
	containerMKV: "video/x-matroska",
	"webm":       "audio/webm",
	"mka":        "audio/x-matroska",
	"m4a":        "audio/mp4",
	"mp4":        "video/mp4", // a video podcast
	"mp3":        "audio/mpeg",
	"aac":        "audio/aac",
	"ogg":        "audio/ogg",
	"flac":       "audio/flac",
	"wav":        "audio/wav",
}

const containerMKV = "mkv" // what ffmpeg makes of an HLS source

// Containers lists the possible file extensions (for the file routes).
func Containers() []string {
	out := make([]string, 0, len(containerTypes))
	for c := range containerTypes {
		out = append(out, c)
	}
	return out
}

// audioInfo is what inspectAudio found. Container is "" for a file that is
// no known audio.
type audioInfo struct {
	Container string
	Codec     string  // display name, "" = unknown
	Duration  float64 // seconds, 0 = unknown
	// Truncated: the file's own structure goes past its end. Verified: it
	// says the file is whole. Neither: this container can't tell.
	Truncated, Verified bool
}

// label is the quality label shown for a file of size bytes.
func (a audioInfo) label(size int64) string {
	names := map[string]string{"webm": "WebM", "mka": "Matroska", "m4a": "M4A", "mp4": "MP4", "ogg": "Ogg",
		"mp3": "MP3", "aac": "AAC", "flac": "FLAC", "wav": "WAV"}
	l := names[a.Container]
	if l == "" {
		return "Audio"
	}
	if a.Codec != "" && a.Codec != l {
		l = a.Codec + " (" + l + ")"
	}
	if br := a.bitrate(size); br > 0 {
		l += " · " + strconv.FormatInt((br+500)/1000, 10) + " kbps"
	}
	return l
}

func (a audioInfo) bitrate(size int64) int64 {
	if a.Duration <= 0 || size <= 0 {
		return 0
	}
	return int64(float64(size) * 8 / a.Duration)
}

// inspectAudio identifies the file whose first have bytes r holds. size is
// the whole file's length (-1 = unknown); with have < size only the head is
// there, and nothing is said about it being whole.
func inspectAudio(r io.ReaderAt, have, size int64) audioInfo {
	head := readAt(r, 0, min(have, 64<<10))
	whole := size >= 0 && have >= size
	switch {
	case bytes.HasPrefix(head, []byte("\x1a\x45\xdf\xa3")):
		return inspectEBML(head, size, whole)
	case len(head) >= 8 && string(head[4:8]) == "ftyp":
		return inspectMP4(r, have, size, whole, string(readAt(r, 8, 4)))
	case bytes.HasPrefix(head, []byte("OggS")):
		return inspectOgg(r, head, size, whole)
	case bytes.HasPrefix(head, []byte("fLaC")):
		return inspectFLAC(head)
	case len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WAVE":
		return inspectWAV(head, size, whole)
	}
	return inspectFrames(r, head, have, size)
}

func readAt(r io.ReaderAt, off, n int64) []byte {
	if n <= 0 || off < 0 {
		return nil
	}
	b := make([]byte, n)
	k, _ := r.ReadAt(b, off)
	return b[:k]
}

// ─── WebM / Matroska ─────────────────────────────────────────────────────────

// ebmlElement reads an element header at b: its id, data size (-1 =
// unknown) and header length (0 = not enough bytes, or malformed).
func ebmlElement(b []byte) (id uint32, size int64, hdr int) {
	if len(b) == 0 {
		return 0, 0, 0
	}
	n := 1
	for m := byte(0x80); n <= 4 && b[0]&m == 0; m >>= 1 {
		n++
	}
	if n > 4 || len(b) <= n {
		return 0, 0, 0
	}
	for _, c := range b[:n] {
		id = id<<8 | uint32(c)
	}
	s := b[n:]
	l := 1
	for m := byte(0x80); l <= 8 && s[0]&m == 0; m >>= 1 {
		l++
	}
	if l > 8 || len(s) < l {
		return 0, 0, 0
	}
	v := uint64(s[0]) & (0xFF >> l)
	allOnes := v == 0xFF>>l
	for _, c := range s[1:l] {
		v = v<<8 | uint64(c)
		allOnes = allOnes && c == 0xFF
	}
	if allOnes {
		return id, -1, n + l
	}
	return id, int64(v), n + l
}

func inspectEBML(head []byte, size int64, whole bool) audioInfo {
	a := audioInfo{Container: "mka"}
	_, hs, hl := ebmlElement(head)
	if hl == 0 || hs < 0 || int64(hl)+hs > int64(len(head)) {
		return a
	}
	if bytes.Contains(head[:int64(hl)+hs], []byte("webm")) {
		a.Container = "webm"
	}
	switch {
	case bytes.Contains(head, []byte("A_OPUS")):
		a.Codec = "Opus"
	case bytes.Contains(head, []byte("A_VORBIS")):
		a.Codec = "Vorbis"
	}
	pos := int64(hl) + hs
	id, ss, sl := ebmlElement(head[pos:])
	if sl == 0 || id != 0x18538067 { // Segment
		return a
	}
	pos += int64(sl)
	if whole && ss >= 0 {
		a.Truncated = pos+ss > size
		a.Verified = !a.Truncated
	}
	for pos < int64(len(head)) {
		id, es, el := ebmlElement(head[pos:])
		if el == 0 || es < 0 || id == 0x1F43B675 { // Cluster: the audio itself
			break
		}
		pos += int64(el)
		if id == 0x1549A966 && es <= int64(len(head))-pos { // Info
			a.Duration = ebmlDuration(head[pos : pos+es])
			break
		}
		if es > int64(len(head))-pos {
			break
		}
		pos += es
	}
	return a
}

func ebmlDuration(info []byte) float64 {
	scale, dur := 1e6, 0.0 // nanoseconds per tick
	for len(info) > 0 {
		id, es, el := ebmlElement(info)
		if el == 0 || es < 0 || es > int64(len(info)-el) {
			break
		}
		d := info[el : int64(el)+es]
		switch {
		case id == 0x2AD7B1:
			v := uint64(0)
			for _, c := range d {
				v = v<<8 | uint64(c)
			}
			scale = float64(v)
		case id == 0x4489 && len(d) == 4:
			dur = float64(math.Float32frombits(binary.BigEndian.Uint32(d)))
		case id == 0x4489 && len(d) == 8:
			dur = math.Float64frombits(binary.BigEndian.Uint64(d))
		}
		info = info[int64(el)+es:]
	}
	return saneDuration(dur * scale / 1e9)
}

// saneDuration drops what a corrupt header can yield.
func saneDuration(s float64) float64 {
	if !(s > 0 && s < 1e6) {
		return 0
	}
	return s
}

// ─── MP4 ─────────────────────────────────────────────────────────────────────

// maxMoov bounds how much of a moov box is read.
const maxMoov = 16 << 20

func inspectMP4(r io.ReaderAt, have, size int64, whole bool, brand string) audioInfo {
	a := audioInfo{Container: "m4a"}
	var pos int64
	var moov, media, toEnd bool
	for pos+8 <= have {
		h := readAt(r, pos, 16)
		if len(h) < 8 {
			break
		}
		n, hl := int64(binary.BigEndian.Uint32(h)), int64(8)
		typ := string(h[4:8])
		switch {
		case n == 1 && len(h) == 16:
			n, hl = int64(binary.BigEndian.Uint64(h[8:])), 16
		case n == 0: // up to the end of the file
			n, toEnd = have-pos, true
		}
		if n < hl {
			break // junk after the last box
		}
		if whole && n > size-pos {
			a.Truncated = true
			break
		}
		switch typ {
		case "moov":
			moov = true
			inspectMoov(readAt(r, pos+hl, min(n-hl, have-pos-hl, maxMoov)), brand, &a)
		case "mdat":
			media = true
		}
		if n > math.MaxInt64-pos {
			break
		}
		pos += n
	}
	if whole && !a.Truncated {
		// No index or no samples: the rest never came.
		a.Truncated = !moov || !media
		a.Verified = !a.Truncated && !toEnd
	}
	return a
}

func inspectMoov(b []byte, brand string, a *audioInfo) {
	if i := bytes.Index(b, []byte("mvhd")); i >= 0 {
		d := b[i+4:]
		if len(d) >= 20 && d[0] == 0 {
			if ts := binary.BigEndian.Uint32(d[12:]); ts > 0 {
				a.Duration = saneDuration(float64(binary.BigEndian.Uint32(d[16:])) / float64(ts))
			}
		} else if len(d) >= 32 && d[0] == 1 {
			if ts := binary.BigEndian.Uint32(d[20:]); ts > 0 {
				a.Duration = saneDuration(float64(binary.BigEndian.Uint64(d[24:])) / float64(ts))
			}
		}
	}
	switch {
	case bytes.Contains(b, []byte("mp4a")):
		a.Codec = "AAC"
	case bytes.Contains(b, []byte("Opus")):
		a.Codec = "Opus"
	case bytes.Contains(b, []byte("alac")):
		a.Codec = "ALAC"
	}
	// An audio brand may still have a "video" track: chapter pictures.
	if brand != "M4A " && brand != "M4B " && bytes.Contains(b, []byte("hdlr\x00\x00\x00\x00\x00\x00\x00\x00vide")) {
		a.Container = "mp4"
	}
}

// ─── Ogg, FLAC, WAV ──────────────────────────────────────────────────────────

func inspectOgg(r io.ReaderAt, head []byte, size int64, whole bool) audioInfo {
	a := audioInfo{Container: "ogg"}
	rate := 0.0
	if i := bytes.Index(head, []byte("OpusHead")); i >= 0 {
		a.Codec, rate = "Opus", 48000
	} else if i := bytes.Index(head, []byte("\x01vorbis")); i >= 0 && len(head) >= i+16 {
		a.Codec, rate = "Vorbis", float64(binary.LittleEndian.Uint32(head[i+12:]))
	}
	if !whole {
		return a
	}
	tail := readAt(r, max(0, size-(66<<10)), min(size, 66<<10)) // a page is at most 65307 bytes
	i := bytes.LastIndex(tail, []byte("OggS"))
	if i < 0 || len(tail) < i+27 {
		a.Truncated = true
		return a
	}
	p := tail[i:]
	n := 27 + int(p[26])
	if len(p) >= n {
		for _, l := range p[27:n] {
			n += int(l)
		}
	}
	a.Truncated = len(p) < n
	a.Verified = !a.Truncated && p[5]&4 != 0 // end-of-stream page
	if g := int64(binary.LittleEndian.Uint64(p[6:])); g > 0 && rate > 0 {
		a.Duration = saneDuration(float64(g) / rate)
	}
	return a
}

func inspectFLAC(head []byte) audioInfo {
	a := audioInfo{Container: "flac"}
	if len(head) >= 26 && head[4]&0x7F == 0 { // STREAMINFO
		v := binary.BigEndian.Uint64(head[18:])
		if rate := v >> 44; rate > 0 {
			a.Duration = saneDuration(float64(v&(1<<36-1)) / float64(rate))
		}
	}
	return a
}

func inspectWAV(head []byte, size int64, whole bool) audioInfo {
	a := audioInfo{Container: "wav"}
	a.Verified = whole && int64(binary.LittleEndian.Uint32(head[4:]))+8 == size
	if len(head) >= 32 && string(head[12:16]) == "fmt " && size > 44 {
		if bps := binary.LittleEndian.Uint32(head[28:]); bps > 0 {
			a.Duration = saneDuration(float64(size-44) / float64(bps))
		}
	}
	return a
}

// ─── MP3 / AAC frames ────────────────────────────────────────────────────────

type mpegFrame struct {
	aac     bool
	size    int
	bitrate int // bit/s
	rate    int
	samples int
	xing    int // offset of a Xing/Info tag in the frame
}

var (
	mp3BitratesV1 = [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	mp3BitratesV2 = [16]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
	mp3Rates      = [4]int{44100, 48000, 32000, 0}
)

// parseFrame reads an MPEG layer III or ADTS frame header.
func parseFrame(b []byte) (f mpegFrame, ok bool) {
	if len(b) < 7 || b[0] != 0xFF || b[1]&0xE0 != 0xE0 {
		return f, false
	}
	if b[1]&0xF6 == 0xF0 { // ADTS
		n := int(b[3]&3)<<11 | int(b[4])<<3 | int(b[5]>>5)
		return mpegFrame{aac: true, size: n}, n > 7 && b[2]>>2&0xF < 13
	}
	version, layer := b[1]>>3&3, b[1]>>1&3
	if version == 1 || layer != 1 {
		return f, false
	}
	f.rate, f.samples = mp3Rates[b[2]>>2&3], 1152
	br := mp3BitratesV1[b[2]>>4]
	mono := b[3]>>6 == 3
	f.xing = 4 + 32
	if mono {
		f.xing = 4 + 17
	}
	if version != 3 { // MPEG 2 / 2.5
		br, f.samples = mp3BitratesV2[b[2]>>4], 576
		f.rate /= 2
		if version == 0 {
			f.rate /= 2
		}
		f.xing = 4 + 17
		if mono {
			f.xing = 4 + 9
		}
	}
	if br == 0 || f.rate == 0 {
		return f, false
	}
	f.bitrate = br * 1000
	f.size = f.samples/8*f.bitrate/f.rate + int(b[2]>>1&1)
	return f, true
}

// inspectFrames recognises MP3 and raw AAC, which have no file header: an
// ID3 tag and/or two consecutive frames.
func inspectFrames(r io.ReaderAt, head []byte, have, size int64) audioInfo {
	var a audioInfo
	var start int64
	b := head
	if len(head) >= 10 && string(head[:3]) == "ID3" {
		a.Container = "mp3" // unless the frames after the tag say otherwise
		start = 10 + int64(head[6]&0x7F)<<21 + int64(head[7]&0x7F)<<14 + int64(head[8]&0x7F)<<7 + int64(head[9]&0x7F)
		b = readAt(r, start, min(have-start, 64<<10))
		if bytes.HasPrefix(b, []byte("fLaC")) {
			return inspectFLAC(b)
		}
	}
	for i := 0; i+7 <= len(b); i++ {
		f, ok := parseFrame(b[i:])
		if !ok || i+f.size+7 > len(b) {
			continue
		}
		if g, ok := parseFrame(b[i+f.size:]); !ok || g.aac != f.aac || g.rate != f.rate {
			continue
		}
		if f.aac {
			a.Container = "aac"
			return a
		}
		a.Container = "mp3"
		x := b[i+f.xing:]
		if len(x) >= 12 && (string(x[:4]) == "Xing" || string(x[:4]) == "Info") && x[7]&1 != 0 {
			a.Duration = saneDuration(float64(binary.BigEndian.Uint32(x[8:])) * float64(f.samples) / float64(f.rate))
		} else if size > 0 {
			a.Duration = saneDuration(float64(size-start-int64(i)) * 8 / float64(f.bitrate))
		}
		return a
	}
	return a
}

// looksLikeText reports an HTML/JSON/XML answer where a file was expected.
func looksLikeText(head []byte) bool {
	t := bytes.TrimLeft(bytes.TrimPrefix(head, []byte("\xef\xbb\xbf")), " \t\r\n")
	return len(t) > 0 && (t[0] == '<' || t[0] == '{')
}
