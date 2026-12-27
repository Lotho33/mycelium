package pileus

import (
	"testing"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
)

func TestAudioDetailsDuration(t *testing.T) {
	for js, want := range map[string]string{
		`{"duration":246}`:                         "4:06",
		`{"duration":3725}`:                        "1:02:05",
		`{"duration":59}`:                          "0:59",
		`{"duration":246,"duration_str":"4:06.5"}`: "4:06.5",
		`{}`: "",
	} {
		lm := decodeMeta(t, js)

		lm.MediaType = "music"
		resp := &gen.DetailsResponse{}
		populateDetails(resp, lm)
		if got := resp.GetMusic().GetDuration(); got != want {
			t.Errorf("music %s: duration = %q, want %q", js, got, want)
		}

		lm.MediaType = "podcast"
		resp = &gen.DetailsResponse{}
		populateDetails(resp, lm)
		if got := resp.GetPodcast().GetDuration(); got != want {
			t.Errorf("podcast %s: duration = %q, want %q", js, got, want)
		}
	}
}
