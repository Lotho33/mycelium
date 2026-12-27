package pileus

import (
	"context"
	"fmt"
	"testing"
	"time"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
)

// One plugin answering calendarMaxEntries entries in ascending release time.
// With to=2026-11-30 every entry has its own minute (the comparator reaches
// the time comparison); with any other `to` all of them share the same instant
// (the comparator only compares the strings).
const calendarSortPluginSrc = `
	function calendar(args)
		local out = {}
		local varied = (args.to == "2026-11-30")
		for i = 1, %d do
			local stamp = "00:00"
			if varied then
				stamp = string.format("%%02d:%%02d", math.floor((i %% 1440) / 60), i %% 60)
			end
			out[#out + 1] = {
				id = "e" .. i, title = "e" .. i, media_type = "episode",
				release_at = string.format("2026-11-%%02dT%%s:00Z", 20 + math.floor(i / 1440), stamp)
			}
		end
		return out
	end`

// fastestCalendarCall: the cheapest per-call microseconds of GetCalendar on a
// warm cache, so the merge and the sort are all that is measured and another
// process on the machine cannot inflate the batch.
func fastestCalendarCall(t *testing.T, h *MediaHandler, ctx context.Context, req *gen.CalendarRequest) float64 {
	t.Helper()
	fastest := 0.0
	for batch := 0; batch < 5; batch++ {
		start := time.Now()
		for i := 0; i < 40; i++ {
			if _, err := h.GetCalendar(ctx, req); err != nil {
				t.Fatal(err)
			}
		}
		if per := float64(time.Since(start).Microseconds()) / 40; fastest == 0 || per < fastest {
			fastest = per
		}
	}
	return fastest
}

// GetCalendar orders the merged answers by release time. The sort must not
// parse release_at inside the comparator: it runs O(N log N) times, so parsing
// both strings there is most of the cost of a full calendar and it is paid on
// every request, cache warm or not. Two answers of the same size are measured,
// one with a distinct release time per entry and one with the same instant for
// all of them: the two must cost the same once the parse is hoisted out.
// Measured on this machine, 2000 entries: ratio 1.7-2.0 before the fix,
// 0.95-1.0 after.
func TestCalendarSortDoesNotReparseReleaseAt(t *testing.T) {
	setupNewEpisodesDB(t)
	resetCalendarCache(t)
	const plugin = "t.calsort"
	loadCalendarPlugin(t, plugin, fmt.Sprintf(calendarSortPluginSrc, calendarMaxEntries))
	ctx := context.WithValue(context.Background(), ctxKeyDeviceID{}, "a")
	h := &MediaHandler{}

	varied := &gen.CalendarRequest{PluginId: plugin, From: "2026-11-20", To: "2026-11-30"}
	plain := &gen.CalendarRequest{PluginId: plugin, From: "2026-11-20", To: "2026-11-29"}
	for _, req := range []*gen.CalendarRequest{varied, plain} {
		resp, err := h.GetCalendar(ctx, req) // also warms the cache
		if err != nil {
			t.Fatalf("%s: %v", req.GetTo(), err)
		}
		if len(resp.Entries) != calendarMaxEntries {
			t.Fatalf("%s: entries = %d, want %d", req.GetTo(), len(resp.Entries), calendarMaxEntries)
		}
		// The answer comes in ascending release time (it is generated so).
		for i, e := range resp.Entries {
			if e.Item.Id != fmt.Sprintf("e%d", i+1) {
				t.Fatalf("%s: entry %d is %s, the order is lost", req.GetTo(), i, e.Item.Id)
			}
		}
	}

	withParse := fastestCalendarCall(t, h, ctx, varied)
	withoutParse := fastestCalendarCall(t, h, ctx, plain)
	const maxRatio = 1.35
	t.Logf("%d entries: distinct release times %v, identical %v (ratio %.2f)",
		calendarMaxEntries, withParse, withoutParse, withParse/withoutParse)
	if withParse > withoutParse*maxRatio {
		t.Errorf("distinct release times cost %v vs %v for identical ones (ratio %.2f > %.2f): "+
			"the sort parses release_at per comparison", withParse, withoutParse, withParse/withoutParse, maxRatio)
	}
}

// The order is unchanged by the fix: by instant, not by the release_at string,
// so an entry with a +09:00 offset comes first even though its string is the
// larger one.
func TestCalendarSortOrdersByInstantNotString(t *testing.T) {
	setupNewEpisodesDB(t)
	resetCalendarCache(t)
	const plugin = "t.calsortorder"
	loadCalendarPlugin(t, plugin, `
		function calendar(args)
			return {
				{ id = "late", title = "late", media_type = "episode", release_at = "2026-11-26T09:00:00+09:00" },
				{ id = "early", title = "early", media_type = "episode", release_at = "2026-11-26T01:00:00Z" },
				{ id = "nextday", title = "nextday", media_type = "episode", release_at = "2026-11-27" },
			}
		end`)
	ctx := context.WithValue(context.Background(), ctxKeyDeviceID{}, "a")
	resp, err := (&MediaHandler{}).GetCalendar(ctx, &gen.CalendarRequest{PluginId: plugin, From: "2026-11-20", To: "2026-11-30"})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range resp.Entries {
		ids = append(ids, e.Item.Id)
	}
	if len(ids) != 3 || ids[0] != "late" || ids[1] != "early" || ids[2] != "nextday" {
		t.Fatalf("order = %v, want late (00:00Z), early (01:00Z), nextday", ids)
	}
}
