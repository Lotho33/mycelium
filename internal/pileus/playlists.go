package pileus

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"sync"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"mycelium/internal/managers"
)

const (
	playlistMaxItems   = 3000
	playlistsPerOwner  = 300
	playlistNameLength = 100
)

// playlistMu makes read-change-write of a playlist's songs one step: the app
// and the dashboard can add to the same one.
var playlistMu sync.Mutex

func playlistItems(row managers.PlaylistRow) []*gen.CatalogItem {
	var p gen.Playlist
	if err := proto.Unmarshal(row.Items, &p); err != nil {
		log.Printf("[pileus/playlists] %s: %v", row.ID, err)
		return nil
	}
	return p.Items
}

// setPlaylistItems fills row from items: no duplicates, no entry without id.
func setPlaylistItems(row *managers.PlaylistRow, items []*gen.CatalogItem) error {
	seen := make(map[string]bool, len(items))
	kept := make([]*gen.CatalogItem, 0, len(items))
	row.CoverURL = ""
	for _, i := range items {
		if i.GetId() == "" || seen[i.Id] {
			continue
		}
		seen[i.Id] = true
		kept = append(kept, i)
		if row.CoverURL == "" {
			row.CoverURL = i.PosterUrl
		}
	}
	if len(kept) > playlistMaxItems {
		return status.Errorf(codes.ResourceExhausted, "una playlist può avere al massimo %d brani", playlistMaxItems)
	}
	b, err := proto.Marshal(&gen.Playlist{Items: kept})
	if err != nil {
		return err
	}
	row.Items, row.Count = b, int32(len(kept))
	return nil
}

func playlistName(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", status.Error(codes.InvalidArgument, "serve un nome")
	}
	if r := []rune(s); len(r) > playlistNameLength {
		s = string(r[:playlistNameLength])
	}
	return s, nil
}

// createPlaylist counts and writes under playlistMu like changePlaylist: the
// cap is read from what is stored, so two creations at once would both pass it.
func createPlaylist(owner, pluginID, name string, items []*gen.CatalogItem) (managers.PlaylistRow, error) {
	playlistMu.Lock()
	defer playlistMu.Unlock()
	row := managers.PlaylistRow{ID: newID(), OwnerID: owner, PluginID: pluginID}
	if pluginID == "" {
		return row, status.Error(codes.InvalidArgument, "plugin_id obbligatorio")
	}
	var err error
	if row.Name, err = playlistName(name); err != nil {
		return row, err
	}
	have, err := managers.DB.ListPlaylists(owner, "")
	if err != nil {
		return row, err
	}
	if len(have) >= playlistsPerOwner {
		return row, status.Errorf(codes.ResourceExhausted, "un profilo può avere al massimo %d playlist", playlistsPerOwner)
	}
	if err := setPlaylistItems(&row, items); err != nil {
		return row, err
	}
	return row, managers.DB.PutPlaylist(&row)
}

// changePlaylist loads a playlist, lets f change it and stores it. owner ""
// = the dashboard, which may change anybody's.
func changePlaylist(owner, id string, f func(*managers.PlaylistRow) error) (managers.PlaylistRow, error) {
	playlistMu.Lock()
	defer playlistMu.Unlock()
	row, err := loadPlaylist(owner, id)
	if err != nil {
		return row, err
	}
	if err := f(&row); err != nil {
		return row, err
	}
	return row, managers.DB.PutPlaylist(&row)
}

func loadPlaylist(owner, id string) (managers.PlaylistRow, error) {
	row, err := managers.DB.GetPlaylist(id)
	// Somebody else's is as good as missing.
	if errors.Is(err, sql.ErrNoRows) || err == nil && owner != "" && row.OwnerID != owner {
		return row, status.Error(codes.NotFound, "playlist non trovata")
	}
	return row, err
}

func deletePlaylistsForOwner(owner string) error {
	if owner == "" {
		return nil
	}
	forgetImports(owner)
	return managers.DB.DeletePlaylistsForOwner(owner)
}

// DeleteAllPlaylists: profiles wiped, factory reset.
func DeleteAllPlaylists() error {
	forgetImports("")
	return managers.DB.DeletePlaylistsForOwner("")
}

// ── RPC ──────────────────────────────────────────────────────────────────────

func playlistCard(row managers.PlaylistRow) *gen.Playlist {
	return &gen.Playlist{Id: row.ID, PluginId: row.PluginID, Name: row.Name,
		CoverUrl: row.CoverURL, Count: row.Count, UpdatedAt: row.UpdatedAt}
}

// playlistErr hides a database error behind a readable message.
func playlistErr(what string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	log.Printf("[pileus/playlists] %s: %v", what, err)
	return status.Error(codes.Internal, "operazione sulla playlist non riuscita")
}

func (h *MediaHandler) GetPlaylists(ctx context.Context, req *gen.PlaylistsRequest) (*gen.PlaylistsResponse, error) {
	owner, err := myListOwner(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := managers.DB.ListPlaylists(owner, req.PluginId)
	if err != nil {
		return nil, playlistErr("list", err)
	}
	out := &gen.PlaylistsResponse{}
	for _, r := range rows {
		out.Playlists = append(out.Playlists, playlistCard(r))
	}
	return out, nil
}

func (h *MediaHandler) GetPlaylist(ctx context.Context, req *gen.PlaylistRequest) (*gen.Playlist, error) {
	owner, err := myListOwner(ctx)
	if err != nil {
		return nil, err
	}
	row, err := loadPlaylist(owner, req.Id)
	if err != nil {
		return nil, playlistErr("get", err)
	}
	p := playlistCard(row)
	p.Items = playlistItems(row)
	return p, nil
}

func (h *MediaHandler) SavePlaylist(ctx context.Context, req *gen.SavePlaylistRequest) (*gen.Playlist, error) {
	owner, err := myListOwner(ctx)
	if err != nil {
		return nil, err
	}
	in := req.GetPlaylist()
	var row managers.PlaylistRow
	if in.GetId() == "" {
		row, err = createPlaylist(owner, in.GetPluginId(), in.GetName(), in.GetItems())
	} else {
		row, err = changePlaylist(owner, in.Id, func(r *managers.PlaylistRow) error {
			if in.Name != "" {
				name, err := playlistName(in.Name)
				if err != nil {
					return err
				}
				r.Name = name
			}
			if req.SetItems {
				return setPlaylistItems(r, in.Items)
			}
			return nil
		})
	}
	if err != nil {
		return nil, playlistErr("save", err)
	}
	return playlistCard(row), nil
}

func (h *MediaHandler) AddToPlaylist(ctx context.Context, req *gen.AddToPlaylistRequest) (*gen.AddToPlaylistResponse, error) {
	owner, err := myListOwner(ctx)
	if err != nil {
		return nil, err
	}
	var before int32
	row, err := changePlaylist(owner, req.Id, func(r *managers.PlaylistRow) error {
		before = r.Count
		return setPlaylistItems(r, append(playlistItems(*r), req.Items...))
	})
	if err != nil {
		return nil, playlistErr("add", err)
	}
	return &gen.AddToPlaylistResponse{Added: row.Count - before}, nil
}

func (h *MediaHandler) DeletePlaylist(ctx context.Context, req *gen.DeletePlaylistRequest) (*gen.DeletePlaylistResponse, error) {
	owner, err := myListOwner(ctx)
	if err != nil {
		return nil, err
	}
	// Under playlistMu like every other writer: an edit already in flight would
	// store the row back after the delete, since PutPlaylist is an upsert.
	playlistMu.Lock()
	defer playlistMu.Unlock()
	if _, err := loadPlaylist(owner, req.Id); err != nil {
		if status.Code(err) == codes.NotFound {
			return &gen.DeletePlaylistResponse{Ok: true}, nil
		}
		return nil, playlistErr("delete", err)
	}
	if err := managers.DB.DeletePlaylist(req.Id); err != nil {
		return nil, playlistErr("delete", err)
	}
	return &gen.DeletePlaylistResponse{Ok: true}, nil
}
