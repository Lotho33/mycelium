package pileus

import (
	"context"
	"fmt"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"mycelium/internal/core"
	"mycelium/internal/logometa"
)

// outboundPage is the reported scenario: a catalogue page of 30 items, each one
// with a measured logo, a server-relative poster and a 7-key extra map — the
// shape a page served by the SWR cache has, so the whole cost is protoreflect.
func outboundPage(n int) *gen.CatalogResponse {
	resp := &gen.CatalogResponse{}
	for i := 0; i < n; i++ {
		logo := fmt.Sprintf("https://cdn.example.com/logo/%d.png", i)
		cover := core.VersusCoverURL(fmt.Sprintf("https://cdn/a%d.png", i), fmt.Sprintf("https://cdn/b%d.png", i))
		extra := map[string]string{}
		for k := 0; k < 6; k++ {
			extra[fmt.Sprintf("k%d", k)] = fmt.Sprintf("value %d", k)
		}
		extra["fanart_url"] = cover
		resp.Items = append(resp.Items, &gen.CatalogItem{
			Id:        fmt.Sprintf("id%d", i),
			Title:     fmt.Sprintf("Title number %d", i),
			LogoUrl:   logo,
			PosterUrl: cover,
			Extra:     extra,
		})
		logometa.Put(logo, logometa.Meta{W: 300, H: 80, Mid: 0.02, Halo: "light"})
	}
	return resp
}

func outboundCtx() context.Context {
	return metadata.NewIncomingContext(context.Background(),
		metadata.Pairs("x-http-host", "media.example.com", "x-http-scheme", "https"))
}

// callOutbound runs the unary interceptor production wires on every RPC.
func callOutbound(t *testing.T, ctx context.Context, resp proto.Message) proto.Message {
	t.Helper()
	handler := func(context.Context, any) (any, error) { return resp, nil }
	out, err := outboundUnary(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/mycelium.MediaPipeline/GetCatalog"}, handler)
	if err != nil {
		t.Fatalf("outbound pass: %v", err)
	}
	return out.(proto.Message)
}

// Every unary response crosses the outbound pass once: both rewrites (absolute
// server URLs, logo measurements) land in a single walk with a single clone. Run
// as two interceptors the same page was walked four times and cloned twice,
// before being marshalled once.
func TestOutboundUnaryDoesBothJobsInOnePass(t *testing.T) {
	ctx := outboundCtx()
	orig := outboundPage(30)

	out := callOutbound(t, ctx, orig).(*gen.CatalogResponse)
	if out == proto.Message(orig) {
		t.Fatal("the response was not cloned before it was changed")
	}
	scheme, host := clientProxyBase(ctx)
	base := scheme + "://" + host
	for i, item := range out.Items {
		if lm := item.LogoMeta; lm == nil || lm.Width != 300 || lm.Halo != "light" {
			t.Fatalf("item %d: logo_meta = %v, want the core's measurements", i, lm)
		}
		want := core.AbsoluteServerURL(orig.Items[i].PosterUrl, base)
		if item.PosterUrl != want {
			t.Fatalf("item %d: poster_url = %q, want %q", i, item.PosterUrl, want)
		}
		if got := item.Extra["fanart_url"]; got != want {
			t.Fatalf("item %d: extra fanart = %q, want %q", i, got, want)
		}
		if got := item.Extra["plot"]; got != "" {
			t.Fatalf("item %d: unrelated extra key changed: %q", i, got)
		}
		if item.LogoUrl != orig.Items[i].LogoUrl {
			t.Fatalf("item %d: logo_url = %q, want it unchanged", i, item.LogoUrl)
		}
	}
	// The cached original keeps the relative URLs and no measurements.
	if orig.Items[0].LogoMeta != nil || orig.Items[0].PosterUrl != core.VersusCoverURL("https://cdn/a0.png", "https://cdn/b0.png") {
		t.Fatal("the original (possibly cached) response was modified")
	}
}

// The probe that decides whether there is work may stop early only once it
// knows about both jobs: a first item whose poster is server-relative but
// whose logo is not measured yet must not cut the walk short, or the measured
// logos of the items after it would go out unfilled.
func TestOutboundProbeWaitsForBothJobs(t *testing.T) {
	ctx := outboundCtx()
	cover := core.VersusCoverURL("https://cdn/a.png", "https://cdn/b.png")
	orig := &gen.CatalogResponse{Items: []*gen.CatalogItem{
		{Id: "unmeasured", PosterUrl: cover, LogoUrl: "https://cdn.example.com/no-meta.png"},
		{Id: "measured", PosterUrl: cover, LogoUrl: outboundPage(1).Items[0].LogoUrl},
	}}

	out := callOutbound(t, ctx, orig).(*gen.CatalogResponse)
	if out.Items[0].LogoMeta != nil {
		t.Error("meta set for a logo without measurements")
	}
	if lm := out.Items[1].LogoMeta; lm == nil || lm.Width != 300 {
		t.Fatalf("item 1: logo_meta = %v, want the core's measurements: "+
			"the walk stopped at the first item instead of learning about both jobs", lm)
	}
	if out.Items[1].PosterUrl != core.AbsoluteServerURL(cover, "https://media.example.com") {
		t.Errorf("item 1: poster_url = %q, want it absolute", out.Items[1].PosterUrl)
	}
}

// The pass is paid once per RPC, not twice: all it walks is the page's own
// rewrite (one full walk plus the clone it needs), while the probe that decides
// whether there is work stops at the first item that has both. The two
// interceptors it replaces walked the page four times and cloned it twice.
func TestOutboundUnaryPassIsNotPaidTwice(t *testing.T) {
	ctx := outboundCtx()
	page := outboundPage(30)
	handler := func(context.Context, any) (any, error) { return page, nil }

	run := func() {
		if _, err := outboundUnary(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/mycelium.MediaPipeline/GetCatalog"}, handler); err != nil {
			t.Fatal(err)
		}
	}
	// 1716 allocations per 30-item page today, 2414 with the two interceptors:
	// the bound sits between.
	const maxAllocs = 2000
	if allocs := testing.AllocsPerRun(20, run); allocs > maxAllocs {
		t.Fatalf("the outbound pass on a 30-item page cost %.0f allocations, want at most %d: "+
			"the response is walked and cloned more than once per RPC", allocs, maxAllocs)
	}
}
