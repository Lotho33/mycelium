package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"mycelium/internal/managers"
)

// Sharing this server's node with someone else's Tailscale account, through
// the Tailscale API (device invites). It needs an API access token of the
// tailnet's admin: an OAuth client can't create device invites (a share
// belongs to a user). The token is a server setting, never sent back to the
// dashboard (only whether one is set). Not available with a custom control
// server (Headscale has no device sharing).

const (
	remoteAPITokenKey = "remote_tailscale_api_token"
	tsAPITimeout      = 15 * time.Second
)

// tsAPIBase is the Tailscale API root (test seam).
var tsAPIBase = "https://api.tailscale.com/api/v2"

var errTSAuth = errors.New("token API di Tailscale non valido o scaduto: creane uno nuovo nella console (Settings → Keys)")

// tsAPIToken: the configured token (env first), "" when none.
func tsAPIToken() string {
	if v := strings.TrimSpace(firstEnv("MYCELIUM_REMOTE_API_TOKEN")); v != "" {
		return v
	}
	return strings.TrimSpace(managers.Settings.GetString(remoteAPITokenKey, ""))
}

func tsAPIDo(ctx context.Context, token, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, tsAPITimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, tsAPIBase+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("API di Tailscale non raggiungibile: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return errTSAuth
	case resp.StatusCode >= 300:
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Message == "" {
			e.Message = http.StatusText(resp.StatusCode)
		}
		return fmt.Errorf("API di Tailscale: %s (HTTP %d)", e.Message, resp.StatusCode)
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// tsNodeID: this server's node id — from the built-in node, else looked up
// by its Tailscale IPv4 (the machine's own Tailscale in use).
func tsNodeID(ctx context.Context, token string, s remoteStatusResponse) (string, error) {
	if s.NodeID != "" {
		return s.NodeID, nil
	}
	ip := s.IPv4
	if ip == "" && s.External != nil {
		ip = s.External.IPv4
	}
	if ip == "" {
		return "", errors.New("indirizzo Tailscale del server sconosciuto")
	}
	var out struct {
		Devices []struct {
			NodeID    string   `json:"nodeId"`
			Addresses []string `json:"addresses"`
		} `json:"devices"`
	}
	if err := tsAPIDo(ctx, token, http.MethodGet, "/tailnet/-/devices", nil, &out); err != nil {
		return "", err
	}
	for _, d := range out.Devices {
		for _, a := range d.Addresses {
			if a == ip && d.NodeID != "" {
				return d.NodeID, nil
			}
		}
	}
	return "", errors.New("questo server non risulta fra i dispositivi del token: il token è di un'altra tailnet?")
}

// tsCreateShare creates a single-use share invite for nodeID and returns
// its id and the link to send.
func tsCreateShare(ctx context.Context, token, nodeID string) (id, link string, err error) {
	var out []struct {
		ID        string `json:"id"`
		InviteURL string `json:"inviteUrl"`
	}
	body := []map[string]any{{"multiUse": false, "allowExitNode": false}}
	if err := tsAPIDo(ctx, token, http.MethodPost, "/device/"+nodeID+"/device-invites", body, &out); err != nil {
		return "", "", err
	}
	if len(out) == 0 || !strings.HasPrefix(out[0].InviteURL, "https://") {
		return "", "", errors.New("API di Tailscale: nessun link d'invito nella risposta")
	}
	return out[0].ID, out[0].InviteURL, nil
}

// tsDeleteShare deletes a share invite: it can't be accepted any more.
func tsDeleteShare(ctx context.Context, token, id string) error {
	return tsAPIDo(ctx, token, http.MethodDelete, "/device-invites/"+id, nil, nil)
}
