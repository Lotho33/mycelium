package api

import (
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"mycelium/internal/managers"
	"mycelium/internal/pileus"
)

// Household invites (managers/invites.go). The dashboard turns an invite into
// a message for a family member: the link that gives their Tailscale account
// access to this server (created here through the Tailscale API when a token
// is set, or pasted by the admin), where to get Pileus, and the server's
// address. The pairing code is not in the message: the admin gives it
// separately, so a forwarded message alone lets nobody in.

const (
	inviteDefaultDays = 7
	inviteMaxDays     = 30
	inviteListKeep    = 30 * 24 * time.Hour
)

// RegisterInviteRoutes wires the invite endpoints onto mux.
func RegisterInviteRoutes(mux *http.ServeMux) {
	auth := adminAuthMiddleware
	mux.HandleFunc("GET /admin/pileus/invites", auth(listInvites))
	mux.HandleFunc("POST /admin/pileus/invites", auth(createInvite))
	mux.HandleFunc("DELETE /admin/pileus/invites/{code}", auth(revokeInvite))
	mux.HandleFunc("GET /admin/pileus/invites/{code}/qr.svg", auth(inviteQR))
}

// inviteRemoteStatus is the remote access state the invites use (test seam).
var inviteRemoteStatus = remoteStatusSnapshot

// pileusDownloadsURL: the releases of the Pileus repo the web build comes
// from (native apps for Android, Windows, Linux).
func pileusDownloadsURL() string {
	repo := strings.TrimSpace(managers.Settings.GetString("pileus_web_repo", defaultPileusWebRepo))
	if owner, name, ok := strings.Cut(repo, "/"); !ok || owner == "" || name == "" {
		repo = defaultPileusWebRepo
	}
	return "https://github.com/" + repo + "/releases/latest"
}

// inviteAddress: the server's name on the private network (what a native app
// asks for), from the app URL when MagicDNS gave no name.
func inviteAddress(s remoteStatusResponse) string {
	if s.FQDN != "" {
		return s.FQDN
	}
	if s.External != nil && s.External.FQDN != "" {
		return s.External.FQDN
	}
	if u, err := url.Parse(s.AppURL); err == nil {
		return u.Host
	}
	return ""
}

type inviteView struct {
	managers.Invite
	Active bool `json:"active"`
}

func listInvites(w http.ResponseWriter, r *http.Request) {
	list, err := managers.DB.ListInvites(inviteListKeep)
	if err != nil {
		http.Error(w, "db error", http.StatusInternalServerError)
		return
	}
	s := inviteRemoteStatus()
	now := time.Now()
	out := make([]inviteView, 0, len(list))
	for _, inv := range list {
		out = append(out, inviteView{Invite: inv, Active: inv.Active(now)})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"invites":   out,
		"app_url":   s.AppURL,
		"address":   inviteAddress(s),
		"downloads": pileusDownloadsURL(),
		// Whether "Nuovo invito" creates the share link by itself.
		"auto_share": tsAPIToken() != "" && s.ControlURL == "",
	})
}

func createInvite(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Label    string `json:"label"`
		ShareURL string `json:"share_url"`
		Days     int    `json:"days"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
		http.Error(w, "JSON non valido", http.StatusBadRequest)
		return
	}
	s := inviteRemoteStatus()
	if s.AppURL == "" {
		http.Error(w, "attiva prima l'accesso da fuori casa: l'invito usa il suo indirizzo", http.StatusConflict)
		return
	}
	share := strings.TrimSpace(body.ShareURL)
	if share != "" {
		u, err := url.Parse(share)
		if err != nil || u.Scheme != "https" || u.Host == "" || len(share) > 2048 {
			http.Error(w, "il link di condivisione deve essere un indirizzo https", http.StatusBadRequest)
			return
		}
	}
	// No link given and a token set: the server shares its node itself.
	shareID := ""
	if token := tsAPIToken(); share == "" && token != "" && s.ControlURL == "" {
		nodeID, err := tsNodeID(r.Context(), token, s)
		if err == nil {
			shareID, share, err = tsCreateShare(r.Context(), token, nodeID)
		}
		if err != nil {
			log.Printf("[invites] condivisione Tailscale: %v", err)
			http.Error(w, "condivisione non creata: "+err.Error(), http.StatusBadGateway)
			return
		}
	}
	days := body.Days
	if days <= 0 {
		days = inviteDefaultDays
	}
	days = min(days, inviteMaxDays)
	label := strings.TrimSpace(body.Label)
	if len([]rune(label)) > 40 {
		label = string([]rune(label)[:40])
	}
	inv := managers.Invite{Code: pileus.NewInviteCode(), Label: label, ShareURL: share, ShareID: shareID,
		ExpiresAt: time.Now().Add(time.Duration(days) * 24 * time.Hour).Unix()}
	if err := managers.DB.CreateInvite(inv.Code, inv.Label, inv.ShareURL, inv.ShareID, time.Unix(inv.ExpiresAt, 0)); err != nil {
		// The row is the only copy of the share id: without it nothing can
		// delete the share the API just created, so try it here (best-effort).
		if shareID != "" {
			if token := tsAPIToken(); token != "" {
				if err := tsDeleteShare(r.Context(), token, shareID); err != nil {
					log.Printf("[invites] condivisione Tailscale %s non eliminata: %v", shareID, err)
				}
			}
		}
		http.Error(w, "db error", http.StatusInternalServerError)
		return
	}
	inv.CreatedAt, inv.Devices = time.Now().Unix(), []string{}
	writeJSON(w, http.StatusOK, inviteView{Invite: inv, Active: true})
}

// DELETE /admin/pileus/invites/{code}[?devices=1]: no more pairings, and the
// share link the server created can't be accepted any more; with devices=1
// the devices it paired are revoked too.
func revokeInvite(w http.ResponseWriter, r *http.Request) {
	inv, ok, err := managers.DB.RevokeInvite(r.PathValue("code"))
	if err != nil {
		http.Error(w, "db error", http.StatusInternalServerError)
		return
	}
	if !ok {
		http.Error(w, "invito non trovato", http.StatusNotFound)
		return
	}
	shareDeleted := false
	if token := tsAPIToken(); inv.ShareID != "" && token != "" {
		if err := tsDeleteShare(r.Context(), token, inv.ShareID); err != nil {
			log.Printf("[invites] condivisione Tailscale %s non eliminata: %v", inv.ShareID, err)
		} else {
			shareDeleted = true
		}
	}
	revoked := 0
	if r.URL.Query().Get("devices") == "1" {
		for _, d := range inv.Devices {
			if pileus.RevokeDevice(d) == nil {
				revoked++
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "devices_revoked": revoked, "share_deleted": shareDeleted})
}

// inviteQR: the share link as a QR, to open on the other person's phone (the
// app address when there is no share link).
func inviteQR(w http.ResponseWriter, r *http.Request) {
	inv, ok, err := managers.DB.GetInvite(r.PathValue("code"))
	if err != nil || !ok || !inv.Active(time.Now()) {
		http.Error(w, "invito non trovato", http.StatusNotFound)
		return
	}
	text := inv.ShareURL
	if text == "" {
		text = inviteRemoteStatus().AppURL
	}
	if text == "" {
		http.Error(w, "niente da mostrare", http.StatusConflict)
		return
	}
	svg, err := qrSVG(text)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(svg)
}
