package pileus

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// errTransientDB is what a momentarily sick database looks like from the
// device lookup: SQLITE_BUSY under concurrent writes, "database is locked".
var errTransientDB = errors.New("database is locked")

// A transient DB error must not be memoised as "device revoked/unknown": once
// the lookup succeeds again the device gets through, without waiting for
// deviceActiveCacheTTL to expire.
func TestTransientDBErrorIsNotCachedAsRevoked(t *testing.T) {
	orig := deviceActiveLookup
	healthy := true
	deviceActiveLookup = func(string) (bool, string, error) {
		if !healthy {
			return false, "", errTransientDB
		}
		return true, "gen-1", nil
	}
	t.Cleanup(func() { deviceActiveLookup = orig })
	forgetDeviceActive("tv-live")

	// The cached answer is gone and the database is sick: the RPC fails.
	healthy = false
	if active, err := deviceActive("tv-live", "gen-1"); err == nil {
		t.Fatalf("sick DB: active=%v err=nil, want an error", active)
	}
	if _, cached := deviceActiveCache.Load("tv-live"); cached {
		t.Error("error result cached: a healthy device stays locked out for the TTL")
	}

	// The database is healthy again, a second later.
	healthy = true
	if active, err := deviceActive("tv-live", "gen-1"); !active || err != nil {
		t.Fatalf("PROBLEM: one transient DB error locked the device out after the DB recovered (active=%v err=%v)", active, err)
	}
}

// A failing revocation check is not a revocation: the interceptor answers
// Unavailable (retry later), never "re-pair".
func TestTransientDBErrorAnswersUnavailableNotUnauthenticated(t *testing.T) {
	h := testAuthHandler()
	orig := deviceActiveLookup
	deviceActiveLookup = func(string) (bool, string, error) { return false, "", errTransientDB }
	t.Cleanup(func() { deviceActiveLookup = orig })
	forgetDeviceActive("dev-flaky")

	tok, err := h.mintJWT("dev-flaky", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+tok))
	_, err = authInterceptor(h)(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/mycelium.MediaPipeline/GetCatalog"}, okHandler)
	if s, ok := status.FromError(err); !ok || s.Code() != codes.Unavailable {
		t.Fatalf("err = %v, want codes.Unavailable", err)
	}
	if _, cached := deviceActiveCache.Load("dev-flaky"); cached {
		t.Error("error result cached for dev-flaky")
	}
}

// A genuinely unknown device still gets the "re-pair" answer, and that
// negative stays cached.
func TestUnknownDeviceStillUnauthenticatedAndCached(t *testing.T) {
	h := testAuthHandler()
	orig := deviceActiveLookup
	deviceActiveLookup = func(string) (bool, string, error) { return false, "", nil }
	t.Cleanup(func() { deviceActiveLookup = orig })
	forgetDeviceActive("dev-unknown")

	tok, err := h.mintJWT("dev-unknown", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+tok))
	_, err = authInterceptor(h)(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/mycelium.MediaPipeline/GetCatalog"}, okHandler)
	if s, ok := status.FromError(err); !ok || s.Code() != codes.Unauthenticated {
		t.Fatalf("err = %v, want codes.Unauthenticated", err)
	}
	if _, ok := deviceActiveCache.Load("dev-unknown"); !ok {
		t.Error("unknown device not cached: every RPC would hit SQLite")
	}
}
