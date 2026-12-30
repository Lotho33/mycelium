package pileus

import (
	"context"
	"log"
	"net"
	"sort"
	"strings"
	"unicode/utf8"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"mycelium/internal/managers"
)

// Remote control (telecomando): see RemotePlayerState in media.proto and
// managers.RemoteHub. A Pileus TV app polls for commands; a phone on the same
// mycelium, from the home network only, sends them and follows the TV.

func remoteDeviceID(ctx context.Context) (string, error) {
	id, _ := ctx.Value(ctxKeyDeviceID{}).(string)
	if id == "" {
		return "", status.Error(codes.Unauthenticated, "dispositivo non abbinato")
	}
	return id, nil
}

// cgnat is 100.64.0.0/10, Tailscale's range (and ISPs' carrier-grade NAT):
// never "home".
var cgnat = func() *net.IPNet { _, n, _ := net.ParseCIDR("100.64.0.0/10"); return n }()

func homeIP(ip net.IP) bool {
	if ip == nil || cgnat.Contains(ip) {
		return false
	}
	return ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLoopback()
}

// localHostName: an address a client uses only from the home network — a
// private IP, a .local mDNS name or a bare host name (no dots).
func localHostName(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); ip != nil {
		return homeIP(ip)
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return strings.HasSuffix(host, ".local") || (host != "" && !strings.Contains(host, "."))
}

// tailnetV6 is Tailscale's IPv6 range.
var tailnetV6 = func() *net.IPNet { _, n, _ := net.ParseCIDR("fd7a:115c:a1e0::/48"); return n }()

func tailnetIP(ip net.IP) bool {
	return ip != nil && (cgnat.Contains(ip) || tailnetV6.Contains(ip))
}

// tailnetHostName: an address only a tailnet device dials — a tailnet IP, a
// MagicDNS name (*.ts.net) or its short form (no dots).
func tailnetHostName(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); ip != nil {
		return tailnetIP(ip)
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return strings.HasSuffix(host, ".ts.net") || (host != "" && !strings.Contains(host, "."))
}

// behindUntrustedProxy: the gRPC-web bridge saw a reverse proxy whose
// X-Forwarded-For it doesn't trust (grpcweb.go). peerIP is then the proxy's own
// address — private on a LAN, so homeIP says "home" whatever sits behind it —
// and the address the caller claims is the only thing left to judge: the caller
// wrote it. Fail closed rather than trust it.
func behindUntrustedProxy(ctx context.Context) bool {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return false
	}
	vs := md.Get(strings.ToLower(untrustedCallerHeader))
	return len(vs) > 0 && vs[0] != ""
}

// remoteTrusted: the caller may drive a TV — it is on the home network
// (a private address that reached the server at a local one) or on the
// owner's tailnet (a Tailscale address that dialed the server's tailnet
// address: Tailscale authenticated the device, typically the owner's phone,
// which reaches mycelium only that way). Not through a public domain (a
// reverse proxy anyone on the internet can reach), even at home behind
// split DNS: on the safe side. Nor behind a proxy the bridge cannot vouch for:
// there the address is the proxy's and the host is the caller's claim, so
// neither says anything about who is calling.
func remoteTrusted(ctx context.Context) bool {
	peer := net.ParseIP(peerIP(ctx))
	_, host := clientProxyBase(ctx)
	if homeIP(peer) && localHostName(host) && !behindUntrustedProxy(ctx) {
		return true
	}
	return tailnetIP(peer) && tailnetHostName(host)
}

func remoteDefaultLabel(platform string) string {
	switch platform {
	case "androidtv":
		return "Android TV"
	case "vega":
		return "Fire TV"
	case "tizen":
		return "Samsung TV"
	case "desktop":
		return "Computer"
	case "web":
		return "Browser"
	}
	return "TV"
}

func remoteLabel(deviceID, platform string) string {
	if l := deviceLabel(deviceID); l != "" {
		return l
	}
	return remoteDefaultLabel(platform)
}

func (h *MediaHandler) PollRemote(ctx context.Context, req *gen.PollRemoteRequest) (*gen.PollRemoteResponse, error) {
	deviceID, err := remoteDeviceID(ctx)
	if err != nil {
		return nil, err
	}
	cmds, seq := managers.RemoteHub.Poll(ctx, deviceID, profileIDFromCtx(ctx), req.GetPlatform(), req.GetNavigation(),
		req.GetAfterSeq(), req.GetState(), managers.RemotePollWait)
	return &gen.PollRemoteResponse{Commands: cmds, Seq: seq}, nil
}

func (h *MediaHandler) ReportRemoteState(ctx context.Context, req *gen.ReportRemoteStateRequest) (*gen.ReportRemoteStateResponse, error) {
	deviceID, err := remoteDeviceID(ctx)
	if err != nil {
		return nil, err
	}
	managers.RemoteHub.Report(deviceID, profileIDFromCtx(ctx), req.GetState())
	return &gen.ReportRemoteStateResponse{}, nil
}

func (h *MediaHandler) ListRemoteTargets(ctx context.Context, _ *gen.ListRemoteTargetsRequest) (*gen.ListRemoteTargetsResponse, error) {
	deviceID, err := remoteDeviceID(ctx)
	if err != nil {
		return nil, err
	}
	resp := &gen.ListRemoteTargetsResponse{Lan: remoteTrusted(ctx)}
	// By name, so the phone's list doesn't reshuffle with every poll.
	targets := managers.RemoteHub.Targets(deviceID, profileIDFromCtx(ctx))
	labels := make(map[string]string, len(targets))
	for _, t := range targets {
		labels[t.DeviceID] = remoteLabel(t.DeviceID, t.Platform)
	}
	sort.SliceStable(targets, func(i, j int) bool {
		return strings.ToLower(labels[targets[i].DeviceID]) < strings.ToLower(labels[targets[j].DeviceID])
	})
	for _, t := range targets {
		resp.Targets = append(resp.Targets, &gen.RemoteTarget{
			DeviceId:   t.DeviceID,
			Label:      labels[t.DeviceID],
			Platform:   t.Platform,
			State:      t.State,
			LastSeen:   t.LastSeen.Unix(),
			Navigation: t.Navigation,
			Access:     t.Access,
		})
	}
	return resp, nil
}

func (h *MediaHandler) SendRemoteCommand(ctx context.Context, req *gen.SendRemoteCommandRequest) (*gen.SendRemoteCommandResponse, error) {
	deviceID, err := remoteDeviceID(ctx)
	if err != nil {
		return nil, err
	}
	in := req.GetCommand()
	if in == nil || in.GetCmd() == nil {
		return &gen.SendRemoteCommandResponse{Reason: "empty"}, nil
	}
	if !remoteTrusted(ctx) {
		log.Printf("[pileus/remote] comando da %s rifiutato: non da rete di casa né Tailscale", deviceID)
		return &gen.SendRemoteCommandResponse{Reason: "not_lan"}, nil
	}
	// Identity from the caller's token, never from the request.
	cmd := &gen.RemoteCommand{
		FromDeviceId: deviceID,
		FromLabel:    remoteLabel(deviceID, ""),
		ProfileId:    profileIDFromCtx(ctx),
	}
	switch c := in.GetCmd().(type) {
	case *gen.RemoteCommand_Play:
		if !validRemotePlay(c.Play) {
			return &gen.SendRemoteCommandResponse{Reason: "empty"}, nil
		}
		cmd.Cmd = c
	case *gen.RemoteCommand_Action:
		cmd.Cmd = c
	case *gen.RemoteCommand_SeekTo:
		cmd.Cmd = c
	case *gen.RemoteCommand_SeekBy:
		cmd.Cmd = c
	case *gen.RemoteCommand_AudioId:
		cmd.Cmd = c
	case *gen.RemoteCommand_SubtitleId:
		cmd.Cmd = c
	case *gen.RemoteCommand_Text:
		c.Text = clip(c.Text, 256)
		cmd.Cmd = c
	default: // access_request included: only RequestRemoteAccess makes one
		return &gen.SendRemoteCommandResponse{Reason: "empty"}, nil
	}
	if reason := managers.RemoteHub.Send(deviceID, profileIDFromCtx(ctx), req.GetTargetDeviceId(), cmd); reason != "" {
		return &gen.SendRemoteCommandResponse{Reason: reason}, nil
	}
	return &gen.SendRemoteCommandResponse{Delivered: true}, nil
}

// clip cuts s to at most n bytes without splitting a rune: proto3 will not
// serialize a string that is not valid UTF-8, so a cut inside one would drop
// the whole command.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// validRemotePlay: a play command names a plugin and a source, and its
// strings stay within reasonable sizes (they are relayed as they are).
func validRemotePlay(p *gen.RemotePlay) bool {
	if p == nil || p.PluginId == "" || p.StreamId == "" {
		return false
	}
	for _, s := range []string{p.PluginId, p.StreamId, p.SourceLabel, p.ParentId,
		p.Title, p.ShowTitle, p.Poster, p.LiveMediaId, p.Backdrop} {
		if len(s) > 2048 {
			return false
		}
	}
	p.Plot = clip(p.Plot, 8192)
	return p.StartAt >= 0
}

func (h *MediaHandler) WatchRemoteState(ctx context.Context, req *gen.WatchRemoteStateRequest) (*gen.WatchRemoteStateResponse, error) {
	deviceID, err := remoteDeviceID(ctx)
	if err != nil {
		return nil, err
	}
	st, version, online, access := managers.RemoteHub.Watch(ctx, deviceID, profileIDFromCtx(ctx),
		req.GetTargetDeviceId(), req.GetAfterVersion(), managers.RemotePollWait)
	return &gen.WatchRemoteStateResponse{State: st, Version: version, Online: online, Access: access}, nil
}

// RequestRemoteAccess asks a TV on another profile to let this phone drive
// it: the TV shows who asks and answers with AnswerRemoteAccess.
func (h *MediaHandler) RequestRemoteAccess(ctx context.Context, req *gen.RequestRemoteAccessRequest) (*gen.RequestRemoteAccessResponse, error) {
	deviceID, err := remoteDeviceID(ctx)
	if err != nil {
		return nil, err
	}
	if !remoteTrusted(ctx) {
		return &gen.RequestRemoteAccessResponse{Reason: "not_lan"}, nil
	}
	profileID := profileIDFromCtx(ctx)
	cmd := &gen.RemoteCommand{
		FromDeviceId: deviceID,
		FromLabel:    remoteLabel(deviceID, ""),
		ProfileId:    profileID,
		Cmd: &gen.RemoteCommand_AccessRequest{AccessRequest: &gen.RemoteAccessRequest{
			FromProfileName: remoteProfileName(profileID),
		}},
	}
	access, reason := managers.RemoteHub.RequestAccess(deviceID, profileID, req.GetTargetDeviceId(), cmd)
	if reason == "" && access == gen.RemoteAccess_REMOTE_ACCESS_PENDING {
		log.Printf("[pileus/remote] %s chiede di comandare %s", deviceID, req.GetTargetDeviceId())
	}
	return &gen.RequestRemoteAccessResponse{Access: access, Reason: reason}, nil
}

// AnswerRemoteAccess is the TV's yes or no to a RemoteAccessRequest. The TV
// is the caller: its token names it, so only that TV can answer.
func (h *MediaHandler) AnswerRemoteAccess(ctx context.Context, req *gen.AnswerRemoteAccessRequest) (*gen.AnswerRemoteAccessResponse, error) {
	deviceID, err := remoteDeviceID(ctx)
	if err != nil {
		return nil, err
	}
	if !managers.RemoteHub.AnswerAccess(deviceID, req.GetFromDeviceId(), req.GetAllow()) {
		return nil, status.Error(codes.FailedPrecondition, "nessuna richiesta in attesa da questo dispositivo")
	}
	verb := "rifiuta"
	if req.GetAllow() {
		verb = "accetta"
	}
	log.Printf("[pileus/remote] %s %s il telecomando di %s", deviceID, verb, req.GetFromDeviceId())
	return &gen.AnswerRemoteAccessResponse{}, nil
}

// remoteProfileName is a profile's display name ("" when unknown).
func remoteProfileName(profileID string) string {
	if profileID == "" || managers.DB == nil {
		return ""
	}
	var name string
	if err := managers.DB.QueryRow(`SELECT name FROM pileus_profiles WHERE profile_id=?`, profileID).Scan(&name); err != nil {
		return ""
	}
	return name
}
