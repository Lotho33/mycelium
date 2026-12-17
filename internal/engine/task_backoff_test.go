package engine

import (
	"testing"
	"time"
)

func TestTaskBackoff(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := &taskBackoff{now: func() time.Time { return now }}
	for i := 1; i < taskBackoffAfter; i++ {
		if d := b.record("w", false); d != 0 {
			t.Fatalf("failure %d paused %v, want none", i, d)
		}
	}
	if d := b.record("w", false); d != taskBackoffBase {
		t.Fatalf("pause = %v, want %v", d, taskBackoffBase)
	}
	if b.paused("w") == 0 || b.paused("other") != 0 {
		t.Fatal("w should be paused, other not")
	}
	if d := b.record("w", false); d != 2*taskBackoffBase {
		t.Errorf("next pause = %v, want doubled", d)
	}
	for i := 0; i < 20; i++ {
		b.record("w", false)
	}
	if d := b.record("w", false); d != taskBackoffMax {
		t.Errorf("long streak pause = %v, want the max", d)
	}
	now = now.Add(taskBackoffMax + time.Second)
	if b.paused("w") != 0 {
		t.Error("pause should be over")
	}
	b.record("w", true)
	if d := b.record("w", false); d != 0 {
		t.Errorf("after a success one failure paused %v", d)
	}
}
