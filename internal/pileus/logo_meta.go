package pileus

import (
	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/protobuf/reflect/protoreflect"

	"mycelium/internal/logometa"
)

// Every message with a logo_url next to a logo_meta field (CatalogItem,
// MovieDetails, SeriesDetails, MyListItem) gets logo_meta filled from the
// core's measurements on the way out, so plugins don't analyse logos
// themselves. A logo not measured yet is queued and the field stays unset
// in this response. Filling is part of the outbound pass (server_urls.go):
// the logo job rides along that pass' walk as a hook on every message it
// enters, so a page is not walked a second time for it.

var logoMetaName = (&gen.LogoMeta{}).ProtoReflect().Descriptor().FullName()

func toProto(m logometa.Meta, b *logometa.Backdrop) *gen.LogoMeta {
	out := &gen.LogoMeta{
		Width:      int32(m.W),
		Height:     int32(m.H),
		LumLow:     m.Low,
		LumMid:     m.Mid,
		LumHigh:    m.High,
		DarkShare:  m.DarkShare,
		LightShare: m.LightShare,
		Coverage:   m.Coverage,
		Color:      m.Color,
		Halo:       m.Halo,
	}
	if m.Edges != nil {
		for _, e := range m.Edges {
			out.Edges = append(out.Edges, &gen.LogoEdge{
				LumLow: e.Low, LumMid: e.Mid, LumHigh: e.High, Share: e.Share, Outline: e.Outline,
			})
		}
	}
	if b != nil {
		out.BackdropMean, out.BackdropHigh = b.Mean[:], b.High[:]
	}
	return out
}

// backdropURL is the picture a TV home draws behind m's logo, chosen as the
// clients do (HomeHeroBackground, Vega's heroBackground): the plugin's fanart,
// the catalog's background, else the poster.
func backdropURL(m protoreflect.Message) string {
	fields := m.Descriptor().Fields()
	str := func(name protoreflect.Name) string {
		if fd := fields.ByName(name); fd != nil && fd.Kind() == protoreflect.StringKind {
			return m.Get(fd).String()
		}
		return ""
	}
	if u := str("fanart_url"); u != "" {
		return u
	}
	if fd := fields.ByName("extra"); fd != nil && fd.IsMap() {
		extra := m.Get(fd).Map()
		get := func(k string) string {
			if v := extra.Get(protoreflect.ValueOfString(k).MapKey()); v.IsValid() {
				return v.String()
			}
			return ""
		}
		for _, k := range []string{"fanart_url", "catalog_bg_url"} {
			if u := get(k); u != "" {
				return u
			}
		}
		if get("sport_cat") != "" {
			return ""
		}
	}
	switch str("media_type") {
	case "music", "podcast":
		return ""
	}
	return str("poster_url")
}

// logoOut reports whether m holds a logo the core has measured, and with
// write returns the write that sets its measurements on m. m is left alone
// otherwise: an unmeasured logo is queued by the Lookup and the field stays
// unset in this response.
func logoOut(m protoreflect.Message, write bool) (bool, func()) {
	fields := m.Descriptor().Fields()
	urlFD, metaFD := fields.ByName("logo_url"), fields.ByName("logo_meta")
	if urlFD == nil || metaFD == nil || urlFD.Kind() != protoreflect.StringKind ||
		metaFD.Message() == nil || metaFD.Message().FullName() != logoMetaName {
		return false, nil
	}
	u := m.Get(urlFD).String()
	if u == "" || m.Has(metaFD) {
		return false, nil
	}
	lm, ok := logometa.Lookup(u)
	if !ok {
		return false, nil
	}
	if !write {
		return true, nil
	}
	var backdrop *logometa.Backdrop
	if logometa.NeedsBackdrop(lm) {
		backdrop, _ = logometa.LookupBackdrop(backdropURL(m))
	}
	return true, func() {
		m.Set(metaFD, protoreflect.ValueOfMessage(toProto(lm, backdrop).ProtoReflect()))
	}
}
