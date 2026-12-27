package managers

import "testing"

// SeriesLatestCards asks for the cards by key, so a caller with a few series
// never reads the column of the whole table. Keys of different plugins and
// keys with no row must not mix up or break the query.
func TestSeriesLatestCards(t *testing.T) {
	m := NewDBManager(newTestDB(t, SeriesLatestSchema))
	for _, k := range [][2]string{{"p", "s1"}, {"p", "s2"}, {"q", "s1"}} {
		if _, err := m.SetSeriesLatest(k[0], k[1], 1, 1, ""); err != nil {
			t.Fatal(err)
		}
		if err := m.SetSeriesCard(k[0], k[1], []byte("card "+k[0]+"/"+k[1])); err != nil {
			t.Fatal(err)
		}
	}
	// A row whose card was never fetched comes back empty, a key with no row is
	// not in the answer at all.
	if _, err := m.db.Exec(`INSERT INTO series_latest(plugin_id, series_id, checked_at) VALUES('p', 's3', 1)`); err != nil {
		t.Fatal(err)
	}

	cards, err := m.SeriesLatestCards([][2]string{{"p", "s1"}, {"q", "s1"}, {"p", "s3"}, {"p", "gone"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range [][2]string{{"p", "s1"}, {"q", "s1"}} {
		if string(cards[k]) != "card "+k[0]+"/"+k[1] {
			t.Errorf("%v card = %q", k, cards[k])
		}
	}
	if len(cards) != 3 || len(cards[[2]string{"p", "s3"}]) != 0 {
		t.Errorf("cards = %v; want p/s1, q/s1 and an empty p/s3", cards)
	}
	// No keys: no query, no error.
	if cards, err := m.SeriesLatestCards(nil); err != nil || len(cards) != 0 {
		t.Errorf("no keys = %v, %v; want empty", cards, err)
	}
}
