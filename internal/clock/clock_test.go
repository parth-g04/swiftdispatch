package clock

import (
	"testing"
	"time"
)

func TestManual(t *testing.T) {
	start := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)
	m := NewManual(start)
	if !m.Now().Equal(start) {
		t.Fatal("start mismatch")
	}
	m.Advance(90 * time.Second)
	if got := m.Now().Sub(start); got != 90*time.Second {
		t.Fatalf("advance: got %v", got)
	}
}

func TestAccelerated(t *testing.T) {
	wall := NewManual(time.Unix(0, 0))
	simStart := time.Date(2024, 1, 1, 18, 0, 0, 0, time.UTC)
	a := NewAccelerated(wall, simStart, 10)
	wall.Advance(6 * time.Second)
	if got := a.Now().Sub(simStart); got != time.Minute {
		t.Fatalf("want 1m simulated, got %v", got)
	}
	if got := a.WallDuration(time.Minute); got != 6*time.Second {
		t.Fatalf("wall duration: %v", got)
	}
}
