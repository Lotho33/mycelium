package pileus

import (
	"context"
	"testing"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/grpc/metadata"

	"mycelium/internal/managers"
)

// A phone that watched episode 2 offline sends it once back online, after the
// TV went on to episode 5: the series stays on episode 5. Going back to
// episode 2 on purpose moves the series there. Either way it has one row, the
// one Continue Watching shows.
func TestFixProgress_ReplayNeverMovesASeriesBack(t *testing.T) {
	for _, tc := range []struct {
		name            string
		replay          bool
		season, episode int32
		want            string
	}{
		{"older episode sent late", true, 1, 2, "ep5"},
		{"older season sent late", true, 0, 9, "ep5"},
		{"newer episode sent late", true, 1, 6, "new"},
		{"next season sent late", true, 2, 1, "new"},
		{"no episode number, sent late", true, 0, 0, "new"},
		{"going back on purpose", false, 1, 2, "new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupNewEpisodesDB(t)
			device := "replay-" + t.Name()
			h := NewMediaHandler()
			send := func(ctx context.Context, id string, season, episode int32) {
				t.Helper()
				ctx = context.WithValue(ctx, ctxKeyDeviceID{}, device)
				if _, err := h.UpdateProgress(ctx, &gen.ProgressRequest{
					PluginId: "p", MediaId: id, ParentId: "show", Title: id, CurrentPosition: 300, TotalDuration: 1000,
					SeasonNumber: season, EpisodeNumber: episode,
				}); err != nil {
					t.Fatalf("UpdateProgress %s: %v", id, err)
				}
			}
			send(context.Background(), "ep5", 1, 5)
			ctx := context.Background()
			if tc.replay {
				ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("x-progress-replay", "1"))
			}
			send(ctx, "new", tc.season, tc.episode)
			rows, err := managers.DB.GetContinueWatching(device, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].PlayableID != tc.want {
				t.Fatalf("Continue Watching = %+v, want only %s", rows, tc.want)
			}
		})
	}
}
