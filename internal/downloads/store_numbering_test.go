package downloads

import "testing"

func TestDownloadFileName_Numbering(t *testing.T) {
	cases := []struct {
		it   item
		want string
	}{
		{item{SeriesTitle: "Serie", Title: "Pilota", Season: 2, Episode: 5, Numbering: 1}, "Serie S02E05 - Pilota.mkv"},
		{item{SeriesTitle: "Serie", Season: 2, Episode: 5}, "Serie S02E05.mkv"},
		{item{SeriesTitle: "Serie lunga", Title: "Ep. 350", Season: 4, Episode: 350, Numbering: numberingAbsolute}, "Serie lunga E350 - Ep. 350.mkv"},
	}
	for _, c := range cases {
		if got := downloadFileName(&c.it, containerMKV); got != c.want {
			t.Errorf("%+v: %q, want %q", c.it, got, c.want)
		}
	}
}
