package managers

import (
	"database/sql"
	"time"
)

// PlaylistsSchema: the playlists each profile made or imported. owner_id
// follows my_list's rule (profile, or device without one). items is a
// marshalled gen.Playlist holding only the songs: always read and written
// whole, by internal/pileus. playlist_imports keeps the imports started from
// the dashboard, as JSON, so one survives a restart.
const PlaylistsSchema = `
CREATE TABLE IF NOT EXISTS playlists (
	id         TEXT PRIMARY KEY,
	owner_id   TEXT NOT NULL,
	plugin_id  TEXT NOT NULL,
	name       TEXT NOT NULL,
	cover_url  TEXT NOT NULL DEFAULT '',
	count      INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL,
	items      BLOB
);
CREATE INDEX IF NOT EXISTS idx_playlists_owner ON playlists(owner_id, plugin_id);
CREATE TABLE IF NOT EXISTS playlist_imports (
	id         TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL,
	job        BLOB NOT NULL
);`

// PlaylistRow is one playlists row; Items only where noted.
type PlaylistRow struct {
	ID, OwnerID, PluginID, Name, CoverURL string
	Count                                 int32
	UpdatedAt                             int64
	Items                                 []byte
}

// ListPlaylists returns owner's playlists without their songs, last changed
// first. Empty owner or pluginID = any.
func (m *DBManager) ListPlaylists(owner, pluginID string) ([]PlaylistRow, error) {
	rows, err := m.db.Query(`SELECT id, owner_id, plugin_id, name, cover_url, count, updated_at
		FROM playlists WHERE (?1 = '' OR owner_id = ?1) AND (?2 = '' OR plugin_id = ?2)
		ORDER BY updated_at DESC, rowid DESC`, owner, pluginID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PlaylistRow
	for rows.Next() {
		var p PlaylistRow
		if err := rows.Scan(&p.ID, &p.OwnerID, &p.PluginID, &p.Name, &p.CoverURL, &p.Count, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetPlaylist returns one playlist with its songs; sql.ErrNoRows if missing.
func (m *DBManager) GetPlaylist(id string) (PlaylistRow, error) {
	var p PlaylistRow
	err := m.db.QueryRow(`SELECT id, owner_id, plugin_id, name, cover_url, count, updated_at, items
		FROM playlists WHERE id = ?`, id).Scan(&p.ID, &p.OwnerID, &p.PluginID, &p.Name,
		&p.CoverURL, &p.Count, &p.UpdatedAt, &p.Items)
	return p, err
}

// PutPlaylist inserts or replaces p, stamping UpdatedAt.
func (m *DBManager) PutPlaylist(p *PlaylistRow) error {
	p.UpdatedAt = time.Now().Unix()
	_, err := m.db.Exec(`INSERT INTO playlists(id, owner_id, plugin_id, name, cover_url, count, updated_at, items)
		VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, cover_url=excluded.cover_url,
			count=excluded.count, updated_at=excluded.updated_at, items=excluded.items`,
		p.ID, p.OwnerID, p.PluginID, p.Name, p.CoverURL, p.Count, p.UpdatedAt, p.Items)
	return err
}

func (m *DBManager) DeletePlaylist(id string) error {
	_, err := m.db.Exec(`DELETE FROM playlists WHERE id = ?`, id)
	return err
}

// DeletePlaylistsForOwner removes a profile's playlists; "" = everybody's.
func (m *DBManager) DeletePlaylistsForOwner(owner string) error {
	_, err := m.db.Exec(`DELETE FROM playlists WHERE ?1 = '' OR owner_id = ?1`, owner)
	return err
}

func (m *DBManager) PutPlaylistImport(id string, createdAt int64, job []byte) error {
	_, err := m.db.Exec(`INSERT INTO playlist_imports(id, created_at, job) VALUES(?,?,?)
		ON CONFLICT(id) DO UPDATE SET job=excluded.job`, id, createdAt, job)
	return err
}

func (m *DBManager) DeletePlaylistImport(id string) error {
	_, err := m.db.Exec(`DELETE FROM playlist_imports WHERE id = ?`, id)
	return err
}

// ListPlaylistImports returns the stored imports, oldest first.
func (m *DBManager) ListPlaylistImports() ([][]byte, error) {
	rows, err := m.db.Query(`SELECT job FROM playlist_imports ORDER BY created_at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]byte
	for rows.Next() {
		var b sql.RawBytes
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		out = append(out, append([]byte(nil), b...))
	}
	return out, rows.Err()
}
