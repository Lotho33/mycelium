package pileus

import (
	"context"
	"testing"
)

// Pagination contract towards the clients: a plain array answer is a single
// page (has_more = false), and only the {items, has_more} form declares more.
// Clients loop on has_more, so guessing "a non-empty page may have more" made
// them ask for the next page forever.

// loadPagedShapesPlugin serves, on both paged entrypoints, one shape per id:
// the wrapper with has_more true/false, a plain array and an empty answer.
func loadPagedShapesPlugin(t *testing.T, id string) *luaPipelineProvider {
	t.Helper()
	return loadContractPlugin(t, id, `
		function get_catalog(args)
			if args.catalog_id == "wrap_true" then
				return { items = { { id = "a", title = "A" } }, has_more = true }
			end
			if args.catalog_id == "wrap_false" then
				return { items = { { id = "a", title = "A" } }, has_more = false }
			end
			if args.catalog_id == "array" then
				return { { id = "a", title = "A" }, { id = "b", title = "B" } }
			end
			return {}
		end
		function browse(args)
			if args.directory_id == "wrap_true" then
				return { items = { { id = "a", title = "A" } }, has_more = true }
			end
			if args.directory_id == "array" then
				return { { id = "a", title = "A" } }
			end
			return {}
		end
	`)
}

func TestGetCatalog_PlainArrayIsSinglePage(t *testing.T) {
	p := loadPagedShapesPlugin(t, "t.hasmore.catalog")
	ctx := context.Background()

	cases := []struct {
		name     string
		catalog  string
		wantMore bool
		wantN    int
	}{
		{name: "wrapper has_more=true", catalog: "wrap_true", wantMore: true, wantN: 1},
		{name: "wrapper has_more=false", catalog: "wrap_false", wantMore: false, wantN: 1},
		{name: "plain non-empty array", catalog: "array", wantMore: false, wantN: 2},
		{name: "empty answer", catalog: "empty", wantMore: false, wantN: 0},
	}
	for _, c := range cases {
		items, more, err := p.GetCatalog(ctx, c.catalog, 1)
		if err != nil {
			t.Errorf("%s: GetCatalog: %v", c.name, err)
			continue
		}
		if len(items) != c.wantN {
			t.Errorf("%s: GetCatalog items = %d, want %d", c.name, len(items), c.wantN)
		}
		if more != c.wantMore {
			t.Errorf("%s: GetCatalog has_more = %v, want %v", c.name, more, c.wantMore)
		}
	}
}

func TestBrowse_PlainArrayIsSinglePage(t *testing.T) {
	p := loadPagedShapesPlugin(t, "t.hasmore.browse")
	ctx := context.Background()

	cases := []struct {
		name     string
		dir      string
		wantMore bool
		wantN    int
	}{
		{name: "wrapper has_more=true", dir: "wrap_true", wantMore: true, wantN: 1},
		{name: "plain non-empty array", dir: "array", wantMore: false, wantN: 1},
		{name: "empty answer", dir: "empty", wantMore: false, wantN: 0},
	}
	for _, c := range cases {
		resp, err := p.Browse(ctx, c.dir, 1)
		if err != nil {
			t.Errorf("%s: Browse: %v", c.name, err)
			continue
		}
		if n := len(resp.GetItems()) + len(resp.GetEpisodes()); n != c.wantN {
			t.Errorf("%s: Browse items = %d, want %d", c.name, n, c.wantN)
		}
		if resp.GetHasMore() != c.wantMore {
			t.Errorf("%s: Browse has_more = %v, want %v", c.name, resp.GetHasMore(), c.wantMore)
		}
	}
}

// The shape decoder alone: only the wrapper form may report more.
func TestLuaMetasFromJSON_HasMore(t *testing.T) {
	cases := []struct {
		raw      string
		wantMore bool
		wantN    int
	}{
		{raw: `[{"id":"a"},{"id":"b"}]`, wantMore: false, wantN: 2},
		{raw: `[]`, wantMore: false, wantN: 0},
		{raw: `{"items":[{"id":"a"}],"has_more":true}`, wantMore: true, wantN: 1},
		{raw: `{"items":[{"id":"a"}],"has_more":false}`, wantMore: false, wantN: 1},
	}
	for _, c := range cases {
		lms, more, err := luaMetasFromJSON([]byte(c.raw))
		if err != nil {
			t.Errorf("%s: %v", c.raw, err)
			continue
		}
		if len(lms) != c.wantN {
			t.Errorf("%s: items = %d, want %d", c.raw, len(lms), c.wantN)
		}
		if more != c.wantMore {
			t.Errorf("%s: has_more = %v, want %v", c.raw, more, c.wantMore)
		}
	}
}
