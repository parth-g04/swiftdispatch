// Package pricing implements surge multipliers (EWMA + clamp + hysteresis)
// and the fare table, exactly as ARCHITECTURE.md section 4 specifies.
// Money is always integer paise; multipliers are carried as an integer
// "basis" (multiplier × 100, e.g. 125 = 1.25×) whenever they touch money.
package pricing

import (
	"math"
	"sort"
	"time"
)

// SurgeParams are the knobs from the spec.
type SurgeParams struct {
	Alpha     float64       // EWMA smoothing factor (0.3)
	Slope     float64       // multiplier = 1 + Slope·(ratio − 1)   (0.5)
	Min, Max  float64       // clamp bounds (1.0, 2.5)
	MinChange float64       // hysteresis: ignore changes smaller than this (0.1)
	MinHold   time.Duration // hysteresis: keep a value at least this long (60 s)
	Window    time.Duration // demand = new orders in the last Window (5 min)
	Interval  time.Duration // recompute period (10 s)
}

var DefaultSurge = SurgeParams{
	Alpha: 0.3, Slope: 0.5, Min: 1.0, Max: 2.5,
	MinChange: 0.1, MinHold: 60 * time.Second,
	Window: 5 * time.Minute, Interval: 10 * time.Second,
}

// CellState is what we store in Redis under surge:{cell7}.
type CellState struct {
	Multiplier  float64   `json:"multiplier"`
	DemandEWMA  float64   `json:"demand_ewma"`
	SupplyEWMA  float64   `json:"supply_ewma"`
	UpdatedAt   time.Time `json:"updated_at"`
	ChangedAt   time.Time `json:"changed_at"`
	Initialized bool      `json:"-"`
}

func clamp(x, lo, hi float64) float64 { return math.Max(lo, math.Min(hi, x)) }

func round2(x float64) float64 { return math.Round(x*100) / 100 }

// Target is the un-hysteresised multiplier for the given smoothed values.
func (p SurgeParams) Target(demandEWMA, supplyEWMA float64) float64 {
	ratio := demandEWMA / math.Max(supplyEWMA, 1)
	return round2(clamp(1+p.Slope*(ratio-1), p.Min, p.Max))
}

// Next advances one cell by one observation.
func (p SurgeParams) Next(prev CellState, demand, supply float64, now time.Time) CellState {
	s := prev
	if !prev.Initialized {
		s.DemandEWMA, s.SupplyEWMA = demand, supply
		s.Multiplier = p.Min
		s.Initialized = true
	} else {
		s.DemandEWMA = p.Alpha*demand + (1-p.Alpha)*prev.DemandEWMA
		s.SupplyEWMA = p.Alpha*supply + (1-p.Alpha)*prev.SupplyEWMA
	}
	s.UpdatedAt = now
	target := p.Target(s.DemandEWMA, s.SupplyEWMA)
	bigEnough := math.Abs(target-s.Multiplier) >= p.MinChange-1e-9
	heldLongEnough := s.ChangedAt.IsZero() || now.Sub(s.ChangedAt) >= p.MinHold
	if bigEnough && heldLongEnough {
		s.Multiplier = target
		s.ChangedAt = now
	}
	return s
}

// Tracker keeps the state of every cell. Not safe for concurrent use.
type Tracker struct {
	Params SurgeParams
	Cells  map[string]CellState
}

func NewTracker(p SurgeParams) *Tracker {
	return &Tracker{Params: p, Cells: map[string]CellState{}}
}

// Update feeds one round of observations. Cells that appear in neither map
// are updated with zero demand and supply so they decay back to 1.0; cells
// that are fully idle at 1.0 are forgotten.
func (t *Tracker) Update(now time.Time, demand, supply map[string]float64) {
	cells := map[string]bool{}
	for c := range t.Cells {
		cells[c] = true
	}
	for c := range demand {
		cells[c] = true
	}
	for c := range supply {
		cells[c] = true
	}
	for c := range cells {
		st := t.Params.Next(t.Cells[c], demand[c], supply[c], now)
		if st.Multiplier == t.Params.Min && st.DemandEWMA < 0.01 && st.SupplyEWMA < 0.01 {
			delete(t.Cells, c)
			continue
		}
		t.Cells[c] = st
	}
}

// Multiplier returns the current multiplier for a cell (1.0 if unknown).
func (t *Tracker) Multiplier(cell string) float64 {
	if s, ok := t.Cells[cell]; ok {
		return s.Multiplier
	}
	return t.Params.Min
}

// CellMultiplier is used for reporting top cells.
type CellMultiplier struct {
	Cell       string  `json:"cell"`
	Multiplier float64 `json:"m"`
}

// Top returns the n cells with the highest multiplier (ties by cell id).
func (t *Tracker) Top(n int) []CellMultiplier {
	out := make([]CellMultiplier, 0, len(t.Cells))
	for c, s := range t.Cells {
		if s.Multiplier > t.Params.Min {
			out = append(out, CellMultiplier{c, s.Multiplier})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Multiplier != out[j].Multiplier {
			return out[i].Multiplier > out[j].Multiplier
		}
		return out[i].Cell < out[j].Cell
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// AbandonProbability models price elasticity in the simulator: the chance a
// customer walks away from a quote rises linearly with the multiplier
// (0 at 1.0×, 0.30 at 1.5×, 0.75 at 2.5×), capped at 0.8.
func AbandonProbability(multiplier float64) float64 {
	return clamp(0.5*(multiplier-1), 0, 0.8)
}
