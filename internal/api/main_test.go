package api

import (
	"os"
	"testing"

	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// TestMain disables core.LatestVersion's background GitHub fetch for the
// whole package (tests seed the latest version themselves, and a late real
// fetch could overwrite it) and marks setup as done: admin sessions are only
// valid once an admin exists. Tests that need the setup state clear it
// themselves (withSetupNotDone).
func TestMain(m *testing.M) {
	core.DisableAutoFetchForTest()
	// Nor the web app's automatic update: it starts two minutes after the first
	// router, so on a slow machine it installed the real release from GitHub in
	// the middle of the update tests, holding their lock.
	pileusWebAutoOnce.Do(func() {})
	if !managers.Settings.IsSetupDone() {
		if err := managers.Settings.SaveInternal(map[string]any{"master_admin_hash": "test-admin-hash"}); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}
