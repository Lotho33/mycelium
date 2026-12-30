package managers

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// pileus_invites: invitations to use this server's Pileus from another
// household device, sent as a link. An invite carries a pairing code that
// stays valid until it expires or is revoked and may pair several devices
// of the same person (phone, TV…); the device ids it paired are kept so a
// revoke can take them out too. share_url is what lets the guest reach the
// server (a link from the network provider, e.g. a Tailscale share link),
// given by the admin; the server only stores and repeats it.
const InvitesSchema = `
CREATE TABLE IF NOT EXISTS pileus_invites (
	code        TEXT PRIMARY KEY,
	label       TEXT NOT NULL DEFAULT '',
	share_url   TEXT NOT NULL DEFAULT '',
	share_id    TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	expires_at  INTEGER NOT NULL,
	revoked_at  INTEGER NOT NULL DEFAULT 0,
	devices     TEXT NOT NULL DEFAULT '[]'
);`

// InviteMaxDevices bounds the devices one invite may pair.
const InviteMaxDevices = 10

// Invite is one pileus_invites row.
type Invite struct {
	Code     string `json:"code"`
	Label    string `json:"label"`
	ShareURL string `json:"share_url"`
	// ShareID: the id of the share invite on the network provider when the
	// server created it itself (deleted with the invite), "" otherwise.
	ShareID   string   `json:"-"`
	CreatedAt int64    `json:"created_at"`
	ExpiresAt int64    `json:"expires_at"`
	RevokedAt int64    `json:"revoked_at"`
	Devices   []string `json:"devices"`
}

// Active reports whether the invite can still pair a device at now.
func (i Invite) Active(now time.Time) bool {
	return i.RevokedAt == 0 && now.Unix() < i.ExpiresAt && len(i.Devices) < InviteMaxDevices
}

// CreateInvite stores a new invite.
func (m *DBManager) CreateInvite(code, label, shareURL, shareID string, expiresAt time.Time) error {
	_, err := m.db.Exec(`INSERT INTO pileus_invites(code, label, share_url, share_id, created_at, expires_at)
		VALUES(?,?,?,?,?,?)`, code, label, shareURL, shareID, time.Now().Unix(), expiresAt.Unix())
	return err
}

func scanInvite(sc interface{ Scan(...any) error }) (Invite, error) {
	var i Invite
	var devices string
	if err := sc.Scan(&i.Code, &i.Label, &i.ShareURL, &i.ShareID, &i.CreatedAt, &i.ExpiresAt, &i.RevokedAt, &devices); err != nil {
		return i, err
	}
	_ = json.Unmarshal([]byte(devices), &i.Devices)
	if i.Devices == nil {
		i.Devices = []string{}
	}
	return i, nil
}

// ListInvites returns the invites, newest first; revoked or expired ones
// older than keep are left out.
func (m *DBManager) ListInvites(keep time.Duration) ([]Invite, error) {
	cut := time.Now().Add(-keep).Unix()
	rows, err := m.db.Query(`SELECT code, label, share_url, share_id, created_at, expires_at, revoked_at, devices
		FROM pileus_invites WHERE (revoked_at = 0 AND expires_at > ?) OR created_at > ?
		ORDER BY created_at DESC`, cut, cut)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		i, err := scanInvite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// GetInvite returns one invite (ok=false when there is none).
func (m *DBManager) GetInvite(code string) (Invite, bool, error) {
	i, err := scanInvite(m.db.QueryRow(`SELECT code, label, share_url, share_id, created_at, expires_at, revoked_at, devices
		FROM pileus_invites WHERE code = ?`, code))
	if err == sql.ErrNoRows {
		return i, false, nil
	}
	return i, err == nil, err
}

// RevokeInvite stops an invite from pairing more devices; it returns the
// invite as it was (its devices, its share id).
func (m *DBManager) RevokeInvite(code string) (Invite, bool, error) {
	i, ok, err := m.GetInvite(code)
	if err != nil || !ok {
		return i, ok, err
	}
	_, err = m.db.Exec(`UPDATE pileus_invites SET revoked_at = ? WHERE code = ? AND revoked_at = 0`, time.Now().Unix(), code)
	return i, true, err
}

// inviteMu serialises UseInvite: it reads the devices column of the invite and
// writes the whole column back, so two devices pairing the same invite at the
// same instant would each write their own list and the loser's pairing would
// be dropped silently — the UPDATE still affects one row, so both callers are
// told it worked, and the missing devices escape a ?devices=1 revoke and the
// InviteMaxDevices count. Pairings are rare and the scan is small, so one
// mutex for every invite is enough.
var inviteMu sync.Mutex

// UseInvite pairs deviceID with the invite whose code is candidate, when one
// is active: true when it did (the device is recorded on the invite). The
// comparison is constant-time per invite.
func (m *DBManager) UseInvite(candidate, deviceID string) bool {
	c := strings.ToUpper(strings.TrimSpace(candidate))
	if c == "" {
		return false
	}
	now := time.Now()
	inviteMu.Lock()
	defer inviteMu.Unlock()
	rows, err := m.db.Query(`SELECT code, label, share_url, share_id, created_at, expires_at, revoked_at, devices
		FROM pileus_invites WHERE revoked_at = 0 AND expires_at > ?`, now.Unix())
	if err != nil {
		return false
	}
	var hit *Invite
	for rows.Next() {
		i, err := scanInvite(rows)
		if err != nil {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(c), []byte(i.Code)) == 1 && hit == nil {
			cp := i
			hit = &cp
		}
	}
	rows.Close()
	// The query above already dropped the revoked and expired invites; Active()
	// is not used here because it also folds in the device cap, which bounds the
	// devices an invite may newly pair and not the ones it already carries: a
	// device re-installing on a full invite must still be re-paired.
	if hit == nil || hit.RevokedAt != 0 || now.Unix() >= hit.ExpiresAt {
		return false
	}
	for _, d := range hit.Devices {
		if d == deviceID {
			return true // the same device pairing again
		}
	}
	if len(hit.Devices) >= InviteMaxDevices {
		return false // the cap is full: only new devices are refused
	}
	devices, _ := json.Marshal(append(hit.Devices, deviceID))
	res, err := m.db.Exec(`UPDATE pileus_invites SET devices = ? WHERE code = ? AND revoked_at = 0`, string(devices), hit.Code)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}
