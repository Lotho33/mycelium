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

func toProto(m logometa.Meta) *gen.LogoMeta {
	return &gen.LogoMeta{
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
	return true, func() {
		m.Set(metaFD, protoreflect.ValueOfMessage(toProto(lm).ProtoReflect()))
	}
}
