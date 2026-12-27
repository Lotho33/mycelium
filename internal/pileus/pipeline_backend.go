package pileus

import (
	"context"

	"mycelium/internal/core"
	"mycelium/internal/engine"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// PipelineProvider is the unified abstraction over both Lua and gRPC plugins.
// It maps 1:1 to the MediaPipeline gRPC surface so that media_handler.go
// contains no plugin-type branching — every handler resolves the backend once
// and delegates to the returned PipelineProvider.
type PipelineProvider interface {
	// GetCatalog returns items for a named catalog (paged, 1-based).
	GetCatalog(ctx context.Context, catalogID string, page int) ([]*gen.CatalogItem, bool, error)

	// GetSearchFilters returns filter definitions; nil, nil for unsupported providers.
	GetSearchFilters(ctx context.Context) ([]*gen.SearchFilter, error)

	// Search returns items matching query and optional filters (paged, 1-based).
	Search(ctx context.Context, query string, page int, filters map[string]string) ([]*gen.CatalogItem, bool, error)

	// GetDetails returns full per-type metadata including typed details (oneof).
	GetDetails(ctx context.Context, mediaID string) (*gen.DetailsResponse, error)

	// Browse returns children of dirID (season directory, episode group, …).
	// Episodes are placed in BrowseResponse.Episodes; directories in Items.
	Browse(ctx context.Context, dirID string, page int) (*gen.BrowseResponse, error)

	// GetStreams returns available stream sources for a playable item.
	GetStreams(ctx context.Context, mediaID string) ([]*gen.StreamSource, error)

	// ResolveStream returns the raw stream URL + metadata.
	// HLS proxy rewriting is applied by the MediaHandler after this call.
	// extra carries the plugin's own fields, forwarded to the client as-is.
	// onProgress, if non-nil, is forwarded status updates the plugin emits while
	// still resolving (e.g. Lua plugins via mycelium.progress()); backends that
	// can't support it simply ignore it.
	ResolveStream(ctx context.Context, streamID string, onProgress engine.ProgressFunc) (*ResolvedStream, error)
}

// ResolvedStream is what a backend's ResolveStream returns.
type ResolvedStream struct {
	URL     string
	Headers map[string]string
	IsLive  bool
	Extra   map[string]string
	// Subtitles are external tracks the HLS proxy adds to the master playlist
	// (ignored for non-HLS streams and, unless Proxy is set, direct_stream
	// plugins).
	Subtitles []core.ExtSubtitle
	// Proxy sends this one stream through mycelium's proxy even though its
	// plugin is direct_stream: e.g. a transcode that needs subtitles injected,
	// next to an original file that must stay direct.
	Proxy bool
	// PerProfile: the plugin read something of the calling profile (a login, its
	// id) to get this link, so no other profile may be handed it. Set by the
	// resolve, never by the plugin.
	PerProfile bool
	// PerDevice: the plugin asked where the device is or what it can play
	// (client_remote, client_caps), so the link only suits devices alike.
	PerDevice bool
}

// skipProxy reports whether rs goes to the player as-is (see
// LuaManifest.DirectStream and ResolvedStream.Proxy).
func skipProxy(pluginID string, rs *ResolvedStream) bool {
	return !rs.Proxy && engine.LuaPlugins.ShouldSkipProxy(pluginID)
}

// lookupBackend returns the PipelineProvider for pluginID. All plugins are Lua.
func lookupBackend(pluginID string) (PipelineProvider, error) {
	// A plugin toggled off via SetRunEnabled reports !IsOperational, so a client
	// with a stale plugin list (or a direct GetCatalog/Search/Browse/GetStreams
	// call) is refused here rather than served from a "disabled" plugin.
	if !engine.LuaPlugins.IsOperational(pluginID) || !engine.LuaPlugins.Has(pluginID) {
		return nil, status.Errorf(codes.NotFound, "plugin %q not found or not ready", pluginID)
	}
	return &luaPipelineProvider{id: pluginID}, nil
}
