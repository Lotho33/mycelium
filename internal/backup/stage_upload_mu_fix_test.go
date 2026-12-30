package backup

import (
	"io"
	"sync"
	"testing"
	"time"

	"mycelium/internal/core"
)

// backup.mu serializes staging, scheduling and discarding, and Stage used to
// hold it across the whole body read: the server sets no read timeout, so a
// slow or stalled upload blocked every other backup call (CurrentStatus,
// Discard, Schedule) for as long as the transfer took — and on the setup page
// it also blocked POST /setup/save, which waits on setupMu behind Discard.
// The upload must be read outside mu.

// stalledUpload blocks on its first Read until Unblock, standing in for a
// client that stops sending the body.
type stalledUpload struct {
	read      chan struct{}
	signaled  sync.Once
	release   chan struct{}
	unblocked sync.Once
}

func (s *stalledUpload) Read([]byte) (int, error) {
	s.signaled.Do(func() { close(s.read) })
	<-s.release
	return 0, io.EOF
}

func (s *stalledUpload) Unblock() { s.unblocked.Do(func() { close(s.release) }) }

func TestStageDoesNotHoldMuWhileTheUploadIsRead(t *testing.T) {
	oldBase := core.BasePath
	t.Cleanup(func() { core.BasePath = oldBase })
	core.BasePath = t.TempDir()

	src := &stalledUpload{read: make(chan struct{}), release: make(chan struct{})}
	staged := make(chan error, 1)
	go func() {
		_, err := Stage(src, "")
		staged <- err
	}()

	<-src.read // the body is still being read: nothing else may wait on mu

	answered := make(chan struct{})
	go func() {
		_ = CurrentStatus()
		_ = Discard()
		close(answered)
	}()

	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		src.Unblock()
		<-staged
		t.Fatal("CurrentStatus and Discard waited for an upload still being read: mu is held across the body read")
	}
	src.Unblock()
	<-staged // the empty body is refused: only the wait matters here
}
