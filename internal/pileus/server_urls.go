package pileus

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"mycelium/internal/core"
)

// Server-relative URLs (core.ServerURLPrefix) in plugin data become absolute
// on the way out, with the base the calling client reaches this server at
// (clientProxyBase: the same address /proxy URLs use), and logos get the core's
// measurements at the same time (logo_meta.go). Both are the outbound pass, and
// they share its walk and its clone: as two interceptors, a page with logos and
// server URLs was walked four times and cloned twice before being marshalled
// once, a cost proportional to the size of the response and not to what it held
// that had to change. Responses can be shared with caches, so a message holding
// something to change is cloned before rewriting; messages without any go out
// untouched, at the cost of one walk.

func outboundUnary(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	resp, err := handler(ctx, req)
	if err == nil {
		if m, ok := resp.(proto.Message); ok {
			resp = outbound(ctx, m)
		}
	}
	return resp, err
}

func serverURLStream(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	return handler(srv, &serverURLServerStream{ServerStream: ss})
}

type serverURLServerStream struct{ grpc.ServerStream }

func (s *serverURLServerStream) SendMsg(m any) error {
	if pm, ok := m.(proto.Message); ok {
		m = absolutizeServerURLs(s.Context(), pm)
	}
	return s.ServerStream.SendMsg(m)
}

// outbound is the whole pass on one message: what it holds that has to change is
// found in one walk, the message is cloned once, and both rewrites are applied
// to the clone in a second walk.
func outbound(ctx context.Context, m proto.Message) proto.Message {
	if m == nil {
		return m
	}
	needURL, needLogo := outboundWork(m.ProtoReflect())
	if !needURL && !needLogo {
		return m
	}
	scheme, host := clientProxyBase(ctx)
	c := proto.Clone(m)
	outboundApply(c.ProtoReflect(), scheme+"://"+host, needLogo)
	return c
}

// outboundWork reports in one walk whether m holds a server-relative URL and
// whether it holds a logo the core has measured. The walk stops as soon as both
// are known: a page usually carries both in its first item.
func outboundWork(m protoreflect.Message) (needURL, needLogo bool) {
	walkStrings(m, func(s string) (string, bool) {
		if !core.IsServerURL(s) {
			return s, true
		}
		needURL = true
		return s, !needLogo // keep going until the logo job is known too
	}, func(msg protoreflect.Message) func() {
		if found, _ := logoOut(msg, false); found {
			needLogo = true
		}
		return nil
	})
	return needURL, needLogo
}

// outboundApply rewrites m in place: server-relative URLs under base, and — when
// the walk that found the work found logos too — their measurements.
func outboundApply(m protoreflect.Message, base string, fillLogos bool) {
	var hook msgHook
	if fillLogos {
		hook = func(msg protoreflect.Message) func() {
			_, set := logoOut(msg, true)
			return set
		}
	}
	walkStrings(m, func(s string) (string, bool) {
		return core.AbsoluteServerURL(s, base), true
	}, hook)
}

func absolutizeServerURLs(ctx context.Context, m proto.Message) proto.Message {
	if m == nil || !hasServerURL(m.ProtoReflect()) {
		return m
	}
	scheme, host := clientProxyBase(ctx)
	c := proto.Clone(m)
	rewriteServerURLs(c.ProtoReflect(), scheme+"://"+host)
	return c
}

func hasServerURL(m protoreflect.Message) bool {
	found := false
	walkStrings(m, func(s string) (string, bool) {
		if core.IsServerURL(s) {
			found = true
			return s, false // stop
		}
		return s, true
	}, nil)
	return found
}

func rewriteServerURLs(m protoreflect.Message, base string) {
	walkStrings(m, func(s string) (string, bool) {
		return core.AbsoluteServerURL(s, base), true
	}, nil)
}

// msgHook runs on every message the walk enters (m itself included), before its
// strings: it returns the write to queue for that message, nil when it has
// none. It is how the pass carries a job that is not about a single string
// (the logo measurements) inside the same walk.
type msgHook func(m protoreflect.Message) func()

// walkStrings calls fn on every string in m (fields, lists, map values,
// nested messages), storing what fn returns when it differs. fn returns
// false to stop the walk. hook, when set, runs on every message entered.
// Writes are applied after each Range: mutating a message or map while ranging
// over it is undefined.
func walkStrings(m protoreflect.Message, fn func(string) (string, bool), hook msgHook) bool {
	cont := true
	var sets []func()
	if hook != nil {
		if set := hook(m); set != nil {
			sets = append(sets, set)
		}
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList():
			l := v.List()
			for i := 0; i < l.Len() && cont; i++ {
				i := i
				cont = walkValue(fd, l.Get(i), func(nv protoreflect.Value) { l.Set(i, nv) }, fn, hook)
			}
		case fd.IsMap():
			mp := v.Map()
			vd := fd.MapValue()
			var msets []func()
			mp.Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
				cont = walkValue(vd, mv, func(nv protoreflect.Value) { msets = append(msets, func() { mp.Set(k, nv) }) }, fn, hook)
				return cont
			})
			for _, s := range msets {
				s()
			}
		default:
			cont = walkValue(fd, v, func(nv protoreflect.Value) { sets = append(sets, func() { m.Set(fd, nv) }) }, fn, hook)
		}
		return cont
	})
	for _, s := range sets {
		s()
	}
	return cont
}

func walkValue(fd protoreflect.FieldDescriptor, v protoreflect.Value, set func(protoreflect.Value), fn func(string) (string, bool), hook msgHook) bool {
	switch fd.Kind() {
	case protoreflect.StringKind:
		s := v.String()
		ns, cont := fn(s)
		if ns != s {
			set(protoreflect.ValueOfString(ns))
		}
		return cont
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return walkStrings(v.Message(), fn, hook)
	}
	return true
}
