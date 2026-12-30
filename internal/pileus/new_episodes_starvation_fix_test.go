package pileus

import (
	"context"
	"fmt"
	"testing"
	"time"

	"mycelium/internal/managers"
)

// A series whose plugin is not running is skipped by checkSeries without
// writing checked_at, so it is due again on the next tick. FollowedSeries
// orders by recent activity, not by when the series was last checked, so the
// same rows stay at the head of the list: with newEpisodePerTick or more of
// them the whole tick goes to plugins that answer nothing and the healthy
// series behind them are never asked.
func TestFixDeadPluginSeriesDoNotStarveTheTick(t *testing.T) {
	db := setupNewEpisodesDB(t)
	now := time.Now()
	day := int64(24 * 3600)
	loadDetailsPlugin(t, "t.newep.starve")
	healthy := []string{"healthy1", "healthy2"}

	add := func(plugin, series string) {
		t.Helper()
		if err := managers.DB.AddToMyList("a", managers.MyListEntry{
			PluginID: plugin, MediaID: series, MediaType: "series", Title: series,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// 250 series on a plugin that is not loaded (a crash, an expired login, a
	// plugin uninstalled), added lately; two on a plugin that works.
	const dead = 250
	for i := 0; i < dead; i++ {
		add("t.newep.dead", fmt.Sprintf("d%03d", i))
	}
	for _, s := range healthy {
		add("t.newep.starve", s)
	}
	// The healthy ones are the least recently active: they sit behind the dead
	// plugin's rows in FollowedSeries' ORDER BY act DESC.
	if _, err := db.Exec(`UPDATE my_list SET added_at = ? WHERE plugin_id = 't.newep.starve'`,
		now.Unix()-10*day); err != nil {
		t.Fatal(err)
	}

	due, err := managers.DB.FollowedSeries(newEpisodeActive, now.Add(-newEpisodeRecheck).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != dead+len(healthy) {
		t.Fatalf("due = %d; want %d", len(due), dead+len(healthy))
	}
	inHead := 0
	for _, k := range due[:newEpisodePerTick] {
		if k[0] == "t.newep.starve" {
			inHead++
		}
	}
	t.Logf("%d dead series: %d healthy ones reach the tick's head of %d", dead, inHead, newEpisodePerTick)

	// The deadline only bounds a broken tick, which asked one series at a time
	// and paused between them; a tick that skips what it cannot ask reaches the
	// two healthy series in a couple of seconds.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	checkFollowedSeries(ctx)

	m, err := managers.DB.AllSeriesLatest()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range healthy {
		l := m[[2]string{"t.newep.starve", s}]
		if l.Episode != 5 || l.CheckedAt == 0 {
			t.Errorf("%s = %+v; want the working plugin asked for it", s, l)
		}
	}
	if len(m) != len(healthy) {
		t.Errorf("%d series stored; want only the %d healthy ones (a plugin that isn't running stores nothing)",
			len(m), len(healthy))
	}
}
