package pileus

import (
	"context"
	"testing"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"

	"mycelium/internal/logometa"
)

func edges(lum float32) *logometa.Edges {
	e := logometa.Edge{Low: lum, Mid: lum, High: lum, Share: 0.33}
	return &logometa.Edges{e, e, e}
}

func TestOutboundFillsEdgesAndBackdrop(t *testing.T) {
	const red, white, fan = "https://example.com/red.png", "https://example.com/white.png", "https://example.com/fan.jpg"
	logometa.Put(red, logometa.Meta{W: 300, H: 80, Coverage: 0.3, Edges: edges(0.12)})
	logometa.Put(white, logometa.Meta{W: 300, H: 80, Coverage: 0.3, Edges: edges(1)})
	logometa.PutBackdrop(fan, logometa.Backdrop{Mean: [6]float32{0.1, 0.2, 0.3, 0.4, 0.5, 0.6}})
	out := outbound(context.Background(), &gen.CatalogResponse{Items: []*gen.CatalogItem{
		{Id: "extra", LogoUrl: red, PosterUrl: "https://example.com/p.jpg", Extra: map[string]string{"fanart_url": fan}},
		{Id: "poster", LogoUrl: red, PosterUrl: fan},
		{Id: "white", LogoUrl: white, Extra: map[string]string{"fanart_url": fan}},
		{Id: "sport", LogoUrl: red, PosterUrl: fan, Extra: map[string]string{"sport_cat": "calcio"}},
		{Id: "music", LogoUrl: red, PosterUrl: fan, MediaType: "music"},
	}}).(*gen.CatalogResponse)
	for i, want := range []int{6, 6, 0, 0, 0} {
		m := out.Items[i].LogoMeta
		if len(m.GetEdges()) != 3 || len(m.BackdropMean) != want || len(m.BackdropHigh) != want {
			t.Errorf("%s: %d edges, %d/%d cells, want 3 and %d", out.Items[i].Id, len(m.GetEdges()), len(m.BackdropMean), len(m.BackdropHigh), want)
		}
	}
	if m := out.Items[0].LogoMeta; m.BackdropMean[5] != 0.6 || m.Edges[0].LumMid != 0.12 {
		t.Errorf("meta = %v", m)
	}
	// A details page and La mia lista have the picture in a field of its own.
	for _, msg := range []interface{ GetLogoMeta() *gen.LogoMeta }{
		outbound(context.Background(), &gen.MovieDetails{LogoUrl: red, FanartUrl: fan}).(*gen.MovieDetails),
		outbound(context.Background(), &gen.MyListItem{LogoUrl: red, FanartUrl: fan}).(*gen.MyListItem),
	} {
		if len(msg.GetLogoMeta().GetBackdropMean()) != 6 {
			t.Errorf("%T without the backdrop", msg)
		}
	}
}
