// Package clock provides an injectable time source (AGENTS.md rule 2).
//
// Production code uses Real; the live simulator uses Accelerated so that
// simulated time can run N× faster than wall time; tests and the offline
// simulator use Manual, which only moves when told to.
package clock

import (
	"sync"
	"time"
)

// Clock is the only way code in this repository is allowed to read time.
type Clock interface {
	Now() time.Time
}

// Real is the wall clock.
type Real struct{}

func (Real) Now() time.Time { return time.Now() }

// Manual is a clock that only advances when Set/Advance is called.
type Manual struct {
	mu sync.Mutex
	t  time.Time
}

func NewManual(start time.Time) *Manual { return &Manual{t: start} }

func (m *Manual) Now() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.t
}

func (m *Manual) Set(t time.Time) {
	m.mu.Lock()
	m.t = t
	m.mu.Unlock()
}

func (m *Manual) Advance(d time.Duration) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.t = m.t.Add(d)
	return m.t
}

// Accelerated maps wall time onto simulated time running Speedup× faster.
// simNow = simStart + (wallNow - wallStart) * Speedup
type Accelerated struct {
	wall      Clock
	wallStart time.Time
	simStart  time.Time
	Speedup   float64
}

func NewAccelerated(wall Clock, simStart time.Time, speedup float64) *Accelerated {
	if speedup <= 0 {
		speedup = 1
	}
	return &Accelerated{wall: wall, wallStart: wall.Now(), simStart: simStart, Speedup: speedup}
}

func (a *Accelerated) Now() time.Time {
	elapsed := a.wall.Now().Sub(a.wallStart)
	return a.simStart.Add(time.Duration(float64(elapsed) * a.Speedup))
}

// WallDuration converts a simulated duration into the wall duration to sleep.
func (a *Accelerated) WallDuration(sim time.Duration) time.Duration {
	return time.Duration(float64(sim) / a.Speedup)
}
