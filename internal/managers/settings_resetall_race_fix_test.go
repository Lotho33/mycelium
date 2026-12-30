package managers

import (
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"
)

// parkedMarshal is a json.Marshaler that stops inside MarshalJSON, i.e. right
// between SaveInternal's read of config.json and its write-back. It parks a
// save in the middle of that read-modify-write with no timing guesswork
// (json.MarshalIndent calls it on a map value).
type parkedMarshal struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *parkedMarshal) MarshalJSON() ([]byte, error) {
	p.once.Do(func() { close(p.entered) })
	<-p.release
	return []byte(`"parked"`), nil
}

// A factory reset must not be undone by a save that was already in flight:
// ResetAll has to hold s.mu across its write+rename, the same lock
// SaveInternal holds for its whole read-modify-write of the same file.
func TestResetAll_SerializesWipeWithConcurrentSave(t *testing.T) {
	withTempSettings(t)

	if err := Settings.SaveInternal(map[string]any{
		"master_admin_hash": "$2a$10$whatever",
		"server_port":       "9000",
	}); err != nil {
		t.Fatalf("seed SaveInternal: %v", err)
	}

	park := parkedMarshal{entered: make(chan struct{}), release: make(chan struct{})}
	saveErr := make(chan error, 1)
	go func() {
		saveErr <- Settings.SaveInternal(map[string]any{"server_port": &park})
	}()

	// The save has read config.json (admin hash included) and holds s.mu while
	// marshalling. The wipe must not land on top of it.
	<-park.entered

	resetErr := make(chan error, 1)
	go func() { resetErr <- Settings.ResetAll() }()

	// Wait for the wipe to reach disk. An unserialized ResetAll does it right
	// away; a serialized one is still waiting for the lock the save holds, and
	// only writes after the save is done. Waiting also keeps the two writers
	// off each other's configFile()+".tmp".
	deadline := time.Now().Add(1 * time.Second)
	wiped := false
	for !wiped && time.Now().Before(deadline) {
		if raw, err := os.ReadFile(configFile()); err == nil && string(raw) == "{}" {
			wiped = true
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	close(park.release)
	if err := <-saveErr; err != nil {
		t.Fatalf("concurrent SaveInternal: %v", err)
	}
	if err := <-resetErr; err != nil {
		t.Fatalf("ResetAll: %v", err)
	}

	// The wipe is the last word: config.json must be empty on disk and in
	// memory, not resurrected with the settings the save had read. The wipe
	// never landed, so a serialized ResetAll is the only way this can hold.
	if !wiped {
		t.Logf("wipe landed only after the concurrent save finished")
	}
	raw, err := os.ReadFile(configFile())
	if err != nil {
		t.Fatalf("ReadFile(configFile()): %v", err)
	}
	var onDisk map[string]any
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("unmarshal config.json: %v", err)
	}
	if len(onDisk) != 0 {
		t.Errorf("pre-reset settings resurrected by the concurrent save: %v", onDisk)
	}
	if Settings.IsSetupDone() {
		t.Error("master_admin_hash survived the reset in memory")
	}
}
