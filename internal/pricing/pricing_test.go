package pricing

import (
	"testing"
	"time"
)

var t0 = time.Date(2024, 3, 1, 18, 0, 0, 0, time.UTC)

func TestClamping(t *testing.T) {
	p := DefaultSurge
	if got := p.Target(0, 50); got != 1.0 {
		t.Fatalf("no demand => 1.0, got %v", got)
	}
	if got := p.Target(1000, 1); got != 2.5 {
		t.Fatalf("extreme demand => 2.5, got %v", got)
	}
	if got := p.Target(30, 10); got != 2.0 { // ratio 3 → 1 + 0.5·2
		t.Fatalf("ratio 3 => 2.0, got %v", got)
	}
	if got := p.Target(5, 0); got != 2.5 { // supply floored at 1
		t.Fatalf("zero supply floored, got %v", got)
	}
}

func TestEWMA(t *testing.T) {
	p := DefaultSurge
	s := p.Next(CellState{}, 10, 10, t0)
	if s.DemandEWMA != 10 || s.Multiplier != 1 {
		t.Fatalf("init %+v", s)
	}
	s = p.Next(s, 20, 10, t0.Add(10*time.Second))
	if s.DemandEWMA != 13 { // 0.3·20 + 0.7·10
		t.Fatalf("ewma %v", s.DemandEWMA)
	}
}

func TestHysteresisMinChangeAndHold(t *testing.T) {
	p := DefaultSurge
	now := t0
	s := p.Next(CellState{}, 10, 10, now) // ratio 1 → 1.0
	// A spike: demand 30, supply 10 → target rises over successive rounds.
	var changes []float64
	last := s.Multiplier
	for i := 1; i <= 60; i++ {
		now = now.Add(10 * time.Second)
		s = p.Next(s, 30, 10, now)
		if s.Multiplier != last {
			changes = append(changes, s.Multiplier)
			// every change must be at least MinChange and respect MinHold
			if d := s.Multiplier - last; d < 0.1-1e-9 && d > -0.1+1e-9 {
				t.Fatalf("change %.2f smaller than MinChange", d)
			}
			last = s.Multiplier
		}
	}
	if len(changes) == 0 {
		t.Fatal("multiplier never rose")
	}
	// First change may happen immediately (no previous change), later
	// changes need 60 s between them: 600 s of simulation ⇒ at most 10 more.
	if len(changes) > 11 {
		t.Fatalf("too many changes (flicker): %v", changes)
	}
	if s.Multiplier < 1.8 {
		t.Fatalf("should converge near 2.0, got %v", s.Multiplier)
	}
	// Tiny wiggle around the converged value must not move the price.
	held := s.Multiplier
	for i := 0; i < 20; i++ {
		now = now.Add(10 * time.Second)
		d := 30.0
		if i%2 == 0 {
			d = 29
		}
		s = p.Next(s, d, 10, now)
		if s.Multiplier != held {
			t.Fatalf("wiggle changed multiplier %v -> %v", held, s.Multiplier)
		}
	}
}

func TestHoldBlocksQuickReversal(t *testing.T) {
	p := DefaultSurge
	s := CellState{Initialized: true, Multiplier: 2.0, DemandEWMA: 30, SupplyEWMA: 10, ChangedAt: t0}
	// demand collapses 10 s after a change: must hold until 60 s elapsed
	s = p.Next(s, 0, 100, t0.Add(10*time.Second))
	if s.Multiplier != 2.0 {
		t.Fatalf("changed during hold: %v", s.Multiplier)
	}
	s = p.Next(s, 0, 100, t0.Add(70*time.Second))
	if s.Multiplier != 1.0 {
		t.Fatalf("should drop after hold, got %v", s.Multiplier)
	}
}

func TestTrackerDecayAndTop(t *testing.T) {
	tr := NewTracker(DefaultSurge)
	now := t0
	for i := 0; i < 12; i++ {
		now = now.Add(10 * time.Second)
		tr.Update(now, map[string]float64{"a": 40, "b": 12}, map[string]float64{"a": 10, "b": 10})
	}
	top := tr.Top(5)
	if len(top) == 0 || top[0].Cell != "a" {
		t.Fatalf("top %+v", top)
	}
	for i := 0; i < 60; i++ {
		now = now.Add(10 * time.Second)
		tr.Update(now, nil, nil)
	}
	if tr.Multiplier("a") != 1.0 || len(tr.Cells) != 0 {
		t.Fatalf("expected decay to 1.0 and cleanup, have %+v", tr.Cells)
	}
}

func TestFareIntegerPaise(t *testing.T) {
	// 3W, 5 km, 15 min, no surge: 5000 + 1200·5 + 150·15 = 13250 paise (₹132.50)
	q, err := Fare("3W", 5000, 900, 100)
	if err != nil || q.FarePaise != 13250 || q.BaseFarePaise != 13250 {
		t.Fatalf("%+v %v", q, err)
	}
	// 1.37× surge → 18152.5 → rounds to 18153
	q, _ = Fare("3W", 5000, 900, 137)
	if q.FarePaise != 18153 {
		t.Fatalf("surge fare %d", q.FarePaise)
	}
	// surge basis below 100 is floored to 100
	q, _ = Fare("2W", 0, 0, 50)
	if q.FarePaise != 3000 {
		t.Fatalf("floor %d", q.FarePaise)
	}
	if _, err := Fare("BUS", 1, 1, 100); err == nil {
		t.Fatal("unknown vehicle")
	}
	if MultiplierBasis(1.255) != 126 && MultiplierBasis(1.255) != 125 {
		t.Fatal("basis")
	}
}

func TestAbandon(t *testing.T) {
	if AbandonProbability(1) != 0 || AbandonProbability(2.5) != 0.75 || AbandonProbability(9) != 0.8 {
		t.Fatal("elasticity curve")
	}
}
