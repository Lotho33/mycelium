package pileus

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"mycelium/internal/managers"

	gen "github.com/Lotho33/stipes-sdk/sdk/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	_ "modernc.org/sqlite"
)

// Remote-control RPC coverage: the handlers in remote_handler.go called the
// way the gRPC server does — with the authenticated device, the active
// profile and the caller's address in the context — against the process-wide
// managers.RemoteHub. No network, no sleeps: long polls are ended with an
// already-cancelled context, which the hub honours immediately.

// remoteCtx builds a caller context: the authenticated device ("" = none),
// the active profile, and the peer address plus x-http-host hint that
// remoteTrusted judges by.
func remoteCtx(deviceID, profileID, peerAddr, httpHost string) context.Context {
	ctx := context.Background()
	if deviceID != "" {
		ctx = context.WithValue(ctx, ctxKeyDeviceID{}, deviceID)
	}
	if profileID != "" {
		ctx = context.WithValue(ctx, ctxKeyProfileID{}, profileID)
	}
	if peerAddr != "" {
		ctx = peer.NewContext(ctx, &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP(peerAddr), Port: 50052}})
	}
	if httpHost != "" {
		ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("x-http-host", httpHost))
	}
	return ctx
}

// lanCtx / tailnetCtx / publicCtx are remoteCtx presets for the three kinds
// of caller remoteTrusted knows: home network, tailnet, the internet.
func lanCtx(deviceID, profileID string) context.Context {
	return remoteCtx(deviceID, profileID, "10.0.0.5", "10.0.0.5:8000")
}

func tailnetCtx(deviceID, profileID string) context.Context {
	return remoteCtx(deviceID, profileID, "100.101.102.103", "mycelium.tail1234.ts.net")
}

func publicCtx(deviceID, profileID string) context.Context {
	return remoteCtx(deviceID, profileID, "8.8.8.8", "demo.example.com:443")
}

// forgetDevices drops the test's devices from the process-wide hub at the
// end of the test: the hub is global state, tests must not leak into each
// other (or into later -count runs).
func forgetDevices(t *testing.T, deviceIDs ...string) {
	t.Cleanup(func() {
		for _, id := range deviceIDs {
			managers.RemoteHub.Forget(id)
		}
	})
}

// cancelledCtx returns a context that is already done: Poll and Watch end
// their select at once instead of waiting out RemotePollWait.
func cancelledCtx(deviceID, profileID string) context.Context {
	ctx, cancel := context.WithCancel(remoteCtx(deviceID, profileID, "", ""))
	cancel()
	return ctx
}

// pollOnce marks a TV online and records its platform without waiting for
// commands (the cancelled context ends the poll after the first pass).
func pollOnce(t *testing.T, h *MediaHandler, device, platform string, navigation bool) {
	t.Helper()
	if _, err := h.PollRemote(cancelledCtx(device, ""), &gen.PollRemoteRequest{
		Platform:   platform,
		Navigation: navigation,
	}); err != nil {
		t.Fatalf("PollRemote(%s): %v", device, err)
	}
}

// remoteTestSchema mirrors the columns remoteProfileName and deviceLabel
// touch (the production schema lives in internal/managers/database.go).
const remoteTestSchema = `
CREATE TABLE pileus_profiles (
	profile_id TEXT PRIMARY KEY,
	name       TEXT NOT NULL
);
CREATE TABLE pileus_devices (
	device_id TEXT PRIMARY KEY,
	label     TEXT NOT NULL DEFAULT ''
);`

func setupRemoteTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(remoteTestSchema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	prev := managers.DB
	managers.DB = managers.NewDBManager(db)
	t.Cleanup(func() {
		db.Close()
		managers.DB = prev
	})
	return db
}

func TestRemoteHandlersRejectUnauthenticated(t *testing.T) {
	h := NewMediaHandler()
	// A trusted-looking address, but no device id: the token decides.
	ctx := remoteCtx("", "", "10.0.0.5", "10.0.0.5:8000")
	calls := []struct {
		name string
		call func() error
	}{
		{"PollRemote", func() error { _, err := h.PollRemote(ctx, &gen.PollRemoteRequest{}); return err }},
		{"ReportRemoteState", func() error { _, err := h.ReportRemoteState(ctx, &gen.ReportRemoteStateRequest{}); return err }},
		{"ListRemoteTargets", func() error { _, err := h.ListRemoteTargets(ctx, &gen.ListRemoteTargetsRequest{}); return err }},
		{"SendRemoteCommand", func() error { _, err := h.SendRemoteCommand(ctx, &gen.SendRemoteCommandRequest{}); return err }},
		{"WatchRemoteState", func() error { _, err := h.WatchRemoteState(ctx, &gen.WatchRemoteStateRequest{}); return err }},
		{"RequestRemoteAccess", func() error { _, err := h.RequestRemoteAccess(ctx, &gen.RequestRemoteAccessRequest{}); return err }},
		{"AnswerRemoteAccess", func() error { _, err := h.AnswerRemoteAccess(ctx, &gen.AnswerRemoteAccessRequest{}); return err }},
	}
	for _, c := range calls {
		if err := c.call(); status.Code(err) != codes.Unauthenticated {
			t.Errorf("%s without a device id: got %v, want Unauthenticated", c.name, err)
		}
	}
}

func TestRemotePollDeliversQueuedCommands(t *testing.T) {
	h := NewMediaHandler()
	// The hub keeps a TV's command counter even once it is forgotten, so the TV
	// needs a name of its own per run or a second one (-count) starts past 1.
	phone, tv, watcher := "rt-poll-phone", fmt.Sprintf("rt-poll-tv-%d", time.Now().UnixNano()), "rt-poll-watcher"
	forgetDevices(t, phone, tv, watcher)
	pollOnce(t, h, tv, "androidtv", false) // the TV is online, as a polling TV always is

	// The phone queues two commands on the TV (picker profile: open access).
	resp, err := h.SendRemoteCommand(lanCtx(phone, "p-phone"), &gen.SendRemoteCommandRequest{
		TargetDeviceId: tv,
		Command: &gen.RemoteCommand{Cmd: &gen.RemoteCommand_Play{Play: &gen.RemotePlay{
			PluginId: "au", StreamId: "ep::1", StartAt: 5,
		}}},
	})
	if err != nil || !resp.GetDelivered() {
		t.Fatalf("SendRemoteCommand: delivered=%v reason=%q err=%v", resp.GetDelivered(), resp.GetReason(), err)
	}
	if _, err := h.SendRemoteCommand(lanCtx(phone, "p-phone"), &gen.SendRemoteCommandRequest{
		TargetDeviceId: tv,
		Command:        &gen.RemoteCommand{Cmd: &gen.RemoteCommand_SeekBy{SeekBy: 30}},
	}); err != nil {
		t.Fatalf("SendRemoteCommand seek: %v", err)
	}

	// The TV's poll picks them up, piggy-backing its state.
	poll, err := h.PollRemote(remoteCtx(tv, "", "", ""), &gen.PollRemoteRequest{
		Platform:   "androidtv",
		Navigation: true,
		State:      &gen.RemotePlayerState{ProfileName: "LIVING", Title: "Something"},
	})
	if err != nil {
		t.Fatalf("PollRemote: %v", err)
	}
	if len(poll.Commands) != 2 {
		t.Fatalf("expected 2 commands, got %d", len(poll.Commands))
	}
	if poll.Seq != 2 {
		t.Errorf("seq = %d, want 2", poll.Seq)
	}
	play := poll.Commands[0]
	if play.GetSeq() != 1 || play.GetFromDeviceId() != phone || play.GetProfileId() != "p-phone" || play.GetFromLabel() != "TV" {
		t.Errorf("command identity: seq=%d from=%q profile=%q label=%q, want 1/%s/p-phone/TV",
			play.GetSeq(), play.GetFromDeviceId(), play.GetProfileId(), play.GetFromLabel(), phone)
	}
	if got := play.GetPlay().GetStreamId(); got != "ep::1" {
		t.Errorf("play stream = %q, want ep::1", got)
	}
	if seek := poll.Commands[1].GetSeekBy(); seek != 30 {
		t.Errorf("seek_by = %v, want 30", seek)
	}

	// Handled commands are not repeated; an empty poll ends with the context.
	again, err := h.PollRemote(cancelledCtx(tv, ""), &gen.PollRemoteRequest{AfterSeq: 2})
	if err != nil {
		t.Fatalf("PollRemote after seq: %v", err)
	}
	if len(again.Commands) != 0 || again.Seq != 2 {
		t.Errorf("empty poll: commands=%d seq=%d, want 0 and 2", len(again.Commands), again.Seq)
	}

	// The piggy-backed state is visible to a watcher (TV on the picker: OPEN).
	watch, err := h.WatchRemoteState(lanCtx(watcher, ""), &gen.WatchRemoteStateRequest{TargetDeviceId: tv})
	if err != nil {
		t.Fatalf("WatchRemoteState: %v", err)
	}
	if watch.GetState().GetTitle() != "Something" || !watch.GetOnline() || watch.GetAccess() != gen.RemoteAccess_REMOTE_ACCESS_OPEN {
		t.Errorf("watch: state=%+v online=%v access=%v", watch.GetState(), watch.GetOnline(), watch.GetAccess())
	}
}

func TestRemoteReportStateAndWatchAccess(t *testing.T) {
	h := NewMediaHandler()
	tv, sameProfile, otherProfile, stranger := "rt-rep-tv", "rt-rep-same", "rt-rep-other", "rt-rep-stranger"
	forgetDevices(t, tv, sameProfile, otherProfile, stranger)

	reported, err := h.ReportRemoteState(remoteCtx(tv, "p-kids", "", ""), &gen.ReportRemoteStateRequest{
		State: &gen.RemotePlayerState{ProfileName: "KIDS", Title: "Cartoons", Position: 42},
	})
	if err != nil || reported == nil {
		t.Fatalf("ReportRemoteState: resp=%+v err=%v", reported, err)
	}

	// The TV is on another profile: a phone without it sees only the name.
	locked, err := h.WatchRemoteState(remoteCtx(otherProfile, "", "", ""), &gen.WatchRemoteStateRequest{TargetDeviceId: tv})
	if err != nil {
		t.Fatalf("WatchRemoteState locked: %v", err)
	}
	if locked.GetAccess() != gen.RemoteAccess_REMOTE_ACCESS_LOCKED {
		t.Errorf("access = %v, want LOCKED", locked.GetAccess())
	}
	if got := locked.GetState().GetProfileName(); got != "KIDS" {
		t.Errorf("visible profile name = %q, want KIDS", got)
	}
	if locked.GetState().GetTitle() != "" {
		t.Errorf("locked watcher sees title %q, want empty", locked.GetState().GetTitle())
	}
	if !locked.GetOnline() || locked.GetVersion() == 0 {
		t.Errorf("online=%v version=%d, want online with a version", locked.GetOnline(), locked.GetVersion())
	}

	// On the TV's profile: everything, position included.
	open, err := h.WatchRemoteState(remoteCtx(sameProfile, "p-kids", "", ""), &gen.WatchRemoteStateRequest{TargetDeviceId: tv})
	if err != nil {
		t.Fatalf("WatchRemoteState open: %v", err)
	}
	if open.GetAccess() != gen.RemoteAccess_REMOTE_ACCESS_OPEN {
		t.Errorf("access = %v, want OPEN", open.GetAccess())
	}
	if open.GetState().GetTitle() != "Cartoons" || open.GetState().GetPosition() != 42 {
		t.Errorf("open watcher state: %+v", open.GetState())
	}

	// Waiting on the current version ends when the context does.
	wait, err := h.WatchRemoteState(cancelledCtx(sameProfile, "p-kids"), &gen.WatchRemoteStateRequest{
		TargetDeviceId: tv,
		AfterVersion:   open.GetVersion(),
	})
	if err != nil {
		t.Fatalf("WatchRemoteState wait: %v", err)
	}
	if wait.GetVersion() != open.GetVersion() || !wait.GetOnline() {
		t.Errorf("waited watch: version=%d online=%v, want %d and online", wait.GetVersion(), wait.GetOnline(), open.GetVersion())
	}

	// An unknown TV answers at once, offline and unspecified.
	none, err := h.WatchRemoteState(remoteCtx(stranger, "", "", ""), &gen.WatchRemoteStateRequest{TargetDeviceId: "rt-rep-ghost"})
	if err != nil {
		t.Fatalf("WatchRemoteState unknown: %v", err)
	}
	if none.GetState() != nil || none.GetOnline() || none.GetAccess() != gen.RemoteAccess_REMOTE_ACCESS_UNSPECIFIED {
		t.Errorf("unknown target: state=%+v online=%v access=%v", none.GetState(), none.GetOnline(), none.GetAccess())
	}
}

func TestRemoteListRemoteTargets(t *testing.T) {
	h := NewMediaHandler()
	tvA, tvB, tvC, viewer := "rt-list-a", "rt-list-b", "rt-list-c", "rt-list-viewer"
	forgetDevices(t, tvA, tvB, tvC, viewer)

	pollOnce(t, h, tvA, "androidtv", true)
	pollOnce(t, h, tvB, "vega", false)
	pollOnce(t, h, tvC, "tizen", true)

	list, err := h.ListRemoteTargets(lanCtx(viewer, ""), &gen.ListRemoteTargetsRequest{})
	if err != nil {
		t.Fatalf("ListRemoteTargets: %v", err)
	}
	if !list.GetLan() {
		t.Error("lan = false for a home-network caller")
	}
	// The hub is process-wide and another test may leave a device online:
	// check the test's own devices, not the total count. The list is sorted
	// by label (case-insensitive), so the test's devices keep their label
	// order (Android TV < Fire TV < Samsung TV) among whatever else is there.
	byID := make(map[string]*gen.RemoteTarget, len(list.Targets))
	at := make(map[string]int, len(list.Targets))
	for i, got := range list.Targets {
		byID[got.GetDeviceId()] = got
		at[got.GetDeviceId()] = i
	}
	if _, ok := byID[viewer]; ok {
		t.Error("caller listed itself")
	}
	want := []struct {
		id, label, platform string
		navigation          bool
	}{
		{tvA, "Android TV", "androidtv", true},
		{tvB, "Fire TV", "vega", false},
		{tvC, "Samsung TV", "tizen", true},
	}
	prevID, prevAt := "", -1
	for _, w := range want {
		got, ok := byID[w.id]
		if !ok {
			t.Errorf("target %s not listed", w.id)
			continue
		}
		if got.GetLabel() != w.label {
			t.Errorf("target %s label = %q, want %q", w.id, got.GetLabel(), w.label)
		}
		if got.GetPlatform() != w.platform {
			t.Errorf("target %s platform = %q, want %q", w.id, got.GetPlatform(), w.platform)
		}
		if got.GetNavigation() != w.navigation {
			t.Errorf("target %s navigation = %v, want %v", w.id, got.GetNavigation(), w.navigation)
		}
		if got.GetLastSeen() <= 0 {
			t.Errorf("target %s last_seen not set", w.id)
		}
		if got.GetAccess() != gen.RemoteAccess_REMOTE_ACCESS_OPEN {
			t.Errorf("target %s access = %v, want OPEN", w.id, got.GetAccess())
		}
		if prevAt >= 0 && at[w.id] < prevAt {
			t.Errorf("target %s out of label order, before %s", w.id, prevID)
		}
		prevID, prevAt = w.id, at[w.id]
	}

	// The lan flag follows the caller's address, not the TVs'.
	publicList, err := h.ListRemoteTargets(publicCtx(viewer, ""), &gen.ListRemoteTargetsRequest{})
	if err != nil || publicList.GetLan() {
		t.Errorf("public caller: lan=%v err=%v, want false", publicList.GetLan(), err)
	}
	tailnetList, err := h.ListRemoteTargets(tailnetCtx(viewer, ""), &gen.ListRemoteTargetsRequest{})
	if err != nil || !tailnetList.GetLan() {
		t.Errorf("tailnet caller: lan=%v err=%v, want true", tailnetList.GetLan(), err)
	}
}

func TestRemoteListRemoteTargetsUsesDeviceLabels(t *testing.T) {
	h := NewMediaHandler()
	db := setupRemoteTestDB(t)
	tvLabelled, tvPlain, viewer := "rt-lbl-tv1", "rt-lbl-tv2", "rt-lbl-viewer"
	forgetDevices(t, tvLabelled, tvPlain, viewer)
	if _, err := db.Exec(`INSERT INTO pileus_devices (device_id, label) VALUES (?, ?)`, tvLabelled, "Zebra TV"); err != nil {
		t.Fatalf("insert device label: %v", err)
	}
	pollOnce(t, h, tvLabelled, "androidtv", false)
	pollOnce(t, h, tvPlain, "vega", false)

	list, err := h.ListRemoteTargets(lanCtx(viewer, ""), &gen.ListRemoteTargetsRequest{})
	if err != nil {
		t.Fatalf("ListRemoteTargets: %v", err)
	}
	if len(list.Targets) != 2 {
		t.Fatalf("targets = %d, want 2", len(list.Targets))
	}
	// The dashboard label wins over the platform default, and sorts with it:
	// "Fire TV" < "Zebra TV".
	if list.Targets[0].GetLabel() != "Fire TV" || list.Targets[0].GetDeviceId() != tvPlain {
		t.Errorf("first target = %q (%s), want Fire TV (%s)", list.Targets[0].GetLabel(), list.Targets[0].GetDeviceId(), tvPlain)
	}
	if list.Targets[1].GetLabel() != "Zebra TV" || list.Targets[1].GetDeviceId() != tvLabelled {
		t.Errorf("second target = %q (%s), want Zebra TV (%s)", list.Targets[1].GetLabel(), list.Targets[1].GetDeviceId(), tvLabelled)
	}
}

func TestRemoteSendRemoteCommandValidation(t *testing.T) {
	h := NewMediaHandler()
	phone, tv, tvOtherProfile := "rt-send-phone", "rt-send-tv", "rt-send-tv2"
	forgetDevices(t, phone, tv, tvOtherProfile)
	pollOnce(t, h, tv, "androidtv", false)

	validPlay := func() *gen.RemoteCommand {
		return &gen.RemoteCommand{Cmd: &gen.RemoteCommand_Play{Play: &gen.RemotePlay{PluginId: "au", StreamId: "ep::1"}}}
	}
	send := func(ctx context.Context, req *gen.SendRemoteCommandRequest) *gen.SendRemoteCommandResponse {
		t.Helper()
		resp, err := h.SendRemoteCommand(ctx, req)
		if err != nil {
			t.Fatalf("SendRemoteCommand: %v", err)
		}
		return resp
	}

	cases := []struct {
		name   string
		ctx    context.Context
		req    *gen.SendRemoteCommandRequest
		reason string
	}{
		{"nil command", lanCtx(phone, "p1"),
			&gen.SendRemoteCommandRequest{TargetDeviceId: tv}, "empty"},
		{"empty oneof", lanCtx(phone, "p1"),
			&gen.SendRemoteCommandRequest{TargetDeviceId: tv, Command: &gen.RemoteCommand{}}, "empty"},
		{"play without a source", lanCtx(phone, "p1"),
			&gen.SendRemoteCommandRequest{TargetDeviceId: tv, Command: &gen.RemoteCommand{Cmd: &gen.RemoteCommand_Play{Play: &gen.RemotePlay{PluginId: "au"}}}}, "empty"},
		{"access request relayed by nobody", lanCtx(phone, "p1"),
			&gen.SendRemoteCommandRequest{TargetDeviceId: tv, Command: &gen.RemoteCommand{Cmd: &gen.RemoteCommand_AccessRequest{AccessRequest: &gen.RemoteAccessRequest{}}}}, "empty"},
		{"not from home or tailnet", publicCtx(phone, "p1"),
			&gen.SendRemoteCommandRequest{TargetDeviceId: tv, Command: validPlay()}, "not_lan"},
		{"self", lanCtx(phone, "p1"),
			&gen.SendRemoteCommandRequest{TargetDeviceId: phone, Command: validPlay()}, "self"},
		{"offline target", lanCtx(phone, "p1"),
			&gen.SendRemoteCommandRequest{TargetDeviceId: "rt-send-ghost", Command: validPlay()}, "offline"},
	}
	for _, c := range cases {
		resp := send(c.ctx, c.req)
		if resp.GetDelivered() || resp.GetReason() != c.reason {
			t.Errorf("%s: delivered=%v reason=%q, want %q", c.name, resp.GetDelivered(), resp.GetReason(), c.reason)
		}
	}
	// The refused "not from home" command never reached the TV.
	if got, err := h.PollRemote(cancelledCtx(tv, ""), &gen.PollRemoteRequest{}); err != nil || len(got.Commands) != 0 {
		t.Errorf("refused command queued: commands=%d err=%v", len(got.Commands), err)
	}

	// A TV on another profile: the phone must request access first.
	if _, err := h.ReportRemoteState(remoteCtx(tvOtherProfile, "p2", "", ""), &gen.ReportRemoteStateRequest{}); err != nil {
		t.Fatalf("ReportRemoteState: %v", err)
	}
	if resp := send(lanCtx(phone, "p1"), &gen.SendRemoteCommandRequest{
		TargetDeviceId: tvOtherProfile, Command: validPlay(),
	}); resp.GetReason() != "not_allowed" {
		t.Errorf("other-profile target: reason=%q, want not_allowed", resp.GetReason())
	}

	// Valid commands are delivered, with caps applied: text 256 bytes, plot 8192.
	text := strings.Repeat("x", 300)
	if resp := send(lanCtx(phone, "p1"), &gen.SendRemoteCommandRequest{
		TargetDeviceId: tv,
		Command:        &gen.RemoteCommand{Cmd: &gen.RemoteCommand_Text{Text: text}},
	}); !resp.GetDelivered() {
		t.Fatalf("text command: reason=%q", resp.GetReason())
	}
	if resp := send(lanCtx(phone, "p1"), &gen.SendRemoteCommandRequest{
		TargetDeviceId: tv,
		Command: &gen.RemoteCommand{Cmd: &gen.RemoteCommand_Play{Play: &gen.RemotePlay{
			PluginId: "au", StreamId: "ep::2", Plot: strings.Repeat("p", 9000),
		}}},
	}); !resp.GetDelivered() {
		t.Fatalf("play command: reason=%q", resp.GetReason())
	}
	// A tailnet caller is trusted too.
	if resp := send(tailnetCtx(phone, "p1"), &gen.SendRemoteCommandRequest{
		TargetDeviceId: tv,
		Command:        &gen.RemoteCommand{Cmd: &gen.RemoteCommand_Action{Action: gen.RemoteAction_REMOTE_KEY_OK}},
	}); !resp.GetDelivered() {
		t.Fatalf("tailnet command: reason=%q", resp.GetReason())
	}

	got, err := h.PollRemote(cancelledCtx(tv, ""), &gen.PollRemoteRequest{})
	if err != nil {
		t.Fatalf("PollRemote: %v", err)
	}
	if len(got.Commands) != 3 {
		t.Fatalf("commands = %d, want 3", len(got.Commands))
	}
	if got.Commands[0].GetText() != text[:256] {
		t.Errorf("text not capped at 256: %d bytes", len(got.Commands[0].GetText()))
	}
	if plot := got.Commands[1].GetPlay().GetPlot(); len(plot) != 8192 {
		t.Errorf("plot not capped at 8192: %d bytes", len(plot))
	}
	if got.Commands[2].GetAction() != gen.RemoteAction_REMOTE_KEY_OK {
		t.Errorf("action = %v, want KEY_OK", got.Commands[2].GetAction())
	}
}

func TestRemoteSendRemoteCommandRateLimited(t *testing.T) {
	h := NewMediaHandler()
	phone, tv := "rt-rate-phone", "rt-rate-tv"
	forgetDevices(t, phone, tv)
	pollOnce(t, h, tv, "androidtv", false)

	// The hub allows remoteRate (20/s) per phone; the handler relays the
	// refusal. The loop is bounded so a slow machine cannot hang the test.
	rateLimited := false
	for i := 0; i < 60 && !rateLimited; i++ {
		resp, err := h.SendRemoteCommand(lanCtx(phone, "p1"), &gen.SendRemoteCommandRequest{
			TargetDeviceId: tv,
			Command:        &gen.RemoteCommand{Cmd: &gen.RemoteCommand_Action{Action: gen.RemoteAction_REMOTE_KEY_UP}},
		})
		if err != nil {
			t.Fatalf("SendRemoteCommand: %v", err)
		}
		if resp.GetReason() == "rate_limited" {
			rateLimited = true
		}
	}
	if !rateLimited {
		t.Fatal("rate limit never applied within 60 sends")
	}
}

func TestRemoteAccessRequestAndAnswer(t *testing.T) {
	h := NewMediaHandler()
	db := setupRemoteTestDB(t)
	tv, phone := "rt-acc-tv", "rt-acc-phone"
	forgetDevices(t, tv, phone)
	if _, err := db.Exec(`INSERT INTO pileus_profiles (profile_id, name) VALUES ('p-acc', 'LUIGI')`); err != nil {
		t.Fatalf("insert profile: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO pileus_devices (device_id, label) VALUES (?, ?)`, phone, "iPhone"); err != nil {
		t.Fatalf("insert device label: %v", err)
	}

	// The TV sits on its own profile; the phone has to ask.
	if _, err := h.ReportRemoteState(remoteCtx(tv, "p-acc-tv", "", ""), &gen.ReportRemoteStateRequest{}); err != nil {
		t.Fatalf("ReportRemoteState: %v", err)
	}
	resp, err := h.RequestRemoteAccess(lanCtx(phone, "p-acc"), &gen.RequestRemoteAccessRequest{TargetDeviceId: tv})
	if err != nil {
		t.Fatalf("RequestRemoteAccess: %v", err)
	}
	if resp.GetAccess() != gen.RemoteAccess_REMOTE_ACCESS_PENDING || resp.GetReason() != "" {
		t.Fatalf("request: access=%v reason=%q, want PENDING and no reason", resp.GetAccess(), resp.GetReason())
	}
	// Asking again while the request is pending changes nothing.
	resp, err = h.RequestRemoteAccess(lanCtx(phone, "p-acc"), &gen.RequestRemoteAccessRequest{TargetDeviceId: tv})
	if err != nil || resp.GetAccess() != gen.RemoteAccess_REMOTE_ACCESS_PENDING || resp.GetReason() != "" {
		t.Fatalf("repeat request: access=%v reason=%q err=%v", resp.GetAccess(), resp.GetReason(), err)
	}

	// The TV sees who asks: device id, dashboard label, profile display name.
	// The poll carries the TV's profile: a poll on the picker profile would
	// reset it and drop the pending request.
	poll, err := h.PollRemote(cancelledCtx(tv, "p-acc-tv"), &gen.PollRemoteRequest{})
	if err != nil {
		t.Fatalf("PollRemote: %v", err)
	}
	if len(poll.Commands) != 1 {
		t.Fatalf("expected the access request, got %d commands", len(poll.Commands))
	}
	if ar := poll.Commands[0].GetAccessRequest(); ar == nil || ar.GetFromProfileName() != "LUIGI" {
		t.Fatalf("access request: %+v", ar)
	}
	if poll.Commands[0].GetFromDeviceId() != phone || poll.Commands[0].GetFromLabel() != "iPhone" {
		t.Errorf("request identity: from=%q label=%q, want %s/iPhone",
			poll.Commands[0].GetFromDeviceId(), poll.Commands[0].GetFromLabel(), phone)
	}

	// While pending, the phone cannot drive the TV.
	if resp, err := h.SendRemoteCommand(lanCtx(phone, "p-acc"), &gen.SendRemoteCommandRequest{
		TargetDeviceId: tv,
		Command:        &gen.RemoteCommand{Cmd: &gen.RemoteCommand_SeekTo{SeekTo: 10}},
	}); err != nil || resp.GetReason() != "not_allowed" {
		t.Errorf("pending sender: reason=%q err=%v, want not_allowed", resp.GetReason(), err)
	}

	// The TV says yes: the grant lasts and the command goes through.
	if _, err := h.AnswerRemoteAccess(remoteCtx(tv, "", "", ""), &gen.AnswerRemoteAccessRequest{FromDeviceId: phone, Allow: true}); err != nil {
		t.Fatalf("AnswerRemoteAccess: %v", err)
	}
	if resp, err := h.SendRemoteCommand(lanCtx(phone, "p-acc"), &gen.SendRemoteCommandRequest{
		TargetDeviceId: tv,
		Command:        &gen.RemoteCommand{Cmd: &gen.RemoteCommand_SeekTo{SeekTo: 10}},
	}); err != nil || !resp.GetDelivered() {
		t.Fatalf("granted send: delivered=%v reason=%q err=%v", resp.GetDelivered(), resp.GetReason(), err)
	}
	watch, err := h.WatchRemoteState(lanCtx(phone, "p-acc"), &gen.WatchRemoteStateRequest{TargetDeviceId: tv})
	if err != nil || watch.GetAccess() != gen.RemoteAccess_REMOTE_ACCESS_GRANTED {
		t.Fatalf("watch after grant: access=%v err=%v", watch.GetAccess(), err)
	}
}

func TestRemoteAccessRefusalAndErrors(t *testing.T) {
	h := NewMediaHandler()
	tv, phone, otherTV := "rt-den-tv", "rt-den-phone", "rt-den-other-tv"
	forgetDevices(t, tv, phone, otherTV)

	if _, err := h.ReportRemoteState(remoteCtx(tv, "p-den", "", ""), &gen.ReportRemoteStateRequest{}); err != nil {
		t.Fatalf("ReportRemoteState: %v", err)
	}
	if _, err := h.RequestRemoteAccess(lanCtx(phone, "p1"), &gen.RequestRemoteAccessRequest{TargetDeviceId: tv}); err != nil {
		t.Fatalf("RequestRemoteAccess: %v", err)
	}
	if _, err := h.AnswerRemoteAccess(remoteCtx(tv, "", "", ""), &gen.AnswerRemoteAccessRequest{FromDeviceId: phone, Allow: false}); err != nil {
		t.Fatalf("AnswerRemoteAccess: %v", err)
	}

	// Asking again: the "no" stands for a while.
	resp, err := h.RequestRemoteAccess(lanCtx(phone, "p1"), &gen.RequestRemoteAccessRequest{TargetDeviceId: tv})
	if err != nil {
		t.Fatalf("RequestRemoteAccess after refusal: %v", err)
	}
	if resp.GetAccess() != gen.RemoteAccess_REMOTE_ACCESS_DENIED || resp.GetReason() != "" {
		t.Errorf("second ask: access=%v reason=%q, want DENIED and no reason", resp.GetAccess(), resp.GetReason())
	}
	// A refused phone cannot send.
	if resp, err := h.SendRemoteCommand(lanCtx(phone, "p1"), &gen.SendRemoteCommandRequest{
		TargetDeviceId: tv,
		Command:        &gen.RemoteCommand{Cmd: &gen.RemoteCommand_Action{Action: gen.RemoteAction_REMOTE_PAUSE}},
	}); err != nil || resp.GetReason() != "not_allowed" {
		t.Errorf("refused sender: reason=%q err=%v, want not_allowed", resp.GetReason(), err)
	}

	// Answering without a pending request (or re-answering a refused one) fails.
	if _, err := h.AnswerRemoteAccess(remoteCtx(otherTV, "", "", ""), &gen.AnswerRemoteAccessRequest{FromDeviceId: phone, Allow: true}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("answer from a TV never asked: %v, want FailedPrecondition", err)
	}
	if _, err := h.AnswerRemoteAccess(remoteCtx(tv, "", "", ""), &gen.AnswerRemoteAccessRequest{FromDeviceId: phone, Allow: true}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("re-answer a refused request: %v, want FailedPrecondition", err)
	}

	// Request errors: untrusted caller, self, offline target.
	if resp, err := h.RequestRemoteAccess(publicCtx(phone, "p1"), &gen.RequestRemoteAccessRequest{TargetDeviceId: tv}); err != nil || resp.GetReason() != "not_lan" {
		t.Errorf("untrusted request: reason=%q err=%v, want not_lan", resp.GetReason(), err)
	}
	if resp, err := h.RequestRemoteAccess(lanCtx(phone, "p1"), &gen.RequestRemoteAccessRequest{TargetDeviceId: phone}); err != nil || resp.GetReason() != "self" {
		t.Errorf("self request: reason=%q err=%v, want self", resp.GetReason(), err)
	}
	if resp, err := h.RequestRemoteAccess(lanCtx(phone, "p1"), &gen.RequestRemoteAccessRequest{TargetDeviceId: "rt-den-ghost"}); err != nil ||
		resp.GetReason() != "offline" || resp.GetAccess() != gen.RemoteAccess_REMOTE_ACCESS_UNSPECIFIED {
		t.Errorf("offline request: reason=%q access=%v err=%v", resp.GetReason(), resp.GetAccess(), err)
	}
}

func TestRemoteProfileNameAndLabel(t *testing.T) {
	// No database: no names, no labels — the platform default stands in.
	// managers.DB is process-wide state: set it to nil explicitly (and
	// restore it afterwards) so the test does not depend on what earlier
	// tests in the package left behind.
	prevDB := managers.DB
	managers.DB = nil
	t.Cleanup(func() { managers.DB = prevDB })
	if got := remoteProfileName("p-any"); got != "" {
		t.Errorf("remoteProfileName with no DB: %q, want empty", got)
	}
	if got := remoteLabel("dev-any", "tizen"); got != "Samsung TV" {
		t.Errorf("remoteLabel with no DB: %q, want Samsung TV", got)
	}

	db := setupRemoteTestDB(t)
	if _, err := db.Exec(`INSERT INTO pileus_profiles (profile_id, name) VALUES ('p-x', 'MARIO')`); err != nil {
		t.Fatalf("insert profile: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO pileus_devices (device_id, label) VALUES ('dev-x', 'Salotto')`); err != nil {
		t.Fatalf("insert device: %v", err)
	}
	if got := remoteProfileName("p-x"); got != "MARIO" {
		t.Errorf("remoteProfileName = %q, want MARIO", got)
	}
	if got := remoteProfileName("p-unknown"); got != "" {
		t.Errorf("remoteProfileName unknown: %q, want empty", got)
	}
	if got := remoteProfileName(""); got != "" {
		t.Errorf("remoteProfileName empty id: %q, want empty", got)
	}
	// The dashboard label wins over the platform default.
	if got := remoteLabel("dev-x", "androidtv"); got != "Salotto" {
		t.Errorf("remoteLabel = %q, want Salotto", got)
	}
	if got := remoteLabel("dev-none", ""); got != "TV" {
		t.Errorf("remoteLabel fallback = %q, want TV", got)
	}
}
